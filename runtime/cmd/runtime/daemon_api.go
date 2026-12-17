package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	agentv1 "pwnbox/runtime/api/agent/v1"
	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/container"
	"pwnbox/runtime/pkg/image"
	"pwnbox/runtime/pkg/network"
	"pwnbox/runtime/pkg/platform"
	"pwnbox/runtime/pkg/portutil"
	sysprocess "pwnbox/runtime/pkg/sys/process"
	vmlib "pwnbox/runtime/pkg/vm"
)

const (
	daemonSocketEnv  = "PWNBOX_SOCK"
	daemonAddressEnv = "PWNBOX_ADDR"

	maxImageLoadBodyBytes int64 = 16 << 30
)

type resourceRequest struct {
	CPUs   float64 `json:"cpus,omitempty"`
	Memory int64   `json:"memory,omitempty"`
}

type containerCreateRequest struct {
	ID            string              `json:"id,omitempty"`
	Name          string              `json:"name,omitempty"`
	Image         string              `json:"image"`
	Command       []string            `json:"command,omitempty"`
	Env           map[string]string   `json:"env,omitempty"`
	WorkingDir    string              `json:"working_dir,omitempty"`
	Network       string              `json:"network,omitempty"`
	Ports         []string            `json:"ports,omitempty"`
	Privileged    bool                `json:"privileged,omitempty"`
	Resources     *resourceRequest    `json:"resources,omitempty"`
	RestartPolicy string              `json:"restart_policy,omitempty"`
	AllowInternet bool                `json:"allow_internet,omitempty"`
	VM            string              `json:"vm,omitempty"`
	Arch          string              `json:"arch,omitempty"`
	RegistryAuth  *image.RegistryAuth `json:"registry_auth,omitempty"`
}

type containerResponse struct {
	ID             string                    `json:"id"`
	Name           string                    `json:"name"`
	Image          string                    `json:"image"`
	Status         string                    `json:"status"`
	VM             string                    `json:"vm"`
	AgentPort      int                       `json:"agent_port"`
	IP             string                    `json:"ip,omitempty"`
	Network        string                    `json:"network,omitempty"`
	PublishedPorts []publishedPort           `json:"published_ports,omitempty"`
	State          *container.PersistedState `json:"state,omitempty"`
}

type publishedPort struct {
	HostIP        string `json:"host_ip"`
	HostPort      int    `json:"host_port"`
	ContainerPort int    `json:"container_port"`
	Proto         string `json:"proto"`
	URL           string `json:"url"`
}

type networkCreateRequest struct {
	Name   string `json:"name"`
	Subnet string `json:"subnet,omitempty"`
	VM     string `json:"vm,omitempty"`
}

type vmEnsureRequest struct {
	Name string `json:"name,omitempty"`
	Arch string `json:"arch,omitempty"`
}

type vmEnsureResponse struct {
	Name    string `json:"name"`
	Arch    string `json:"arch"`
	Running bool   `json:"running"`
}

type execRequest struct {
	Command    []string          `json:"command"`
	Env        map[string]string `json:"env,omitempty"`
	WorkingDir string            `json:"working_dir,omitempty"`
	TTY        bool              `json:"tty,omitempty"`
}

type execResponse struct {
	ExitCode int32  `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	Error    string `json:"error,omitempty"`
}

type logsRequest struct {
	Tail string `json:"tail,omitempty"`
}

type logsResponse struct {
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	Error  string `json:"error,omitempty"`
}

type imageLoadResponse struct {
	Images []image.LoadedImage `json:"images"`
}

const (
	execFrameStdin byte = iota
	execFrameStdinClose
	execFrameStdout
	execFrameStderr
	execFrameExit
	execFrameError
)

type statusRefreshEntry struct {
	status string
	ip     string
	at     time.Time
	ttl    time.Duration
}

type daemonServer struct {
	store     *container.StateStore
	proxy     *container.PortProxyManager
	agentPool *agentConnPool
	shutdown  context.CancelFunc
	mu        sync.Mutex

	// health ready cache: avoid running proxy.Reconcile on every Health call
	healthMu       sync.Mutex
	healthReadyAt  time.Time
	healthReadyTTL time.Duration
	healthCached   map[string]any

	// in-memory TCP port index: avoids scanning all container/proxy JSON files on every create
	portMu    sync.Mutex
	usedPorts map[int]string // hostPort → containerID

	// 正在创建容器过程中引用的镜像，避免并发拉取/创建时被 GC 误删
	imageInflightMu sync.Mutex
	imageInflight   map[string]bool // StoreName:Tag -> true

	// 容器状态刷新缓存：避免 list/get 高频访问 guest agent
	statusRefreshMu    sync.Mutex
	statusRefreshCache map[string]statusRefreshEntry

	// 创建时预绑定的主机端口监听器：防止 auto-allocated 端口在 create->start 之间被抢占
	preboundMu  sync.Mutex
	preboundLis map[string]net.Listener // key = containerID/hostPort

	// 初始化任务 context：独立于 HTTP request ctx，客户端断开/超时不会终止启动；
	// 仅 /v1/init/cancel 或 daemon 退出时取消。
	initMu   sync.Mutex
	initJobs map[string]*initJob
}

// defaultDaemonServer 由 newDaemonHTTPServer 赋值，供 standalone 的 VM 启动路径在 reconcile 时使用。
var defaultDaemonServer *daemonServer

func pwnboxSockPath() string {
	if p := strings.TrimSpace(os.Getenv(daemonSocketEnv)); p != "" {
		return p
	}
	return filepath.Join(gbconfig.BaseDir(), "run", "pwnbox.sock")
}

func pwnboxTCPAddr() string {
	return strings.TrimSpace(os.Getenv(daemonAddressEnv))
}

// proxyBindAddr 返回端口代理默认绑定的宿主机地址，可通过 PWNBOX_PROXY_BIND 覆盖。
// 默认值 127.0.0.1 保持原有行为；在线部署可设为 0.0.0.0 以暴露到网络。
func proxyBindAddr() string {
	addr := strings.TrimSpace(os.Getenv("PWNBOX_PROXY_BIND"))
	if addr == "" {
		addr = "127.0.0.1"
	}
	if net.ParseIP(addr) == nil {
		fmt.Fprintf(os.Stderr, "warning: invalid PWNBOX_PROXY_BIND %q, using 127.0.0.1\n", addr)
		return "127.0.0.1"
	}
	return addr
}

func validateLoopbackTCPAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid Gamebox daemon address %q: %w", addr, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		addrs, err := net.LookupIP(host)
		if err != nil {
			return fmt.Errorf("resolve Gamebox daemon address %q: %w", addr, err)
		}
		for _, resolved := range addrs {
			if resolved.IsLoopback() {
				return nil
			}
		}
		return fmt.Errorf("Gamebox daemon TCP address %q is not loopback", addr)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("Gamebox daemon TCP address %q is not loopback", addr)
	}
	return nil
}

func pwnboxRunDir() string {
	if pwnboxTCPAddr() != "" {
		return filepath.Join(gbconfig.BaseDir(), "run")
	}
	return filepath.Dir(pwnboxSockPath())
}

func daemonPIDPath() string {
	return filepath.Join(pwnboxRunDir(), "pwnbox-daemon.pid")
}

func daemonLockPath() string {
	return filepath.Join(pwnboxRunDir(), "pwnbox-daemon.lock")
}

// daemonAdminTokenPath TCP 模式的管理 token 文件（unix socket 模式不启用鉴权）
func daemonAdminTokenPath() string {
	return filepath.Join(gbconfig.BaseDir(), "run", "admin.token")
}

// ensureDaemonAdminToken 读取已有 token；不存在则生成 32 字节随机值（hex 编码）写入，0600。
func ensureDaemonAdminToken() (string, error) {
	path := daemonAdminTokenPath()
	if data, err := os.ReadFile(path); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			return token, nil
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token), 0600); err != nil {
		return "", err
	}
	return token, nil
}

func readDaemonAdminToken() (string, error) {
	path := daemonAdminTokenPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read pwnbox admin token %s: %w (is the daemon running?)", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("pwnbox admin token %s is empty", path)
	}
	return token, nil
}

// daemonAuthMiddleware TCP 模式强制 Bearer token；/v1/health 豁免（探活）。
func daemonAuthMiddleware(token string, next http.Handler) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			writeError(w, http.StatusUnauthorized, fmt.Errorf("missing or invalid admin token"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// setDaemonAuthHeader TCP 模式下自动附带 admin token；/v1/health 与服务端豁免保持一致。
func setDaemonAuthHeader(req *http.Request) error {
	if pwnboxTCPAddr() == "" || req.URL.Path == "/v1/health" {
		return nil
	}
	token, err := readDaemonAdminToken()
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

func newDaemonCommand() *cobra.Command {
	var foreground bool
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the Gamebox local daemon",
	}
	cmd.PersistentFlags().BoolVar(&foreground, "foreground", false, "Run daemon in the foreground")
	cmd.AddCommand(&cobra.Command{
		Use:   "start",
		Short: "Start the daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			return ensureGameboxDaemon()
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show daemon status",
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := daemonRequest(context.Background(), http.MethodGet, "/v1/health", nil)
			if err != nil {
				return err
			}
			fmt.Println(string(resp))
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(daemonPIDPath())
			if err != nil {
				return fmt.Errorf("daemon not running")
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				return err
			}
			// 先校验 PID 再发 HTTP 请求：端口可能已经被另一个服务复用，
			// 不能因它碰巧返回 200 就跳过身份校验。
			if !daemonPIDFileMatches(pid, daemonPIDPath()) {
				_ = os.Remove(daemonPIDPath())
				return fmt.Errorf("daemon pid %d is not a pwnbox daemon process (PID reused?), removed stale pid file", pid)
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
			defer cancel()
			shutdownAllowed := true
			if owner, responded := daemonHealthHome(ctx); responded && !sameDaemonHome(owner, gbconfig.BaseDir()) {
				shutdownAllowed = false
			}
			if shutdownAllowed {
				if _, err := daemonRequest(ctx, http.MethodPost, "/v1/shutdown", nil); err == nil {
					return waitForProcessExitContext(ctx, pid, 15*time.Second)
				}
			}
			if !daemonPIDFileMatches(pid, daemonPIDPath()) {
				_ = os.Remove(daemonPIDPath())
				return fmt.Errorf("daemon pid %d identity changed while stopping", pid)
			}
			p, err := os.FindProcess(pid)
			if err != nil {
				return err
			}
			if err := p.Signal(syscall.SIGTERM); err != nil {
				if killErr := p.Kill(); killErr != nil {
					return fmt.Errorf("stop daemon signal failed: %v; kill failed: %w", err, killErr)
				}
				return waitForProcessExitContext(ctx, pid, 5*time.Second)
			}
			if err := waitForProcessExitContext(ctx, pid, 5*time.Second); err != nil {
				if killErr := p.Kill(); killErr != nil {
					return fmt.Errorf("%v; kill failed: %w", err, killErr)
				}
				return waitForProcessExitContext(ctx, pid, 5*time.Second)
			}
			return nil
		},
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !foreground {
			return cmd.Help()
		}
		return runGameboxDaemon()
	}
	return cmd
}

func ensureGameboxDaemon() error {
	if daemonPing() == nil {
		return nil
	}
	// 串行化「检查-启动」序列，防止并发 fork 出多个 daemon
	unlock, err := lockDaemonStartup()
	if err != nil {
		return err
	}
	defer unlock()
	pingErr := daemonPing()
	if pingErr == nil {
		return nil
	}
	if data, err := os.ReadFile(daemonPIDPath()); err == nil {
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
		if convErr == nil && pid > 0 {
			if processRunning(pid) {
				if err := recoverStaleGameboxDaemonPID(pid); err != nil {
					return fmt.Errorf("daemon pid %d is running but health check failed: %w (%v)", pid, pingErr, err)
				}
			} else {
				_ = os.Remove(daemonPIDPath())
			}
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := ensureDaemonRunDir(pwnboxRunDir()); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(pwnboxRunDir(), "pwnbox-daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open daemon log: %w", err)
	}
	defer logFile.Close()
	cmd := exec.Command(exe, "daemon", "--foreground")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	sysprocess.SetHidden(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if daemonPing() == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become ready at %s", pwnboxSockPath())
}

func recoverStaleGameboxDaemonPID(pid int) error {
	if !daemonPIDFileMatches(pid, daemonPIDPath()) {
		// pid 不活或身份不符（PID 被无关进程复用）：不得发请求/信号，按 stale 清理 pid 文件
		_ = os.Remove(daemonPIDPath())
		return nil
	}
	if _, err := daemonRequest(context.Background(), http.MethodPost, "/v1/shutdown", nil); err == nil {
		if waitForProcessExit(pid, 18*time.Second) == nil {
			_ = os.Remove(daemonPIDPath())
			return nil
		}
	}
	if !daemonPIDFileMatches(pid, daemonPIDPath()) {
		// PID 被无关进程复用：不得发信号，按 stale 清理 pid 文件
		_ = os.Remove(daemonPIDPath())
		return nil
	}
	if runtime.GOOS == "windows" {
		p, err := os.FindProcess(pid)
		if err != nil {
			_ = os.Remove(daemonPIDPath())
			return nil
		}
		_ = p.Kill()
		time.Sleep(500 * time.Millisecond)
	} else {
		recoverKillDaemonCascade(pid)
	}
	_ = os.Remove(daemonPIDPath())
	return nil
}

func daemonPing() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := daemonRequest(ctx, http.MethodGet, "/v1/health", nil)
	return err
}

func daemonHealthHome(ctx context.Context) (string, bool) {
	data, err := daemonRequest(ctx, http.MethodGet, "/v1/health", nil)
	if err != nil {
		return "", false
	}
	var health struct {
		Home   string `json:"home"`
		Socket string `json:"socket"`
	}
	if json.Unmarshal(data, &health) != nil {
		return "", true
	}
	if strings.TrimSpace(health.Home) != "" {
		return filepath.Clean(health.Home), true
	}
	if strings.TrimSpace(health.Socket) != "" {
		return filepath.Clean(filepath.Dir(filepath.Dir(health.Socket))), true
	}
	return "", true
}

func sameDaemonHome(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func waitForProcessExit(pid int, timeout time.Duration) error {
	return waitForProcessExitContext(context.Background(), pid, timeout)
}

func waitForProcessExitContext(ctx context.Context, pid int, timeout time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if !processRunning(pid) {
		return nil
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("daemon process %d did not exit within %s", pid, timeout)
		case <-ticker.C:
			if !processRunning(pid) {
				return nil
			}
		}
	}
}

func stopAllDaemonVMs() {
	daemon := getDaemon()
	for attempt := 0; attempt < 2; attempt++ {
		states := daemon.List()
		if len(states) == 0 {
			break
		}
		for _, state := range states {
			if state == nil || strings.TrimSpace(state.Name) == "" {
				continue
			}
			if err := daemon.Stop(state.Name); err != nil {
				tag := ""
				if attempt > 0 {
					tag = " (retry)"
				}
				fmt.Fprintf(os.Stderr, "stop VM %s during daemon shutdown failed%s: %v\n", state.Name, tag, err)
			}
		}
	}
}

func runGameboxDaemon() error {
	if err := ensureDaemonRunDir(pwnboxRunDir()); err != nil {
		return err
	}
	if data, err := os.ReadFile(daemonPIDPath()); err == nil {
		pidStr := strings.TrimSpace(string(data))
		pid, convErr := strconv.Atoi(pidStr)
		if convErr != nil || pid <= 0 {
			_ = os.Remove(daemonPIDPath())
		} else if processRunning(pid) && daemonPIDFileMatches(pid, daemonPIDPath()) {
			return fmt.Errorf("daemon already running with pid %d", pid)
		} else {
			_ = os.Remove(daemonPIDPath())
		}
	}
	store, err := getStateStore()
	if err != nil {
		return err
	}
	networkName := "unix"
	listenAddr := pwnboxSockPath()
	if addr := pwnboxTCPAddr(); addr != "" {
		if err := validateLoopbackTCPAddr(addr); err != nil {
			return err
		}
		networkName = "tcp"
		listenAddr = addr
	} else {
		// 不 unlink 活 daemon 的 socket：仅当健康检查失败（stale socket）时才删除
		if _, statErr := os.Stat(listenAddr); statErr == nil {
			if daemonPing() == nil {
				return fmt.Errorf("daemon already serving at %s", listenAddr)
			}
			_ = os.Remove(listenAddr)
		}
	}
	lis, err := net.Listen(networkName, listenAddr)
	if err != nil {
		return err
	}
	if networkName == "unix" {
		if err := os.Chmod(listenAddr, 0600); err != nil {
			_ = lis.Close()
			return err
		}
	}
	defer lis.Close()
	if networkName == "unix" {
		defer os.Remove(listenAddr)
	}
	if err := os.WriteFile(daemonPIDPath(), []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		_ = lis.Close()
		return err
	}
	defer os.Remove(daemonPIDPath())

	// daemon.addr 使「实际监听地址」成为数据目录内可查的事实：
	// 桌面端多开或迁移时先读取它，避免误连默认端口或其他实例。
	if networkName == "tcp" {
		addrPath := filepath.Join(pwnboxRunDir(), "daemon.addr")
		if err := os.WriteFile(addrPath, []byte(pwnboxTCPAddr()), 0600); err != nil {
			_ = lis.Close()
			return err
		}
		defer os.Remove(addrPath)
	}

	ctx, stop := signalContext()
	defer stop()
	handler, ds := newDaemonHTTPServer(store, stop)
	if err := ds.proxy.Reconcile(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "daemon startup: proxy reconcile failed: %v\n", err)
	}
	if networkName == "tcp" {
		token, err := ensureDaemonAdminToken()
		if err != nil {
			return err
		}
		handler = daemonAuthMiddleware(token, handler)
	}
	// 不加 ReadTimeout/WriteTimeout：/v1/containers/{id}/exec/stream 是 hijack 长连接，
	// create/images/load 可能分钟级；ReadHeaderTimeout 防慢速 header 占用连接，IdleTimeout 回收空闲 keep-alive。
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go ds.imageGCLoop(ctx)
	go func() {
		<-ctx.Done()
		ds.cancelAllInitJobs()
		stopAllDaemonVMs()
		_ = ds.proxy.Close()
		_ = ds.agentPool.close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(lis); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func ensureDaemonRunDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.Chmod(dir, 0700)
}

func newDaemonHTTPServer(store *container.StateStore, shutdown ...context.CancelFunc) (http.Handler, *daemonServer) {
	var shutdownFunc context.CancelFunc
	if len(shutdown) > 0 {
		shutdownFunc = shutdown[0]
	}
	ds := &daemonServer{
		store:              store,
		proxy:              container.NewPortProxyManager(store, gbconfig.VMDir()),
		agentPool:          newAgentConnPool(),
		healthReadyTTL:     3 * time.Second,
		usedPorts:          make(map[int]string),
		imageInflight:      make(map[string]bool),
		statusRefreshCache: make(map[string]statusRefreshEntry),
		preboundLis:        make(map[string]net.Listener),
		shutdown:           shutdownFunc,
	}
	ds.proxy.SetBindAddress(proxyBindAddr())
	defaultDaemonServer = ds
	// VM 停止/崩溃/重启时清掉该 VM agent 端口的缓存 gRPC 连接与代理连接（旧 token 的连接不再可用）
	vmlib.OnVMTeardown = func(_ string, agentPort int) {
		ds.agentPool.closePort(agentPort)
		ds.proxy.EvictAgent(agentPort)
	}
	// warm up in-memory port index from persisted state
	ds.rebuildPortIndex()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", ds.handleHealth)
	mux.HandleFunc("/v1/shutdown", ds.handleShutdown)
	mux.HandleFunc("/v1/images/load", ds.handleImageLoad)
	mux.HandleFunc("/v1/images", ds.handleImages)
	mux.HandleFunc("/v1/containers/create", ds.handleContainerCreate)
	mux.HandleFunc("/v1/containers/", ds.handleContainerByID)
	mux.HandleFunc("/v1/containers", ds.handleContainers)
	mux.HandleFunc("/v1/networks/create", ds.handleNetworkCreate)
	mux.HandleFunc("/v1/networks/", ds.handleNetworkByName)
	mux.HandleFunc("/v1/networks", ds.handleNetworks)
	mux.HandleFunc("/v1/proxies", ds.handleProxies)
	mux.HandleFunc("/v1/vm/config", ds.handleVMConfig)
	mux.HandleFunc("/v1/vm/ensure", ds.handleVMEnsure)
	mux.HandleFunc("/v1/init/status", ds.handleInitStatus)
	mux.HandleFunc("/v1/init/ack", ds.handleInitAck)
	mux.HandleFunc("/v1/init/finish", ds.handleInitFinish)
	mux.HandleFunc("/v1/init/cancel", ds.handleInitCancel)
	mux.HandleFunc("/v1/vm/snapshot", ds.handleVMSnapshot)
	// 虚拟机管理：列出运行中的 QEMU 并关闭残留进程（多次安装或异常退出后最常见的启动失败原因）
	mux.HandleFunc("/v1/vm/processes", ds.handleVMProcesses)
	mux.HandleFunc("/v1/vm/kill", ds.handleVMKill)
	return mux, ds
}

func (s *daemonServer) agentClient(agentPort int, token string) (agentv1.AgentServiceClient, error) {
	if s.agentPool == nil {
		s.agentPool = newAgentConnPool()
	}
	return s.agentPool.client(agentPort, token)
}

func (s *daemonServer) agentClientForState(ctx context.Context, state *container.PersistedState) (agentv1.AgentServiceClient, error) {
	if state == nil {
		return nil, fmt.Errorf("container state is nil")
	}
	agentPort := state.AgentPort
	agentToken := state.AgentToken
	if state.VMName != "" {
		if vmState, err := resolveVMState(ctx, state.VMName); err == nil && vmState != nil {
			agentPort = vmState.AgentPort
			agentToken = vmState.AgentToken
			state.AgentPort = vmState.AgentPort
			state.AgentToken = vmState.AgentToken
		}
	}
	return s.agentClient(agentPort, agentToken)
}

func daemonRequest(ctx context.Context, method, path string, body any) ([]byte, error) {
	var rdr *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(data)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://pwnbox"+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := setDaemonAuthHeader(req); err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, networkName, addr string) (net.Conn, error) {
			if tcpAddr := pwnboxTCPAddr(); tcpAddr != "" {
				return (&net.Dialer{}).DialContext(ctx, "tcp", tcpAddr)
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", pwnboxSockPath())
		},
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s", strings.TrimSpace(buf.String()))
	}
	return buf.Bytes(), nil
}

func daemonRawRequest(ctx context.Context, method, path string, body io.Reader, contentType string) ([]byte, error) {
	if body == nil {
		body = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://pwnbox"+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if err := setDaemonAuthHeader(req); err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, networkName, addr string) (net.Conn, error) {
			if tcpAddr := pwnboxTCPAddr(); tcpAddr != "" {
				return (&net.Dialer{}).DialContext(ctx, "tcp", tcpAddr)
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", pwnboxSockPath())
		},
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s", strings.TrimSpace(buf.String()))
	}
	return buf.Bytes(), nil
}

func decodeDaemonResponse(data []byte, out any) error {
	return json.Unmarshal(data, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *daemonServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	// fast path: return cached ready state within TTL
	s.healthMu.Lock()
	if s.healthReadyTTL > 0 && time.Now().Before(s.healthReadyAt) && s.healthCached != nil {
		cached := cloneMapAny(s.healthCached)
		s.healthMu.Unlock()
		writeJSON(w, http.StatusOK, cached)
		return
	}
	s.healthMu.Unlock()

	depCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	dependencies := daemonDependencyStatus(depCtx)
	vmSummary := daemonVMHealthSummary()
	if err := s.proxy.Reconcile(r.Context()); err != nil {
		s.healthMu.Lock()
		s.healthCached = nil
		s.healthReadyAt = time.Time{}
		s.healthMu.Unlock()
		resp := map[string]any{
			"ready":        false,
			"version":      version,
			"socket":       pwnboxSockPath(),
			"home":         gbconfig.BaseDir(),
			"guest_arch":   guestRuntimeArch(),
			"error":        err.Error(),
			"dependencies": dependencies,
		}
		addVMHealthSummary(resp, vmSummary)
		writeJSON(w, http.StatusOK, resp)
		return
	}
	resp := map[string]any{
		"ready":      true,
		"version":    version,
		"socket":     pwnboxSockPath(),
		"address":    pwnboxTCPAddr(),
		"guest_arch": guestRuntimeArch(),
		// home 随 health 明文返回（该端点本就免鉴权，只暴露目录名），
		// 桌面端据此判断「这个端口上应答的是不是我那个数据目录的实例」。
		"home":         gbconfig.BaseDir(),
		"dependencies": dependencies,
	}
	addVMHealthSummary(resp, vmSummary)
	s.healthMu.Lock()
	s.healthCached = cloneMapAny(resp)
	s.healthReadyAt = time.Now().Add(s.healthReadyTTL)
	s.healthMu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *daemonServer) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	if s.shutdown != nil {
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.shutdown()
		}()
	}
}

func cloneMapAny(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type vmHealthSummary struct {
	VM             string
	VMStatus       string
	VMCount        int
	RunningVMCount int
	VMs            []map[string]any
}

func daemonVMHealthSummary() vmHealthSummary {
	daemon := vmlib.NewDaemon(gbconfig.VMDir())
	states := daemon.List()
	sort.Slice(states, func(i, j int) bool {
		return states[i].Name < states[j].Name
	})

	summary := vmHealthSummary{
		VM:       defaultVMName(),
		VMStatus: "not_started",
		VMs:      make([]map[string]any, 0, len(states)),
	}
	runningNames := make([]string, 0, len(states))
	for _, state := range states {
		if state == nil {
			continue
		}
		running := daemon.IsAlive(state.PID)
		status := "stopped"
		if running {
			status = "running"
			runningNames = append(runningNames, state.Name)
		}
		item := map[string]any{
			"name":       state.Name,
			"status":     status,
			"running":    running,
			"pid":        state.PID,
			"arch":       normalizeRuntimeArch(state.Arch),
			"kernel":     state.Kernel,
			"memory_mb":  state.Memory,
			"cpus":       state.CPUs,
			"agent_port": state.AgentPort,
		}
		if state.StartedAt.IsZero() {
			item["uptime_seconds"] = int64(0)
		} else {
			item["started_at"] = state.StartedAt.Format(time.RFC3339)
			uptime := time.Since(state.StartedAt)
			if uptime < 0 {
				uptime = 0
			}
			item["uptime_seconds"] = int64(uptime.Seconds())
		}
		summary.VMs = append(summary.VMs, item)
	}
	summary.VMCount = len(summary.VMs)
	summary.RunningVMCount = len(runningNames)
	if len(runningNames) > 0 {
		summary.VM = strings.Join(runningNames, ", ")
		summary.VMStatus = "running"
		return summary
	}
	for _, item := range summary.VMs {
		if name, _ := item["name"].(string); name == summary.VM {
			summary.VMStatus = "stopped"
			return summary
		}
	}
	return summary
}

func addVMHealthSummary(resp map[string]any, summary vmHealthSummary) {
	resp["vm"] = summary.VM
	resp["vm_status"] = summary.VMStatus
	resp["vm_count"] = summary.VMCount
	resp["running_vm_count"] = summary.RunningVMCount
	resp["vms"] = summary.VMs
}

func daemonDependencyStatus(ctx context.Context) []map[string]string {
	detector := platform.NewDetector()
	results := detector.CheckAllCached(ctx, 60*time.Second)
	dependencies := make([]map[string]string, 0, len(results))
	for _, result := range results {
		dependencies = append(dependencies, map[string]string{
			"name":         result.Name,
			"status":       result.Status,
			"detail":       result.Detail,
			"install_hint": result.InstallHint,
		})
	}
	return dependencies
}

// refreshContainerStatusFromAgent 用 guest agent 的 ListContainers 校正 running 容器的状态与 IP。
// 若 agent 不可达或 VM 未启动，静默回退并复用缓存；仅对 running 容器刷新，非 running 直接返回。
func (s *daemonServer) refreshContainerStatusFromAgent(state *container.PersistedState) *container.PersistedState {
	if state == nil || state.Status != "running" {
		return state
	}
	agentPort := state.AgentPort
	if state.VMName != "" {
		// 只读刷新不得触发 VM 冷启动；VM 停止时回退到持久化的 agent 地址，
		// 后续 connectAgentQuick 失败后按缓存状态返回
		if vmState := peekVMState(state.VMName); vmState != nil {
			agentPort = vmState.AgentPort
			state.AgentPort = vmState.AgentPort
			state.AgentToken = vmState.AgentToken
		}
	}
	if agentPort == 0 {
		return state
	}

	s.statusRefreshMu.Lock()
	if entry, ok := s.statusRefreshCache[state.ID]; ok && time.Since(entry.at) < entry.ttl {
		if entry.status != state.Status || entry.ip != state.IP {
			state.Status = entry.status
			state.IP = entry.ip
			_ = s.store.SaveContainer(state)
		}
		s.statusRefreshMu.Unlock()
		return state
	}
	s.statusRefreshMu.Unlock()

	client, conn, err := connectAgentQuick(agentPort)
	if err != nil {
		return state
	}
	defer conn.Close()

	listCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := client.ListContainers(listCtx, &agentv1.ListContainersRequest{})
	if err != nil {
		return state
	}
	var guest *agentv1.Container
	for _, c := range resp.GetContainers() {
		if c != nil && c.Id == state.ID {
			guest = c
			break
		}
	}

	changed := false
	if guest == nil {
		if state.Status != "stopped" {
			state.Status = "stopped"
			changed = true
		}
	} else {
		if guest.Status != "" && guest.Status != state.Status {
			state.Status = guest.Status
			changed = true
		}
		if guest.Ip != "" && guest.Ip != state.IP {
			state.IP = guest.Ip
			changed = true
		}
	}
	if changed {
		_ = s.store.SaveContainer(state)
	}
	s.statusRefreshMu.Lock()
	s.statusRefreshCache[state.ID] = statusRefreshEntry{status: state.Status, ip: state.IP, at: time.Now(), ttl: 5 * time.Second}
	s.statusRefreshMu.Unlock()
	return state
}

func (s *daemonServer) handleContainers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	list, err := s.store.ListContainers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	// 仅对 running 容器从 agent 刷新真实状态；失败或 VM 未启动时静默回退到持久化状态
	for _, st := range list {
		if st != nil && st.Status == "running" {
			st = s.refreshContainerStatusFromAgent(st)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *daemonServer) handleImages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	mgr, err := getImageManager()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if ref := strings.TrimSpace(r.URL.Query().Get("ref")); ref != "" {
		info, err := mgr.Get(r.Context(), ref)
		if err != nil {
			writeError(w, http.StatusNotFound, err)
			return
		}
		writeJSON(w, http.StatusOK, info)
		return
	}
	images, err := mgr.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, images)
}

func (s *daemonServer) handleImageLoad(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	mgr, err := getImageManager()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	tag := r.URL.Query().Get("tag")
	platform := r.URL.Query().Get("platform")

	// digest skip: if tag already exists with matching digest, skip re-import
	if tag != "" {
		if existing, err := mgr.Get(r.Context(), tag); err == nil && existing.Digest != "" {
			// peek at the archive digest without fully loading
			if skipDigest := r.URL.Query().Get("digest"); skipDigest != "" && skipDigest == existing.Digest {
				writeJSON(w, http.StatusOK, imageLoadResponse{Images: []image.LoadedImage{{
					Name:         existing.Name,
					Tag:          existing.Tag,
					Digest:       existing.Digest,
					Size:         existing.Size,
					SourceFormat: "cached",
				}}})
				return
			}
		}
	}

	body := http.MaxBytesReader(w, r.Body, maxImageLoadBodyBytes)
	defer body.Close()
	result, err := mgr.Load(r.Context(), body, image.LoadOptions{
		Tag:      tag,
		Platform: platform,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, imageLoadResponse{Images: result.Images})
}

func (s *daemonServer) handleContainerCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	var req containerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.createContainer(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *daemonServer) handleContainerByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/containers/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("container id required"))
		return
	}
	id := parts[0]
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			st, err := s.store.GetContainer(id)
			if err != nil {
				writeError(w, http.StatusNotFound, err)
				return
			}
			st = s.refreshContainerStatusFromAgent(st)
			writeJSON(w, http.StatusOK, stateToContainerResponse(st))
		case http.MethodDelete:
			if err := s.removeContainer(r.Context(), id); err != nil {
				writeError(w, http.StatusBadRequest, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
		default:
			writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		}
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	switch parts[1] {
	case "start":
		resp, err := s.startContainer(r.Context(), id)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case "stop":
		if err := s.stopContainer(r.Context(), id); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"stopped": true})
	case "exec":
		if len(parts) > 2 && parts[2] == "stream" {
			if err := s.streamExecContainer(w, r, id); err != nil {
				writeError(w, http.StatusBadRequest, err)
			}
			return
		}
		resp, err := s.execContainer(r.Context(), id, r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case "logs":
		resp, err := s.containerLogs(r.Context(), id, r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeError(w, http.StatusNotFound, fmt.Errorf("unknown action"))
	}
}

func (s *daemonServer) execContainer(ctx context.Context, id string, body io.Reader) (*execResponse, error) {
	var req execRequest
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return nil, err
	}
	if len(req.Command) == 0 {
		return nil, fmt.Errorf("command required")
	}
	state, err := s.store.GetContainer(id)
	if err != nil {
		return nil, err
	}
	if state.Status != "running" {
		return nil, fmt.Errorf("container %s is not running", shortID(state.ID))
	}
	if state.AgentPort == 0 {
		return nil, fmt.Errorf("container %s has no agent port", shortID(state.ID))
	}
	client, err := s.agentClientForState(ctx, state)
	if err != nil {
		return nil, err
	}
	resp, err := client.ExecCommand(ctx, &agentv1.ExecCommandRequest{
		ContainerId: state.ID,
		Command:     req.Command,
		Env:         req.Env,
		WorkingDir:  req.WorkingDir,
	})
	if err != nil {
		return nil, err
	}
	return &execResponse{ExitCode: resp.ExitCode, Stdout: resp.Stdout, Stderr: resp.Stderr, Error: resp.Error}, nil
}

func (s *daemonServer) streamExecContainer(w http.ResponseWriter, r *http.Request, id string) error {
	var req execRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return err
	}
	if len(req.Command) == 0 {
		return fmt.Errorf("command required")
	}
	state, err := s.store.GetContainer(id)
	if err != nil {
		return err
	}
	if state.Status != "running" {
		return fmt.Errorf("container %s is not running", shortID(state.ID))
	}
	agentPort := state.AgentPort
	if state.VMName != "" {
		if vmState, err := resolveVMState(r.Context(), state.VMName); err == nil && vmState != nil {
			agentPort = vmState.AgentPort
		}
	}
	if agentPort == 0 {
		return fmt.Errorf("container %s has no agent port", shortID(state.ID))
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return fmt.Errorf("hijacking unsupported")
	}
	rawConn, rw, err := hijacker.Hijack()
	if err != nil {
		return err
	}
	closeConn := func() { _ = rawConn.Close() }
	// 先返回 101，避免客户端在 agent 连接阶段长时间等待
	if _, err := rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: gamebox-exec\r\nConnection: Upgrade\r\n\r\n"); err != nil {
		closeConn()
		return err
	}
	if err := rw.Flush(); err != nil {
		closeConn()
		return err
	}
	// 101 已发送，此后 setup 失败不再往流里写 JSON，仅关闭连接让客户端以 EOF 结束会话
	setupFail := func(err error) {
		log.Printf("exec stream setup failed for container %s: %v", shortID(id), err)
		closeConn()
	}
	// 10s 内必须完成 agent 连接与 stream 建立
	if err := rawConn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		setupFail(err)
		return nil
	}

	client, conn, err := connectAgentQuick(agentPort)
	if err != nil {
		setupFail(err)
		return nil
	}
	defer conn.Close()

	// 双向流的 ctx 与流同生命周期：不能像普通 unary RPC 那样在创建后立刻 cancel。
	// 这里只给「建流 + 发 Start」设一个 8s 超时定时器，成功后停止定时器并交由 defer 释放。
	setupCtx, setupCancel := context.WithCancel(r.Context())
	setupTimer := time.AfterFunc(8*time.Second, setupCancel)
	stream, err := client.ExecInteractive(setupCtx)
	if err != nil {
		setupTimer.Stop()
		setupCancel()
		setupFail(err)
		return nil
	}
	if err := stream.Send(&agentv1.ExecInteractiveRequest{
		Payload: &agentv1.ExecInteractiveRequest_Start{
			Start: &agentv1.ExecInteractiveStart{
				ContainerId: state.ID,
				Command:     req.Command,
				Env:         req.Env,
				Tty:         req.TTY,
			},
		},
	}); err != nil {
		setupTimer.Stop()
		setupCancel()
		setupFail(err)
		return nil
	}
	setupTimer.Stop()
	defer setupCancel()
	// stream 已建立，清除 hijacked conn 的 deadline，后续为长连接
	if err := rawConn.SetDeadline(time.Time{}); err != nil {
		setupFail(err)
		return nil
	}

	var writeMu sync.Mutex
	writeFrameSafe := func(frameType byte, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return writeExecFrame(rawConn, frameType, payload)
	}
	errCh := make(chan error, 2)
	// stdin reader: client -> gRPC stream
	go func() {
		defer func() { _ = stream.CloseSend() }()
		for {
			frameType, payload, err := readExecFrame(rw)
			if err != nil {
				errCh <- nil
				return
			}
			switch frameType {
			case execFrameStdin:
				if err := stream.Send(&agentv1.ExecInteractiveRequest{
					Payload: &agentv1.ExecInteractiveRequest_StdinData{StdinData: payload},
				}); err != nil {
					errCh <- err
					return
				}
			case execFrameStdinClose:
				errCh <- nil
				return
			}
		}
	}()
	// stdout reader: gRPC stream -> client
	go func() {
		for {
			resp, err := stream.Recv()
			if err != nil {
				if err == io.EOF {
					errCh <- nil
				} else {
					errCh <- err
				}
				return
			}
			switch p := resp.Payload.(type) {
			case *agentv1.ExecInteractiveResponse_StdoutData:
				if err := writeFrameSafe(execFrameStdout, p.StdoutData); err != nil {
					errCh <- err
					return
				}
			case *agentv1.ExecInteractiveResponse_StderrData:
				if err := writeFrameSafe(execFrameStderr, p.StderrData); err != nil {
					errCh <- err
					return
				}
			case *agentv1.ExecInteractiveResponse_ExitCode:
				if err := writeFrameSafe(execFrameExit, []byte(strconv.Itoa(int(p.ExitCode)))); err != nil {
					errCh <- err
					return
				}
				errCh <- nil
				return
			case *agentv1.ExecInteractiveResponse_Error:
				_ = writeFrameSafe(execFrameError, []byte(p.Error))
				errCh <- fmt.Errorf("%s", p.Error)
				return
			}
		}
	}()
	// 等待两个 goroutine 都退出，防止泄漏
	<-errCh
	rawConn.Close()
	<-errCh
	return nil
}

func (s *daemonServer) containerLogs(ctx context.Context, id string, body io.Reader) (*logsResponse, error) {
	var req logsRequest
	if body != nil {
		_ = json.NewDecoder(body).Decode(&req)
	}
	state, err := s.store.GetContainer(id)
	if err != nil {
		return nil, err
	}
	if state.AgentPort == 0 {
		return nil, fmt.Errorf("container %s has no agent port", shortID(state.ID))
	}
	client, err := s.agentClientForState(ctx, state)
	if err != nil {
		return nil, err
	}
	logPath := fmt.Sprintf("/var/log/containers/%s.log", state.ID)
	command := []string{"cat", logPath}
	if tail := strings.TrimSpace(req.Tail); tail != "" {
		n, err := strconv.Atoi(tail)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("invalid tail %q", req.Tail)
		}
		command = []string{"tail", "-n", strconv.Itoa(n), logPath}
	}
	resp, err := client.ExecInVM(ctx, &agentv1.ExecCommandRequest{Command: command})
	if err != nil {
		return nil, err
	}
	return &logsResponse{Stdout: resp.Stdout, Stderr: resp.Stderr, Error: resp.Error}, nil
}

func readExecFrame(r io.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > 1<<20 {
		return 0, nil, fmt.Errorf("exec frame too large")
	}
	payload := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return header[0], payload, nil
}

func writeExecFrame(w io.Writer, frameType byte, payload []byte) error {
	if len(payload) > 1<<20 {
		return fmt.Errorf("exec frame too large")
	}
	header := make([]byte, 5)
	header[0] = frameType
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

func (s *daemonServer) createContainer(ctx context.Context, req containerCreateRequest) (_ *containerResponse, retErr error) {
	if strings.TrimSpace(req.Image) == "" {
		return nil, fmt.Errorf("image required")
	}
	if req.RestartPolicy == "" {
		req.RestartPolicy = "no"
	}
	if req.ID == "" {
		req.ID = genID()
	}
	if req.Name == "" {
		req.Name = shortID(req.ID)
	}
	var err error
	// use in-memory port index instead of scanning all container/proxy JSON files
	portSnap := s.portIndexSnapshot()
	delete(portSnap, 0) // exclude zero (auto-assign placeholder)
	// remove current container's own ports from snapshot (re-create scenario)
	for port, cid := range portSnap {
		if cid == req.ID {
			delete(portSnap, port)
		}
	}
	usedSet := make(map[int]struct{}, len(portSnap))
	ownersMap := make(map[string]string, len(portSnap))
	for port, cid := range portSnap {
		usedSet[port] = struct{}{}
		ownersMap[portUsageKey("tcp", port)] = cid
	}
	portUsage := &tcpPortUsage{used: usedSet, owners: ownersMap}
	originalPorts := req.Ports
	var prebound []net.Listener
	req.Ports, prebound, err = normalizePortPublishesWithUsage(req.Ports, portUsage.used)
	if err != nil {
		return nil, err
	}
	if len(prebound) > 0 {
		s.storePreboundListeners(req.ID, originalPorts, req.Ports, prebound)
		defer func() {
			if retErr != nil {
				s.closePreboundListeners(req.ID)
			}
		}()
	}
	injectPublishedPortEnv(&req)
	if err := validatePortPublishesWithUsage(req.ID, req.Network, req.Ports, portUsage.owners); err != nil {
		return nil, err
	}
	requestedArch, err := validateRuntimeArch(req.Arch)
	if err != nil {
		return nil, err
	}
	imagePlatform := platformForArch(requestedArch)
	vmLabel := initVMName(req.VM)
	// 拉镜像与 VM 启动可能耗时数分钟，在 s.mu 之外执行；resolveVMState 内部走 per-VM 锁，
	// 与 /v1/vm/ensure 共用，并发 create 同一架构只起一台 VM
	if ref, err := image.ParseImageReference(req.Image); err == nil {
		keepRef := ref.StoreName + ":" + ref.Tag
		s.addImageInflight(keepRef)
		defer s.removeImageInflight(keepRef)
	}
	initHub.add(vmLabel, "image", "image", "", "", fmt.Sprintf("检查工具链镜像：%s", req.Image))
	if err := ensureImage(ctx, req.Image, req.RegistryAuth, imagePlatform, func(level, text string) {
		initHub.add(vmLabel, "image", "image", level, "", text)
	}); err != nil {
		initHub.add(vmLabel, "image", "image", "warn", "", fmt.Sprintf("工具链镜像准备失败：%v", err))
		return nil, err
	}
	initHub.add(vmLabel, "image", "image", "ok", "", fmt.Sprintf("宿主机工具链镜像就绪：%s", req.Image))
	mgr, err := getImageManager()
	if err != nil {
		return nil, err
	}
	imageArch := requestedArch
	if imgInfo, getErr := mgr.Get(ctx, req.Image); getErr == nil && strings.TrimSpace(imgInfo.Arch) != "" {
		imageArch, err = validateRuntimeArch(imgInfo.Arch)
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", req.Image, err)
		}
	}
	if imageArch == "" {
		imageArch, err = resolveRuntimeArch("")
		if err != nil {
			return nil, err
		}
	}
	if requestedArch != "" && imageArch != requestedArch {
		return nil, fmt.Errorf("image %s is linux/%s, want linux/%s", req.Image, imageArch, requestedArch)
	}
	if isDefaultVMName(req.VM) {
		req.VM = defaultVMNameForArch(imageArch)
	}
	// resolve VM once; pass to ensureNetwork to avoid a second resolveVMState call
	vmState, err := resolveVMState(ctx, req.VM)
	if err != nil {
		return nil, err
	}
	vmArch, err := validateRuntimeArch(vmState.Arch)
	if err != nil {
		return nil, fmt.Errorf("VM %s: %w", vmState.Name, err)
	}
	if vmArch != "" && vmArch != imageArch {
		return nil, fmt.Errorf("VM %s is linux/%s, image %s is linux/%s", vmState.Name, vmArch, req.Image, imageArch)
	}
	// ensureNetwork 首次创建走 guest RPC，可能秒级；在 s.mu 外执行（幂等，
	// 并发同名由 guest 侧 already exists 兜底），避免持锁序列化慢 RPC
	if err := s.ensureNetwork(ctx, req.Network, vmState); err != nil {
		return nil, err
	}
	if isUserBridgeNetwork(req.Network) {
		initHub.add(vmLabel, "container", "container", "", "", fmt.Sprintf("容器网络已就绪：%s", req.Network))
	}

	// 锁内复核端口/网络并准备 guest 调用参数（锁外期间其他 create 可能抢占了端口，按最新端口索引复核）
	prepare := func() (agentv1.AgentServiceClient, *agentv1.ContainerConfig, error) {
		s.mu.Lock()
		defer s.mu.Unlock()

		owners := make(map[string]string)
		for port, cid := range s.portIndexSnapshot() {
			owners[portUsageKey("tcp", port)] = cid
		}
		if err := validatePortPublishesWithUsage(req.ID, req.Network, req.Ports, owners); err != nil {
			return nil, nil, err
		}
		if len(req.Command) == 0 {
			if imgCfg, err := mgr.GetImageConfig(ctx, req.Image); err == nil {
				req.Command = append(req.Command, imgCfg.Entrypoint...)
				req.Command = append(req.Command, imgCfg.Cmd...)
				req.WorkingDir = imgCfg.WorkingDir
				if len(imgCfg.Env) > 0 && req.Env == nil {
					req.Env = make(map[string]string)
				}
				for _, e := range imgCfg.Env {
					if k, v, ok := strings.Cut(e, "="); ok {
						if _, exists := req.Env[k]; !exists {
							req.Env[k] = v
						}
					}
				}
			}
		}
		registryPort := registryPortForVM(vmState)
		if err := ensureRegistryForVM(vmState); err != nil {
			return nil, nil, fmt.Errorf("host registry for VM %s on port %d unavailable: %w", vmState.Name, registryPort, err)
		}
		client, err := s.agentClient(vmState.AgentPort, vmState.AgentToken)
		if err != nil {
			return nil, nil, err
		}
		cfg := &agentv1.ContainerConfig{
			Id:            req.ID,
			Name:          req.Name,
			Image:         req.Image,
			Command:       req.Command,
			Env:           req.Env,
			WorkingDir:    req.WorkingDir,
			NetworkMode:   req.Network,
			RestartPolicy: req.RestartPolicy,
			Privileged:    req.Privileged,
			AllowInternet: req.AllowInternet,
			PortPublish:   req.Ports,
		}
		if req.Resources != nil {
			cfg.Resources = &agentv1.ResourceLimits{Cpus: req.Resources.CPUs, Memory: req.Resources.Memory}
		}
		return client, cfg, nil
	}
	client, cfg, err := prepare()
	if err != nil {
		initHub.add(vmLabel, "container", "container", "warn", "", fmt.Sprintf("准备创建容器失败：%v", err))
		return nil, err
	}
	initHub.add(vmLabel, "container", "container", "", "", fmt.Sprintf("创建做题容器 %s（镜像 %s）", req.ID, req.Image))
	initHub.add(vmLabel, "container", "container", "", "", "已连接来宾 Agent，等待虚拟机内导入镜像并创建容器…")

	// guest 内建网/拉镜像/建容器可能分钟级，慢 RPC 在 s.mu 外执行，避免阻塞 start/stop/remove。
	// 同网络的并发 create 按网络名串行：IPAM 每次从磁盘重建，锁覆盖 IP 分配到容器状态落库，
	// 否则两个并发 create 读到相同已用集合会分配同一 IP。
	if isUserBridgeNetwork(req.Network) {
		unlock := networkIPAMLocks.Lock(req.Network)
		defer unlock()
	}
	if err := hydrateBridgeNetworking(ctx, s.store, client, req.Network, req.ID, cfg); err != nil {
		return nil, err
	}
	createStart := time.Now()
	if _, err := client.CreateContainer(ctx, &agentv1.CreateContainerRequest{Config: cfg}); err != nil {
		// guest 里残留同名容器（host 状态丢失、上次删除中途失败）时，create 会报 already exists 且
		// start/delete 都会因 host 无记录而失败。此时把 guest 残留删掉重试一次，避免永久卡死。
		if !isAlreadyExistsErr(err) {
			initHub.add(vmLabel, "container", "container", "warn", "", fmt.Sprintf("创建容器失败：%v", err))
			return nil, err
		}
		// guest 里已有同名容器（host 状态文件丢失、上次删除中断、VM 重启前的残留等）。
		// 删除重建要连带清 containerd 快照，链路脆弱且会丢镜像层；优先「收养」现存容器，
		// 只有镜像确实不一致时才走删除+清快照+重建。
		adopted := false
		if gresp, gerr := client.GetContainer(ctx, &agentv1.GetContainerRequest{ContainerId: req.ID}); gerr == nil {
			if existing := gresp.GetContainer(); existing != nil {
				if sameImageRef(existing.GetImage(), cfg.Image) {
					adopted = true
					log.Printf("create %s: adopting existing guest container (image=%s status=%s)", req.ID, existing.GetImage(), existing.GetStatus())
				} else {
					log.Printf("create %s: guest container image mismatch (%s != %s), recreating", req.ID, existing.GetImage(), cfg.Image)
				}
			} else if gresp.GetError() != "" {
				log.Printf("create %s: get guest container: %s", req.ID, gresp.GetError())
			}
		} else {
			log.Printf("create %s: get guest container failed: %v", req.ID, gerr)
		}
		if !adopted {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			if _, derr := client.DeleteContainer(cleanupCtx, &agentv1.DeleteContainerRequest{ContainerId: req.ID}); derr != nil {
				log.Printf("create %s: cleanup guest container failed: %v", req.ID, derr)
			}
			// guest agent 的内存表里没有该容器时 RPC 删不掉，但 containerd 里可能同时残留
			// container 对象与 snapshot（VM 重启、上次删除中断）。直接用 ctr 逐层清：
			// 先杀 task，再删 container，最后删 snapshot，否则 create 永远撞 already exists。
			purgeScript := strings.Join([]string{
				"ctr -a /run/containerd/containerd.sock -n default tasks kill -s SIGKILL " + req.ID + " >/dev/null 2>&1 || true",
				"ctr -a /run/containerd/containerd.sock -n default tasks rm -f " + req.ID + " >/dev/null 2>&1 || true",
				"ctr -a /run/containerd/containerd.sock -n default containers delete " + req.ID + " >/dev/null 2>&1 || true",
				"ctr -a /run/containerd/containerd.sock -n default snapshots rm " + req.ID + " >/dev/null 2>&1 || true",
				"echo PURGED",
			}, "; ")
			if presp, perr := client.ExecInVM(cleanupCtx, &agentv1.ExecCommandRequest{Command: []string{"/bin/sh", "-c", purgeScript}}); perr != nil {
				log.Printf("create %s: purge guest leftovers failed: %v", req.ID, perr)
			} else if presp.GetExitCode() != 0 {
				log.Printf("create %s: purge guest leftovers exit=%d stdout=%s stderr=%s", req.ID, presp.GetExitCode(),
					strings.TrimSpace(presp.GetStdout()), strings.TrimSpace(presp.GetStderr()))
			} else {
				log.Printf("create %s: purged guest leftovers (container+task+snapshot)", req.ID)
			}
			cancel()
			if _, retryErr := client.CreateContainer(ctx, &agentv1.CreateContainerRequest{Config: cfg}); retryErr != nil {
				initHub.add(vmLabel, "container", "container", "warn", "", fmt.Sprintf("创建容器失败：%v", retryErr))
				return nil, retryErr
			}
		}
	}
	initHub.add(vmLabel, "container", "container", "ok", "", fmt.Sprintf("做题容器已创建：%s（耗时 %.1fs）", req.ID, time.Since(createStart).Seconds()))
	// guest 容器已创建，后续失败需补偿删除，避免 guest 内孤儿容器；脱离请求 ctx 保证补偿能送达
	compensateOrphan := func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = client.DeleteContainer(cleanupCtx, &agentv1.DeleteContainerRequest{ContainerId: req.ID})
	}
	if err := ctx.Err(); err != nil {
		compensateOrphan()
		return nil, fmt.Errorf("container create cancelled: %w", err)
	}
	state := &container.PersistedState{
		ID:              req.ID,
		Name:            req.Name,
		Image:           req.Image,
		Command:         req.Command,
		Status:          "created",
		CreatedAt:       time.Now(),
		VMName:          req.VM,
		AgentPort:       vmState.AgentPort,
		AgentToken:      vmState.AgentToken,
		Network:         req.Network,
		IP:              cfg.GetNetworkIp(),
		NetworkVethHost: cfg.GetNetworkVethHost(),
		RestartPolicy:   req.RestartPolicy,
		PortPublish:     req.Ports,
		Internet:        req.AllowInternet,
	}
	if imgInfo, err := mgr.Get(ctx, req.Image); err == nil {
		state.Arch = imgInfo.Arch
	}

	// RPC 期间端口/网络可能被抢占，落库前回锁内按最新索引复核
	s.mu.Lock()
	owners := make(map[string]string)
	for port, cid := range s.portIndexSnapshot() {
		owners[portUsageKey("tcp", port)] = cid
	}
	saveErr := validatePortPublishesWithUsage(req.ID, req.Network, req.Ports, owners)
	if saveErr == nil {
		if err := ctx.Err(); err != nil {
			saveErr = fmt.Errorf("container create cancelled: %w", err)
		} else {
			saveErr = s.store.SaveContainer(state)
		}
	}
	if saveErr == nil {
		for _, pub := range req.Ports {
			if hp, _, proto, err := portutil.ParsePortPublish(pub); err == nil && (proto == "" || proto == "tcp") && hp > 0 {
				s.portIndexAdd(hp, req.ID)
			}
		}
	}
	s.mu.Unlock()
	if saveErr != nil {
		compensateOrphan()
		return nil, saveErr
	}
	return stateToContainerResponse(state), nil
}

func (s *daemonServer) ensureNetwork(ctx context.Context, name string, vmState *vmlib.VMState) error {
	if !isUserBridgeNetwork(name) {
		return nil
	}
	vmName := ""
	if vmState != nil {
		vmName = vmState.Name
	}
	if state, err := s.store.GetNetwork(name); err == nil {
		if state.VMName != "" && vmName != "" && state.VMName != vmName {
			return fmt.Errorf("network %s belongs to VM %s, cannot use it from VM %s", name, state.VMName, vmName)
		}
		return nil
	}

	// 建网（含子网分配）全局串行：autoAllocSubnet 从磁盘读取已用子网，
	// 不串行则并发建网会选到同一子网。
	unlock := networkIPAMLocks.Lock("")
	defer unlock()
	if state, err := s.store.GetNetwork(name); err == nil {
		if state.VMName != "" && vmName != "" && state.VMName != vmName {
			return fmt.Errorf("network %s belongs to VM %s, cannot use it from VM %s", name, state.VMName, vmName)
		}
		return nil
	}

	subnet, err := autoAllocSubnet(s.store)
	if err != nil {
		return err
	}
	if vmState == nil {
		return fmt.Errorf("no VM state available to create network %s", name)
	}
	client, err := s.agentClient(vmState.AgentPort, vmState.AgentToken)
	if err != nil {
		return err
	}
	netMgr := network.NewManagerWithExecutor(&network.GuestAgentExecutor{Client: client})
	// 并发同名创建：后到者由 guest 侧兜底（报 "already exists" 或 "RTNETLINK answers: File exists"），按已存在恢复内存态
	if err := netMgr.CreateNetwork(ctx, name, subnet); err != nil {
		if !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "File exists") {
			return err
		}
		if err := netMgr.RestoreBridge(name, subnet, nil); err != nil {
			return err
		}
	}
	info, err := netMgr.GetNetwork(ctx, name)
	if err != nil {
		return err
	}
	state := &container.NetworkState{Name: name, Subnet: info.Subnet, Gateway: info.Gateway, Driver: info.Driver, VMName: vmName}
	return s.store.SaveNetwork(state)
}

func (s *daemonServer) startContainer(ctx context.Context, id string) (*containerResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.store.GetContainer(id)
	if err != nil {
		return nil, err
	}
	if err := validatePortPublishes(s.store, state.ID, state.Network, state.PortPublish); err != nil {
		return nil, err
	}
	vmLabel := initVMName(state.VMName)
	client, err := s.agentClientForState(ctx, state)
	if err != nil {
		initHub.add(vmLabel, "container", "container", "warn", "", fmt.Sprintf("连接来宾 Agent 失败：%v", err))
		return nil, err
	}
	initHub.add(vmLabel, "container", "container", "", "", fmt.Sprintf("启动做题容器 %s（准备进程/网络/可写层）", state.ID))
	startBegin := time.Now()
	if _, err := client.StartContainer(ctx, &agentv1.StartContainerRequest{ContainerId: state.ID}); err != nil {
		initHub.add(vmLabel, "container", "container", "warn", "", fmt.Sprintf("启动容器失败：%v", err))
		return nil, err
	}
	initHub.add(vmLabel, "container", "container", "ok", "", fmt.Sprintf("做题容器已启动：%s（耗时 %.2fs）", state.ID, time.Since(startBegin).Seconds()))
	state.Status = "running"
	newProxies, err := proxiesForState(state)
	if err != nil {
		_, _ = client.StopContainer(ctx, &agentv1.StopContainerRequest{ContainerId: state.ID})
		state.Status = "stopped"
		_ = s.store.SaveContainer(state)
		return nil, err
	}
	addedProxyIDs := make([]string, 0, len(newProxies))
	rollbackStart := func() {
		_, _ = client.StopContainer(ctx, &agentv1.StopContainerRequest{ContainerId: state.ID})
		_ = s.store.DeleteProxiesForContainer(state.ID)
		for _, proxyID := range addedProxyIDs {
			s.proxy.RemoveProxy(proxyID)
		}
		s.closePreboundListeners(state.ID)
		state.Status = "stopped"
		_ = s.store.SaveContainer(state)
	}
	for _, p := range newProxies {
		if err := s.store.SaveProxy(p); err != nil {
			rollbackStart()
			return nil, err
		}
		lis := s.takePreboundListener(state.ID, p.HostPort)
		if err := s.proxy.AddProxy(p, lis); err != nil {
			rollbackStart()
			return nil, err
		}
		addedProxyIDs = append(addedProxyIDs, p.ID)
	}
	if err := s.store.SaveContainer(state); err != nil {
		rollbackStart()
		return nil, err
	}
	// 容器已创建并成功启动：标记 VM 磁盘包含完整可复用的工具链镜像。
	if err := getDaemon().MarkDiskReady(initVMName(state.VMName)); err != nil {
		log.Printf("mark VM disk ready (%s): %v", state.VMName, err)
	}
	return stateToContainerResponse(state), nil
}

func (s *daemonServer) stopContainer(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.store.GetContainer(id)
	if err != nil {
		return err
	}
	// 从 VM 状态刷新 agent 地址（VM 换端口重启后持久化的端口/token 已失效）；
	// peek 不触发 VM 冷启动，VM 停止时按 agent 不可达处理。
	if state.VMName != "" {
		if vmState := peekVMState(state.VMName); vmState != nil {
			state.AgentPort = vmState.AgentPort
			state.AgentToken = vmState.AgentToken
		}
	}
	if state.AgentPort == 0 {
		return fmt.Errorf("stop container: container %s has no agent port", shortID(state.ID))
	}
	client, conn, err := connectAgentQuick(state.AgentPort)
	if err == nil {
		_, rpcErr := client.StopContainer(ctx, &agentv1.StopContainerRequest{ContainerId: state.ID})
		_ = conn.Close()
		if rpcErr != nil {
			return fmt.Errorf("stop container: %w", rpcErr)
		}
	}
	// agent 不可达（VM 已停止等）时按已停止处理，照常清理 host 侧状态

	state.Status = "stopped"
	if err := s.removeProxiesForContainer(state.ID); err != nil {
		return err
	}
	return s.store.SaveContainer(state)
}

// removeProxiesForContainer 删除容器的持久化 proxy 映射并关闭对应的 host 监听。
func (s *daemonServer) removeProxiesForContainer(containerID string) error {
	proxies, _ := s.store.ListProxies()
	if err := s.store.DeleteProxiesForContainer(containerID); err != nil {
		return err
	}
	for _, p := range proxies {
		if p.ContainerID == containerID {
			s.proxy.RemoveProxy(p.ID)
		}
	}
	return nil
}

// isAlreadyExistsErr 判断 containerd 是否因同名容器/快照已存在而拒绝创建。
func isAlreadyExistsErr(err error) bool {
	if err == nil {
		return false
	}
	if status.Code(err) == codes.AlreadyExists {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

// sameImageRef 判断两个镜像引用是否指向同一镜像，容忍 docker.io/ 前缀、默认 latest 标签差异。
func sameImageRef(a, b string) bool {
	norm := func(ref string) string {
		ref = strings.TrimSpace(ref)
		for _, p := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
			ref = strings.TrimPrefix(ref, p)
		}
		if i := strings.LastIndex(ref, "/"); i >= 0 {
			if !strings.Contains(ref[i+1:], ":") && !strings.Contains(ref[i+1:], "@") {
				ref += ":latest"
			}
		} else if !strings.Contains(ref, ":") && !strings.Contains(ref, "@") {
			ref += ":latest"
		}
		return ref
	}
	return norm(a) == norm(b)
}

func (s *daemonServer) removeContainer(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.store.GetContainer(id)
	if err != nil {
		return err
	}
	// 同 stopContainer：peek 刷新 agent 地址（VM 换端口重启后持久化值已失效），不触发冷启动。
	if state.VMName != "" {
		if vmState := peekVMState(state.VMName); vmState != nil {
			state.AgentPort = vmState.AgentPort
			state.AgentToken = vmState.AgentToken
		}
	}
	if state.AgentPort == 0 {
		return fmt.Errorf("remove container: container %s has no agent port", shortID(state.ID))
	}
	client, conn, err := connectAgentQuick(state.AgentPort)
	if err == nil {
		if state.Status == "running" {
			_, stopErr := client.StopContainer(ctx, &agentv1.StopContainerRequest{ContainerId: state.ID})
			if stopErr != nil {
				_ = conn.Close()
				return fmt.Errorf("remove container: stop: %w", stopErr)
			}
			state.Status = "stopped"
			_ = s.removeProxiesForContainer(state.ID)
			_ = s.store.SaveContainer(state)
		}
		_, delErr := client.DeleteContainer(ctx, &agentv1.DeleteContainerRequest{ContainerId: state.ID})
		_ = conn.Close()
		// guest 已无此容器（VM 重启后 containerd 任务丢失）时仍然要清掉 host 侧记录，
		// 否则会留下「删不掉、也启不动」的僵尸状态。
		if delErr != nil && status.Code(delErr) != codes.NotFound {
			return fmt.Errorf("remove container: %w", delErr)
		}
	}
	// agent 不可达（VM 已停止等）时跳过 guest 侧清理，照常清理 host 侧状态

	if err := s.removeProxiesForContainer(state.ID); err != nil {
		return err
	}
	s.portIndexRemove(state.ID)
	s.closePreboundListeners(state.ID)
	s.statusRefreshMu.Lock()
	delete(s.statusRefreshCache, state.ID)
	s.statusRefreshMu.Unlock()
	if err := s.store.DeleteContainer(state.ID); err != nil {
		return err
	}
	// 删除容器后镜像可能随后被替换/重建，清除磁盘就绪标记；若新初始化中断，下次会重建磁盘。
	getDaemon().ClearDiskReady(initVMName(state.VMName))
	return nil
}

// reconcileContainersAfterVMStart VM 启动/重启后将 host 容器状态与 guest 真实状态对齐：
// host 中存在但 guest 已消失或非 running 的容器置为 stopped；guest 中存在但 host 无记录的孤儿容器删除；
// 同时用 guest 报告的 IPv4 更新 host 侧持久化容器状态，并刷新 proxy 使其使用新 IP。
// 全程尽力而为，错误只记日志，不阻塞调用方。
func (s *daemonServer) reconcileContainersAfterVMStart(ctx context.Context, vmState *vmlib.VMState) {
	if s == nil || vmState == nil || vmState.AgentPort == 0 {
		return
	}
	client, err := s.agentClient(vmState.AgentPort, vmState.AgentToken)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile after VM %s start: connect agent failed: %v\n", vmState.Name, err)
		return
	}
	resp, err := client.ListContainers(ctx, &agentv1.ListContainersRequest{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile after VM %s start: ListContainers failed: %v\n", vmState.Name, err)
		return
	}
	guestByID := make(map[string]*agentv1.Container, len(resp.GetContainers()))
	for _, c := range resp.GetContainers() {
		if c != nil && c.Id != "" {
			guestByID[c.Id] = c
		}
	}
	hostContainers, err := s.store.ListContainers()
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconcile after VM %s start: list host containers failed: %v\n", vmState.Name, err)
		return
	}
	inGuest := make(map[string]bool)
	for _, host := range hostContainers {
		if host == nil || host.VMName != vmState.Name {
			continue
		}
		guest, ok := guestByID[host.ID]
		if !ok {
			if host.Status == "running" {
				host.Status = "stopped"
				if err := s.store.SaveContainer(host); err != nil {
					fmt.Fprintf(os.Stderr, "reconcile after VM %s start: mark %s stopped failed: %v\n", vmState.Name, shortID(host.ID), err)
				}
			}
			continue
		}
		inGuest[host.ID] = true
		delete(guestByID, host.ID)
		changed := false
		if guest.Ip != "" && guest.Ip != host.IP {
			host.IP = guest.Ip
			changed = true
		}
		if host.Status == "running" && guest.Status != "running" {
			host.Status = "stopped"
			changed = true
		}
		if changed {
			if err := s.store.SaveContainer(host); err != nil {
				fmt.Fprintf(os.Stderr, "reconcile after VM %s start: update %s failed: %v\n", vmState.Name, shortID(host.ID), err)
			}
		}
	}
	for id := range guestByID {
		if _, err := client.DeleteContainer(ctx, &agentv1.DeleteContainerRequest{ContainerId: id}); err != nil {
			fmt.Fprintf(os.Stderr, "reconcile after VM %s start: delete orphan container %s failed: %v\n", vmState.Name, shortID(id), err)
		}
	}
	// VM 重启会清空 guest 内核态网络（bridge/veth/iptables），对仍在 guest 中的容器幂等重建
	if err := repairBridgeNetworksAfterVMStart(ctx, s.store, client, vmState.Name, inGuest); err != nil {
		fmt.Fprintf(os.Stderr, "reconcile after VM %s start: repair bridge networks failed: %v\n", vmState.Name, err)
	}
	// 容器 IP 已持久化，立即刷新 proxy 使 host 监听使用新的 ContainerIP。
	if err := s.proxy.Reconcile(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "reconcile after VM %s start: proxy reconcile failed: %v\n", vmState.Name, err)
	}
}

func stateToContainerResponse(state *container.PersistedState) *containerResponse {
	resp := &containerResponse{
		ID:        state.ID,
		Name:      state.Name,
		Image:     state.Image,
		Status:    state.Status,
		VM:        state.VMName,
		AgentPort: state.AgentPort,
		IP:        state.IP,
		Network:   state.Network,
		State:     state,
	}
	for _, pub := range state.PortPublish {
		hp, cp, proto, err := portutil.ParsePortPublish(pub)
		if err != nil {
			continue
		}
		if proto == "" {
			proto = "tcp"
		}
		resp.PublishedPorts = append(resp.PublishedPorts, publishedPort{
			HostIP:        "127.0.0.1",
			HostPort:      hp,
			ContainerPort: cp,
			Proto:         proto,
			URL:           fmt.Sprintf("127.0.0.1:%d", hp),
		})
	}
	return resp
}

// proxiesForState builds the proxy list for a container state without writing to the store.
func proxiesForState(state *container.PersistedState) ([]*container.ProxyState, error) {
	if state == nil || state.AgentPort == 0 || state.IP == "" || len(state.PortPublish) == 0 {
		return nil, nil
	}
	out := make([]*container.ProxyState, 0, len(state.PortPublish))
	for _, pub := range state.PortPublish {
		hostPort, containerPort, proto, err := portutil.ParsePortPublish(pub)
		if err != nil {
			return nil, err
		}
		if proto != "" && proto != "tcp" {
			return nil, fmt.Errorf("only tcp port publishing is supported")
		}
		p := container.NewProxyState(state.VMName, state.AgentPort, hostPort, state.ID, state.IP, containerPort, "tcp")
		p.AgentToken = state.AgentToken
		out = append(out, p)
	}
	return out, nil
}

// rebuildPortIndex loads all persisted containers/proxies into the in-memory port index.
func (s *daemonServer) rebuildPortIndex() {
	s.portMu.Lock()
	defer s.portMu.Unlock()
	s.usedPorts = make(map[int]string)
	if containers, err := s.store.ListContainers(); err == nil {
		for _, c := range containers {
			if c == nil {
				continue
			}
			for _, pub := range c.PortPublish {
				if hp, _, proto, err := portutil.ParsePortPublish(pub); err == nil && (proto == "" || proto == "tcp") {
					s.usedPorts[hp] = c.ID
				}
			}
		}
	}
	if proxies, err := s.store.ListProxies(); err == nil {
		for _, p := range proxies {
			if p != nil && (p.Proto == "" || p.Proto == "tcp") {
				s.usedPorts[p.HostPort] = p.ContainerID
			}
		}
	}
}

func (s *daemonServer) portIndexAdd(hostPort int, containerID string) {
	s.portMu.Lock()
	s.usedPorts[hostPort] = containerID
	s.portMu.Unlock()
}

func (s *daemonServer) portIndexRemove(containerID string) {
	s.portMu.Lock()
	for port, cid := range s.usedPorts {
		if cid == containerID {
			delete(s.usedPorts, port)
		}
	}
	s.portMu.Unlock()
}

func (s *daemonServer) portIndexSnapshot() map[int]string {
	s.portMu.Lock()
	defer s.portMu.Unlock()
	snap := make(map[int]string, len(s.usedPorts))
	for k, v := range s.usedPorts {
		snap[k] = v
	}
	return snap
}

func preboundKey(containerID string, hostPort int) string {
	return containerID + "/" + strconv.Itoa(hostPort)
}

// storePreboundListeners 将 create 阶段预绑定的监听器按 containerID/hostPort 存入内存，供 start 阶段交给 proxy。
// originalPorts 与 normalizedPorts 一一对应；仅当 original hostPort 为 0（自动分配）时才保留对应 listener。
func (s *daemonServer) storePreboundListeners(containerID string, originalPorts, normalizedPorts []string, listeners []net.Listener) {
	s.preboundMu.Lock()
	defer s.preboundMu.Unlock()
	lisIdx := 0
	for i, raw := range originalPorts {
		if lisIdx >= len(listeners) || i >= len(normalizedPorts) {
			break
		}
		origHostPort, _, _, err := portutil.ParsePortPublishAllowAuto(raw)
		if err != nil || origHostPort != 0 {
			continue
		}
		normHostPort, _, _, err := portutil.ParsePortPublish(normalizedPorts[i])
		if err != nil {
			continue
		}
		s.preboundLis[preboundKey(containerID, normHostPort)] = listeners[lisIdx]
		lisIdx++
	}
	// 未匹配的监听器直接关闭，避免泄漏
	for ; lisIdx < len(listeners); lisIdx++ {
		_ = listeners[lisIdx].Close()
	}
}

func (s *daemonServer) takePreboundListener(containerID string, hostPort int) net.Listener {
	s.preboundMu.Lock()
	defer s.preboundMu.Unlock()
	key := preboundKey(containerID, hostPort)
	lis := s.preboundLis[key]
	delete(s.preboundLis, key)
	return lis
}

func (s *daemonServer) closePreboundListeners(containerID string) {
	s.preboundMu.Lock()
	defer s.preboundMu.Unlock()
	prefix := containerID + "/"
	for key, lis := range s.preboundLis {
		if strings.HasPrefix(key, prefix) {
			if lis != nil {
				_ = lis.Close()
			}
			delete(s.preboundLis, key)
		}
	}
}

func normalizePortPublishes(store *container.StateStore, ports []string) ([]string, error) {
	if len(ports) == 0 {
		return nil, nil
	}
	usage, err := scanTCPPortUsage(store, "")
	if err != nil {
		return nil, err
	}
	out, _, err := normalizePortPublishesWithUsage(ports, usage.used)
	return out, err
}

func normalizePortPublishesWithUsage(ports []string, used map[int]struct{}) ([]string, []net.Listener, error) {
	if len(ports) == 0 {
		return nil, nil, nil
	}
	out := make([]string, 0, len(ports))
	var listeners []net.Listener
	for _, raw := range ports {
		hostPort, containerPort, proto, err := portutil.ParsePortPublishAllowAuto(raw)
		if err != nil {
			return nil, nil, err
		}
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" {
			return nil, nil, fmt.Errorf("only tcp port publishing is supported")
		}
		if hostPort == 0 {
			var lis net.Listener
			lis, hostPort, err = allocateSingleHostPort(used)
			if err != nil {
				return nil, nil, err
			}
			listeners = append(listeners, lis)
		} else {
			used[hostPort] = struct{}{}
		}
		out = append(out, fmt.Sprintf("%d:%d/%s", hostPort, containerPort, proto))
	}
	return out, listeners, nil
}

func injectPublishedPortEnv(req *containerCreateRequest) {
	if req == nil || len(req.Ports) == 0 {
		return
	}
	if req.Env == nil {
		req.Env = make(map[string]string)
	}
	if strings.TrimSpace(req.Env["CONTAINER_PORT"]) != "" {
		return
	}
	hostPorts := make([]string, 0, len(req.Ports))
	for _, pub := range req.Ports {
		hostPort, _, proto, err := portutil.ParsePortPublish(pub)
		if err != nil {
			continue
		}
		if proto == "" || proto == "tcp" {
			hostPorts = append(hostPorts, strconv.Itoa(hostPort))
		}
	}
	if len(hostPorts) > 0 {
		req.Env["CONTAINER_PORT"] = strings.Join(hostPorts, ",")
	}
}

type tcpPortUsage struct {
	used   map[int]struct{}
	owners map[string]string
}

func scanTCPPortUsage(store *container.StateStore, excludeContainerID string) (*tcpPortUsage, error) {
	usage := &tcpPortUsage{
		used:   make(map[int]struct{}),
		owners: make(map[string]string),
	}
	containers, err := store.ListContainers()
	if err != nil {
		return nil, err
	}
	for _, existing := range containers {
		if existing == nil || existing.ID == excludeContainerID {
			continue
		}
		for _, pub := range existing.PortPublish {
			hostPort, _, proto, err := portutil.ParsePortPublish(pub)
			if err != nil {
				continue
			}
			if proto == "" || proto == "tcp" {
				usage.used[hostPort] = struct{}{}
				usage.owners[portUsageKey("tcp", hostPort)] = existing.ID
			}
		}
	}
	proxies, err := store.ListProxies()
	if err != nil {
		return nil, err
	}
	for _, proxy := range proxies {
		if proxy == nil || proxy.ContainerID == excludeContainerID {
			continue
		}
		if proxy.Proto == "" || proxy.Proto == "tcp" {
			usage.used[proxy.HostPort] = struct{}{}
			usage.owners[portUsageKey("tcp", proxy.HostPort)] = proxy.ContainerID
		}
	}
	return usage, nil
}

func allocateSingleHostPort(used map[int]struct{}) (net.Listener, int, error) {
	for attempts := 0; attempts < 64; attempts++ {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, 0, err
		}
		port := lis.Addr().(*net.TCPAddr).Port
		if _, exists := used[port]; exists {
			_ = lis.Close()
			continue
		}
		used[port] = struct{}{}
		return lis, port, nil
	}
	return nil, 0, fmt.Errorf("failed to allocate host port")
}

func validatePortPublishes(store *container.StateStore, containerID, networkName string, ports []string) error {
	if len(ports) == 0 {
		return nil
	}
	usage, err := scanTCPPortUsage(store, containerID)
	if err != nil {
		return err
	}
	return validatePortPublishesWithUsage(containerID, networkName, ports, usage.owners)
}

func validatePortPublishesWithUsage(containerID, networkName string, ports []string, owners map[string]string) error {
	if len(ports) == 0 {
		return nil
	}
	if !isUserBridgeNetwork(networkName) {
		return fmt.Errorf("ports require a user bridge network")
	}
	seen := make(map[string]struct{})
	for _, pub := range ports {
		hostPort, _, proto, err := portutil.ParsePortPublish(pub)
		if err != nil {
			return err
		}
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" {
			return fmt.Errorf("only tcp port publishing is supported")
		}
		key := portUsageKey(proto, hostPort)
		if _, ok := seen[key]; ok {
			return fmt.Errorf("duplicate published host port %d/%s", hostPort, proto)
		}
		if owner := owners[key]; owner != "" && owner != containerID {
			return fmt.Errorf("host port %d/%s already allocated by container %s", hostPort, proto, shortID(owner))
		}
		seen[key] = struct{}{}
	}
	return nil
}

func portUsageKey(proto string, hostPort int) string {
	if proto == "" {
		proto = "tcp"
	}
	return fmt.Sprintf("%s/%d", proto, hostPort)
}

func (s *daemonServer) handleNetworks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	nets, err := s.store.ListNetworks()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, nets)
}

func (s *daemonServer) handleNetworkCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	var req networkCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("name required"))
		return
	}
	if err := network.ValidateName(req.Name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	// 建网（含子网分配）全局串行，与 ensureNetwork 共用同一把锁，防止并发建网选到同一子网
	unlock := networkIPAMLocks.Lock("")
	defer unlock()
	if _, err := s.store.GetNetwork(req.Name); err == nil {
		writeError(w, http.StatusConflict, fmt.Errorf("network %s already exists", req.Name))
		return
	}
	if req.Subnet == "" {
		var err error
		req.Subnet, err = autoAllocSubnet(s.store)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	}
	if req.VM == "" {
		req.VM = defaultVMName()
	}
	vmState, err := resolveVMState(r.Context(), req.VM)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	client, err := s.agentClient(vmState.AgentPort, vmState.AgentToken)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	netMgr := network.NewManagerWithExecutor(&network.GuestAgentExecutor{Client: client})
	if err := netMgr.CreateNetwork(r.Context(), req.Name, req.Subnet); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	info, _ := netMgr.GetNetwork(r.Context(), req.Name)
	state := &container.NetworkState{Name: req.Name, Subnet: info.Subnet, Gateway: info.Gateway, Driver: info.Driver, VMName: req.VM}
	if err := s.store.SaveNetwork(state); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, state)
}

func (s *daemonServer) handleNetworkByName(w http.ResponseWriter, r *http.Request) {
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/networks/"), "/")
	if name == "" {
		writeError(w, http.StatusBadRequest, fmt.Errorf("network name required"))
		return
	}
	if r.Method != http.MethodDelete {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	ns, err := s.store.GetNetwork(name)
	if err != nil {
		writeError(w, http.StatusNotFound, err)
		return
	}
	conts, _ := s.store.ListContainers()
	for _, c := range conts {
		if c.Network == name {
			writeError(w, http.StatusConflict, fmt.Errorf("network %s is in use by container %s", name, shortID(c.ID)))
			return
		}
	}
	vmName := ns.VMName
	if vmName == "" {
		vmName = defaultVMName()
	}
	vmState, err := resolveVMState(r.Context(), vmName)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	client, err := s.agentClient(vmState.AgentPort, vmState.AgentToken)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	netMgr := network.NewManagerWithExecutor(&network.GuestAgentExecutor{Client: client})
	if err := netMgr.RestoreBridge(name, ns.Subnet, nil); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := netMgr.DeleteNetwork(r.Context(), name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.store.DeleteNetwork(name); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"removed": true})
}

func (s *daemonServer) handleProxies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	proxies, err := s.store.ListProxies()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, proxies)
}

func daemonContainerCreate(ctx context.Context, req containerCreateRequest) (*containerResponse, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodPost, "/v1/containers/create", req)
	if err != nil {
		return nil, err
	}
	var resp containerResponse
	return &resp, decodeDaemonResponse(data, &resp)
}

func daemonContainerStart(ctx context.Context, id string) (*containerResponse, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodPost, "/v1/containers/"+url.PathEscape(id)+"/start", nil)
	if err != nil {
		return nil, err
	}
	var resp containerResponse
	return &resp, decodeDaemonResponse(data, &resp)
}

func daemonContainerStop(ctx context.Context, id string) error {
	if err := ensureGameboxDaemon(); err != nil {
		return err
	}
	_, err := daemonRequest(ctx, http.MethodPost, "/v1/containers/"+url.PathEscape(id)+"/stop", nil)
	return err
}

func daemonContainerRemove(ctx context.Context, id string) error {
	if err := ensureGameboxDaemon(); err != nil {
		return err
	}
	_, err := daemonRequest(ctx, http.MethodDelete, "/v1/containers/"+url.PathEscape(id), nil)
	return err
}

func daemonListContainers(ctx context.Context) ([]*container.PersistedState, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodGet, "/v1/containers", nil)
	if err != nil {
		return nil, err
	}
	var out []*container.PersistedState
	return out, decodeDaemonResponse(data, &out)
}

func daemonImageLoad(ctx context.Context, r io.Reader, opts image.LoadOptions) (*imageLoadResponse, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	values := url.Values{}
	if strings.TrimSpace(opts.Tag) != "" {
		values.Set("tag", strings.TrimSpace(opts.Tag))
	}
	if strings.TrimSpace(opts.Platform) != "" {
		values.Set("platform", strings.TrimSpace(opts.Platform))
	}
	path := "/v1/images/load"
	if encoded := values.Encode(); encoded != "" {
		path += "?" + encoded
	}
	data, err := daemonRawRequest(ctx, http.MethodPost, path, r, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	var out imageLoadResponse
	return &out, decodeDaemonResponse(data, &out)
}

func daemonGetContainer(ctx context.Context, id string) (*containerResponse, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodGet, "/v1/containers/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	var out containerResponse
	return &out, decodeDaemonResponse(data, &out)
}

func daemonListNetworks(ctx context.Context) ([]*container.NetworkState, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodGet, "/v1/networks", nil)
	if err != nil {
		return nil, err
	}
	var out []*container.NetworkState
	return out, decodeDaemonResponse(data, &out)
}

func daemonCreateNetwork(ctx context.Context, req networkCreateRequest) (*container.NetworkState, error) {
	if err := ensureGameboxDaemon(); err != nil {
		return nil, err
	}
	data, err := daemonRequest(ctx, http.MethodPost, "/v1/networks/create", req)
	if err != nil {
		return nil, err
	}
	var out container.NetworkState
	return &out, decodeDaemonResponse(data, &out)
}

func daemonRemoveNetwork(ctx context.Context, name string) error {
	if err := ensureGameboxDaemon(); err != nil {
		return err
	}
	_, err := daemonRequest(ctx, http.MethodDelete, "/v1/networks/"+url.PathEscape(name), nil)
	return err
}

func createRequestFromRunOpts(opts runCreateOpts, args []string) (containerCreateRequest, error) {
	if len(args) == 0 {
		return containerCreateRequest{}, fmt.Errorf("image name required")
	}
	env := make(map[string]string)
	for _, item := range opts.EnvVars {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			return containerCreateRequest{}, fmt.Errorf("invalid env %q", item)
		}
		env[k] = v
	}
	req := containerCreateRequest{
		Image:         args[0],
		Command:       args[1:],
		Env:           env,
		Network:       opts.NetworkName,
		Ports:         opts.PortPublish,
		Privileged:    opts.Privileged,
		RestartPolicy: opts.RestartPolicy,
		AllowInternet: opts.Internet,
		VM:            opts.VMName,
	}
	auth, err := registryAuthFromFlags(args[0], opts.RegistryUser, opts.RegistryPass, opts.RegistryStdin)
	if err != nil {
		return containerCreateRequest{}, err
	}
	req.RegistryAuth = auth
	if opts.CPULimit != "" || opts.MemLimit != "" {
		req.Resources = &resourceRequest{}
		if opts.CPULimit != "" {
			v, err := parseFloat(opts.CPULimit)
			if err != nil {
				return containerCreateRequest{}, err
			}
			req.Resources.CPUs = v
		}
		if opts.MemLimit != "" {
			v, err := parseMemory(opts.MemLimit)
			if err != nil {
				return containerCreateRequest{}, err
			}
			req.Resources.Memory = v
		}
	}
	return req, nil
}

// handleVMEnsure 幂等确保 VM 运行：已在运行则直接返回；否则复用 autoStartVM
// （含 30min idle timeout 与 QEMU 收割 goroutine，随 daemon 进程存活）。
// 启动可能耗时数分钟，走 per-VM keyed lock（与容器创建路径共用），不持有 s.mu，避免阻塞容器接口。
func (s *daemonServer) handleVMEnsure(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	var req vmEnsureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	arch, err := validateRuntimeArch(req.Arch)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || isDefaultVMName(name) {
		name = defaultVMNameForArch(arch)
	}

	// 初始化使用独立 job ctx（不随客户端断开取消），软超时提醒由 /v1/init/status 暴露。
	initHub.begin(name)
	initHub.add(name, "vm", "host", "", "", fmt.Sprintf("确保沙箱：开始准备虚拟机 %s（架构 %s）", name, arch))
	if err := ensureVMRunning(s.initJobContext(name), name, arch); err != nil {
		initHub.finish(name, err.Error())
		writeError(w, http.StatusBadRequest, err)
		return
	}

	resp := vmEnsureResponse{Name: name, Arch: arch, Running: true}
	if state, err := getDaemon().GetState(name); err == nil {
		stateArch, archErr := validateRuntimeArch(state.Arch)
		if archErr != nil {
			writeError(w, http.StatusInternalServerError, fmt.Errorf("VM %s: %w", name, archErr))
			return
		}
		if stateArch != "" {
			resp.Arch = stateArch
		}
	}
	if resp.Arch == "" {
		resp.Arch = guestRuntimeArch()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *daemonServer) handleVMSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = defaultVMName()
	}
	if err := getDaemon().Snapshot(name); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *daemonServer) handleVMConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg, err := gbconfig.Load()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		hostCPUs, hostMem := gbconfig.HostResources()
		maxCPUs, maxMem := gbconfig.MaxVMResources()
		autoPreset := gbconfig.AutoPreset()
		resp := map[string]any{
			"default_memory":   cfg.DefaultMemory,
			"default_cpus":     cfg.DefaultCPUs,
			"host_cpus":        hostCPUs,
			"host_memory_mb":   hostMem,
			"max_vm_cpus":      maxCPUs,
			"max_vm_memory_mb": maxMem,
			"auto_preset":      autoPreset.Name,
			"presets":          gbconfig.ApplicablePresets(),
			"vms":              cfg.VMs,
		}
		writeJSON(w, http.StatusOK, resp)

	case http.MethodPost:
		var req struct {
			Preset string `json:"preset"`
			CPUs   int    `json:"cpus"`
			Memory int64  `json:"memory"`
			VM     string `json:"vm"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		cfg, err := gbconfig.Load()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		maxCPUs, maxMem := gbconfig.MaxVMResources()

		cpus := req.CPUs
		memory := req.Memory
		if req.Preset != "" {
			for _, p := range gbconfig.VMPresets() {
				if p.Name == req.Preset {
					cpus = p.CPUs
					memory = p.Memory
					break
				}
			}
		}
		if cpus <= 0 {
			cpus = cfg.DefaultCPUs
		}
		if memory <= 0 {
			memory = cfg.DefaultMemory
		}
		if cpus > maxCPUs {
			cpus = maxCPUs
		}
		if memory > maxMem {
			memory = maxMem
		}

		cfg.DefaultCPUs = cpus
		cfg.DefaultMemory = memory

		vmName := req.VM
		if vmName == "" {
			vmName = "default"
		}
		if vm, ok := cfg.VMs[vmName]; ok {
			vm.CPUs = cpus
			vm.Memory = memory
		}

		if err := gbconfig.Save(cfg); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"cpus":   cpus,
			"memory": memory,
			"note":   "新的资源配置将在 VM 重启后生效",
		})

	default:
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
	}
}

const (
	imageGCInterval = 24 * time.Hour
	imageGCMinAge   = time.Hour // 只删 mtime 超过 1h 的镜像/blob，避免误删正在写入的数据
)

func (s *daemonServer) addImageInflight(ref string) {
	s.imageInflightMu.Lock()
	defer s.imageInflightMu.Unlock()
	s.imageInflight[ref] = true
}

func (s *daemonServer) removeImageInflight(ref string) {
	s.imageInflightMu.Lock()
	defer s.imageInflightMu.Unlock()
	delete(s.imageInflight, ref)
}

func (s *daemonServer) imageInflightSnapshot() map[string]bool {
	s.imageInflightMu.Lock()
	defer s.imageInflightMu.Unlock()
	snap := make(map[string]bool, len(s.imageInflight))
	for k, v := range s.imageInflight {
		snap[k] = v
	}
	return snap
}

// imageKeepRefs 从已保存容器状态收集引用的镜像（StoreName:Tag），并并入额外保护集合。
func imageKeepRefs(store *container.StateStore, extra map[string]bool) (map[string]bool, error) {
	containers, err := store.ListContainers()
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(containers)+len(extra))
	for k := range extra {
		keep[k] = true
	}
	for _, c := range containers {
		if c == nil || strings.TrimSpace(c.Image) == "" {
			continue
		}
		ref, err := image.ParseImageReference(c.Image)
		if err != nil {
			continue
		}
		keep[ref.StoreName+":"+ref.Tag] = true
	}
	return keep, nil
}

// runImageGC 清理未被任何容器引用的镜像和未被任何镜像引用的 blob；错误只记日志。
func (s *daemonServer) runImageGC() {
	keep, err := imageKeepRefs(s.store, s.imageInflightSnapshot())
	if err != nil {
		fmt.Fprintf(os.Stderr, "image GC: list containers failed: %v\n", err)
		return
	}
	mgr, err := getImageManager()
	if err != nil {
		fmt.Fprintf(os.Stderr, "image GC: %v\n", err)
		return
	}
	removedImages, removedBlobs, err := mgr.CollectGarbage(context.Background(), keep, imageGCMinAge)
	if err != nil {
		fmt.Fprintf(os.Stderr, "image GC: %v\n", err)
		return
	}
	if removedImages > 0 || removedBlobs > 0 {
		fmt.Fprintf(os.Stderr, "image GC: removed %d images, %d blobs\n", removedImages, removedBlobs)
	}
}

func (s *daemonServer) imageGCLoop(ctx context.Context) {
	s.runImageGC()
	ticker := time.NewTicker(imageGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runImageGC()
		}
	}
}

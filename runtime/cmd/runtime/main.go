package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	agentv1 "pwnbox/runtime/api/agent/v1"
	"pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/container"
	"pwnbox/runtime/pkg/image"
	"pwnbox/runtime/pkg/keyedmutex"
	"pwnbox/runtime/pkg/registry"
	vmlib "pwnbox/runtime/pkg/vm"
)

var (
	version       = "0.1.0"
	stateRoot     string
	registryMu    sync.Mutex
	registries    map[int]*registry.Server
	registryPort  int
	passwordInput io.Reader = os.Stdin
)

const agentFileRoot = "/tmp/gamebox-agent-files"

// ensureRegistry 确保宿主机只读 OCI registry 已监听（guest 在无 9p 时经 slirp 回退访问）。
func ensureRegistry() {
	if err := ensureRegistryOnPort(0); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: host registry unavailable: %v\n", err)
	}
}

func currentRegistryPort() int {
	if err := ensureRegistryOnPort(0); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: host registry unavailable: %v\n", err)
	}
	return registryPort
}

func agentPortAvailable(port int) bool {
	if port <= 0 {
		return false
	}
	lis, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = lis.Close()
	return true
}

func nextAvailableAgentPort(cfg *config.Config) int {
	port := cfg.NextPort()
	for i := 0; i < 1000; i++ {
		if agentPortAvailable(port) {
			return port
		}
		port++
	}
	return cfg.NextPort()
}

func ensureRegistryForVM(state *vmlib.VMState) error {
	return ensureRegistryOnPort(registryPortForVM(state))
}

func registryPortForVM(state *vmlib.VMState) int {
	if state != nil {
		return state.HostRegistryPort
	}
	return 0
}

func ensureRegistryOnPort(port int) error {
	registryMu.Lock()
	defer registryMu.Unlock()

	if registries == nil {
		registries = make(map[int]*registry.Server)
	}
	if port == 0 && registryPort > 0 {
		if _, ok := registries[registryPort]; ok {
			return nil
		}
	}
	if port > 0 {
		if _, ok := registries[port]; ok {
			return nil
		}
	}

	imageRoot := filepath.Join(config.BaseDir(), "images")
	addr := "127.0.0.1:0"
	if port > 0 {
		addr = fmt.Sprintf("127.0.0.1:%d", port)
	}
	srv := registry.NewServer(imageRoot, addr)
	if err := srv.Start(); err != nil {
		if port > 0 && registryPortServing(port) {
			return nil
		}
		return err
	}
	actualPort := srv.Port()
	if actualPort == 0 {
		srv.Stop()
		return fmt.Errorf("host registry started without a usable TCP port")
	}
	registries[actualPort] = srv
	if port == 0 {
		registryPort = actualPort
	}
	return nil
}

func registryPortServing(port int) bool {
	client := http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func getStateStore() (*container.StateStore, error) {
	if stateRoot == "" {
		stateRoot = filepath.Join(config.BaseDir(), "state")
	}
	return container.NewStateStore(stateRoot)
}

func getImageManager() (*image.Manager, error) {
	return getImageManagerWithAuth(nil)
}

func getImageManagerWithAuth(auth *image.RegistryAuth) (*image.Manager, error) {
	return getImageManagerWithAuthAndPlatform(auth, "")
}

func getImageManagerWithAuthAndPlatform(auth *image.RegistryAuth, platform string) (*image.Manager, error) {
	opts := []image.RegistryOption{}
	if strings.TrimSpace(platform) != "" {
		opts = append(opts, image.WithPlatform(platform))
	}
	if cfg, err := config.Load(); err == nil && len(cfg.RegistryMirrors) > 0 {
		var mirrors []image.RegistryMirror
		for _, m := range cfg.RegistryMirrors {
			mirrors = append(mirrors, image.RegistryMirror{
				Name: m.Name, Host: m.Host, AuthURL: m.AuthURL, NeedUA: m.NeedUA,
			})
		}
		// 追加硬编码默认值作为 fallback
		for _, d := range image.DefaultRegistryMirrors {
			dup := false
			for _, m := range mirrors {
				if m.Host == d.Host {
					dup = true
					break
				}
			}
			if !dup {
				mirrors = append(mirrors, d)
			}
		}
		opts = append(opts, image.WithMirrors(mirrors))
	}
	mgr, err := image.NewManager(filepath.Join(config.BaseDir(), "images"), opts...)
	if err != nil {
		return nil, err
	}
	return mgr.WithTransientAuth(auth), nil
}

func registryAuthFromFlags(imageRef, username, password string, passwordStdin bool) (*image.RegistryAuth, error) {
	username = strings.TrimSpace(username)
	if password != "" && passwordStdin {
		return nil, fmt.Errorf("--registry-password and --registry-password-stdin cannot be used together")
	}
	if username == "" && password == "" && !passwordStdin {
		return nil, nil
	}
	if username == "" {
		return nil, fmt.Errorf("--registry-username is required when registry password is provided")
	}
	if passwordStdin {
		data, err := io.ReadAll(passwordInput)
		if err != nil {
			return nil, fmt.Errorf("read registry password from stdin: %w", err)
		}
		password = strings.TrimRight(string(data), "\r\n")
	}
	ref, err := image.ParseImageReference(imageRef)
	if err != nil {
		return nil, err
	}
	return &image.RegistryAuth{
		Registry: ref.RegistryHost,
		Username: username,
		Password: password,
	}, nil
}

// ensureImage 确保 Host 端有该镜像，没有则自动 pull。
// progress 可选：把“本地命中 / 开始拉取 / 拉取完成”同步到初始化日志中心。
func ensureImage(ctx context.Context, imageName string, auth *image.RegistryAuth, platform string, progress ...func(level, text string)) error {
	notify := func(level, text string) {
		if len(progress) > 0 && progress[0] != nil {
			progress[0](level, text)
		}
	}
	describe := func(info *image.ImageInfo) string {
		size := formatSize(info.Size)
		if arch := strings.TrimSpace(info.Arch); arch != "" {
			return fmt.Sprintf("linux/%s，%s", arch, size)
		}
		return size
	}
	platform = effectiveImagePlatform(platform)
	imgMgr, err := getImageManagerWithAuthAndPlatform(auth, platform)
	if err != nil {
		return err
	}

	info, getErr := imgMgr.Get(ctx, imageName)
	if getErr == nil {
		if wantArch, ok := platformArch(platform); ok && strings.TrimSpace(info.Arch) != "" {
			actualArch, archErr := validateRuntimeArch(info.Arch)
			if archErr != nil || actualArch != wantArch {
				return fmt.Errorf("image %s exists for linux/%s, want %s", imageName, info.Arch, platform)
			}
		}
		notify("ok", fmt.Sprintf("宿主镜像已缓存：%s（%s，无需联网）", imageName, describe(info)))
		return nil
	}
	if config.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): image %s is not available locally: %w", imageName, getErr)
	}

	notify("", fmt.Sprintf("宿主机未找到镜像 %s，开始从镜像仓库拉取（需联网，可能需要一些时间）…", imageName))
	pullStart := time.Now()
	fmt.Fprintf(os.Stderr, "Image %s not found locally, pulling...\n", imageName)
	pullDone := make(chan struct{})
	pullExited := make(chan struct{})
	go func() {
		defer close(pullExited)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pullDone:
				return
			case <-ticker.C:
				notify("", fmt.Sprintf("仍在拉取宿主镜像 %s… 已耗时 %.1fs", imageName, time.Since(pullStart).Seconds()))
			}
		}
	}()
	pullErr := imgMgr.Pull(ctx, imageName)
	close(pullDone)
	<-pullExited
	if pullErr != nil {
		// 并发 create 不再持 s.mu，另一个 pull 可能已抢先完成
		if pulled, getErr := imgMgr.Get(ctx, imageName); getErr == nil {
			notify("ok", fmt.Sprintf("宿主镜像已由并发任务拉取完成：%s（%s）", imageName, describe(pulled)))
			return nil
		}
		return fmt.Errorf("pull %s failed: %w", imageName, pullErr)
	}
	if pulled, getErr := imgMgr.Get(ctx, imageName); getErr == nil {
		notify("ok", fmt.Sprintf("宿主镜像拉取完成：%s（%s，耗时 %.1fs）", imageName, describe(pulled), time.Since(pullStart).Seconds()))
	} else {
		notify("ok", fmt.Sprintf("宿主镜像拉取完成：%s（耗时 %.1fs）", imageName, time.Since(pullStart).Seconds()))
	}
	fmt.Fprintf(os.Stderr, "Successfully pulled %s\n", imageName)
	return nil
}

func main() {
	rootCmd := &cobra.Command{
		Use:   "runtime",
		Short: "A cross-platform container runtime",
		Long: `A cross-platform container runtime built with Go and QEMU.
Supports Linux, macOS, and Windows with unified kernel management.`,
		Version: version,
	}

	rootCmd.AddCommand(newRunCommand())
	rootCmd.AddCommand(newCreateCommand())
	rootCmd.AddCommand(newStartCommand())
	rootCmd.AddCommand(newPsCommand())
	rootCmd.AddCommand(newStopCommand())
	rootCmd.AddCommand(newRmCommand())
	rootCmd.AddCommand(newExecCommand())
	rootCmd.AddCommand(newCpCommand())
	rootCmd.AddCommand(newLogsCommand())
	rootCmd.AddCommand(newImagesCommand())
	rootCmd.AddCommand(newPullCommand())
	rootCmd.AddCommand(newLoadCommand())
	rootCmd.AddCommand(newRmiCommand())
	rootCmd.AddCommand(newLoginCommand())
	rootCmd.AddCommand(newLogoutCommand())
	rootCmd.AddCommand(newVMCommand())
	rootCmd.AddCommand(newSnapshotPipeOutCommand())
	rootCmd.AddCommand(newSnapshotPipeInCommand())
	rootCmd.AddCommand(newNetworkCommand())
	rootCmd.AddCommand(newDoctorCommand())
	rootCmd.AddCommand(newConfigCommand())
	rootCmd.AddCommand(newDaemonCommand())

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func genID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("generate random ID: %v", err))
	}
	return fmt.Sprintf("%x", b)
}

// connectAgent 连接 Guest Agent，返回 gRPC 客户端。
// 使用 NewClient（惰性连接）+ Ping RPC 验证连通性，替代已废弃的 DialContext+WithBlock。
func connectAgent(agentPort int) (agentv1.AgentServiceClient, *grpc.ClientConn, error) {
	return connectAgentWithExited(context.Background(), agentPort, nil)
}

func connectAgentWithExited(ctx context.Context, agentPort int, exited <-chan struct{}) (agentv1.AgentServiceClient, *grpc.ClientConn, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	agentTraceTCPProbe(addr)
	agentTracef("host → agent: dialing gRPC %s ...", addr)

	conn, err := vmlib.DialGuestAgentWithToken(addr, agentTokenForPort(agentPort))
	if err != nil {
		agentTracef("host → agent: gRPC dial failed: %v", err)
		return nil, nil, fmt.Errorf("connect agent: %w", err)
	}

	client := agentv1.NewAgentServiceClient(conn)

	// 通过 Ping RPC 等待连接真正就绪（触发惰性 TCP+HTTP/2 握手）
	if err := waitForAgentPing(ctx, client, 90*time.Second, "host → agent", exited); err != nil {
		conn.Close()
		return nil, nil, err
	}
	agentTracef("host → agent: gRPC connected (Ping OK)")
	return client, conn, nil
}

// connectAgentQuick 短超时连接 agent（用于 ps 状态同步、stop/rm 等对「VM 可能未启动」的场景，避免 connectAgent 的 90s Ping 重试）。
func connectAgentQuick(agentPort int) (agentv1.AgentServiceClient, *grpc.ClientConn, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	agentTraceTCPProbe(addr)
	agentTracef("host → agent: dialing gRPC %s (quick) ...", addr)

	conn, err := vmlib.DialGuestAgentWithToken(addr, agentTokenForPort(agentPort))
	if err != nil {
		agentTracef("host → agent: gRPC dial failed: %v", err)
		return nil, nil, fmt.Errorf("connect agent: %w", err)
	}

	client := agentv1.NewAgentServiceClient(conn)
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer pingCancel()
	_, pingErr := client.Ping(pingCtx, &agentv1.PingRequest{})
	if pingErr != nil {
		conn.Close()
		agentTracef("host → agent: quick Ping failed: %v", pingErr)
		return nil, nil, fmt.Errorf("connect agent: %w", pingErr)
	}
	agentTracef("host → agent: gRPC connected (Ping OK, quick)")
	return client, conn, nil
}

func waitForAgentPing(ctx context.Context, client agentv1.AgentServiceClient, timeout time.Duration, tracePrefix string, exited <-chan struct{}) error {
	return waitForAgentPingWithCallback(ctx, client, timeout, tracePrefix, exited, nil)
}

// waitForAgentPingWithCallback 等待来宾 Agent 响应首次 Ping。
// timeout > 0：到点返回 timeout 错误（CLI / 连接池等非交互路径保持原行为）；
// timeout <= 0：不设硬截止，只由 ctx 取消或 VM 退出结束（交互式启动用软阈值提醒，不终止 VM）。
func waitForAgentPingWithCallback(ctx context.Context, client agentv1.AgentServiceClient, timeout time.Duration, tracePrefix string, exited <-chan struct{}, onRetry func(attempt int, elapsed time.Duration, pingErr error)) error {
	start := time.Now()
	var deadline time.Time
	if timeout > 0 {
		deadline = start.Add(timeout)
	}
	backoff := time.Second
	attempt := 0
	for {
		select {
		case <-ctx.Done():
			agentTracef("%s: gRPC connect aborted: %v", tracePrefix, ctx.Err())
			return fmt.Errorf("connect agent: %w", ctx.Err())
		case <-exited:
			agentTracef("%s: gRPC connect aborted: VM exited", tracePrefix)
			return fmt.Errorf("connect agent: VM exited while waiting for agent Ping")
		default:
		}
		pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, pingErr := client.Ping(pingCtx, &agentv1.PingRequest{})
		pingCancel()
		if pingErr == nil {
			return nil
		}
		attempt++
		if onRetry != nil {
			onRetry(attempt, time.Since(start), pingErr)
		}
		if !deadline.IsZero() && time.Now().After(deadline) {
			agentTracef("%s: gRPC connect timeout (last Ping: %v)", tracePrefix, pingErr)
			return fmt.Errorf("connect agent: timeout waiting for gRPC Ping: %w", pingErr)
		}
		agentTracef("%s: Ping failed: %v, retrying...", tracePrefix, pingErr)
		select {
		case <-ctx.Done():
			agentTracef("%s: gRPC connect aborted: %v", tracePrefix, ctx.Err())
			return fmt.Errorf("connect agent: %w", ctx.Err())
		case <-exited:
			agentTracef("%s: gRPC connect aborted: VM exited", tracePrefix)
			return fmt.Errorf("connect agent: VM exited while waiting for agent Ping")
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff = backoff * 3 / 2
		}
	}
}

// connectAgentInteractive 启动路径的来宾 Agent 等待：无 90s 硬超时，重试进度按 key
// 写入初始化日志中心（前端合并为一条原地更新的实时行）；仅 ctx 取消或 VM 退出才失败。
func connectAgentInteractive(ctx context.Context, agentPort int, exited <-chan struct{}, vm string) (agentv1.AgentServiceClient, *grpc.ClientConn, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	agentTraceTCPProbe(addr)
	agentTracef("host → agent: dialing gRPC %s ...", addr)

	initHub.add(vm, "", "vm", "", "", fmt.Sprintf("开始等待来宾 Agent 响应（127.0.0.1:%d → guest:9090）…", agentPort))
	conn, err := vmlib.DialGuestAgentWithToken(addr, agentTokenForPort(agentPort))
	if err != nil {
		initHub.add(vm, "", "vm", "warn", "", fmt.Sprintf("连接来宾 Agent 失败：%v", err))
		return nil, nil, fmt.Errorf("connect agent: %w", err)
	}
	client := agentv1.NewAgentServiceClient(conn)
	start := time.Now()
	if err := waitForAgentPingWithCallback(ctx, client, 0, "host → agent", exited, func(attempt int, elapsed time.Duration, _ error) {
		initHub.add(vm, "", "vm", "", "ping-wait",
			fmt.Sprintf("等待来宾 Agent 响应（%s → guest:9090）… 第 %d 次 Ping 失败，重试中（已等待 %.1fs）", addr, attempt, elapsed.Seconds()))
	}); err != nil {
		conn.Close()
		return nil, nil, err
	}
	initHub.add(vm, "", "vm", "ok", "",
		fmt.Sprintf("来宾 Agent Ping 成功（%s → guest:9090，累计等待 %.1fs）", addr, time.Since(start).Seconds()))
	agentTracef("host → agent: gRPC connected (Ping OK)")
	return client, conn, nil
}

type pooledAgentConn struct {
	conn   *grpc.ClientConn
	client agentv1.AgentServiceClient
}

type agentConnPool struct {
	mu    sync.Mutex
	conns map[string]*pooledAgentConn
}

func newAgentConnPool() *agentConnPool {
	return &agentConnPool{conns: make(map[string]*pooledAgentConn)}
}

func (p *agentConnPool) client(agentPort int, token string) (agentv1.AgentServiceClient, error) {
	if token == "" {
		token = agentTokenForPort(agentPort)
	}
	key := fmt.Sprintf("%d:%s", agentPort, token)

	p.mu.Lock()
	if entry := p.conns[key]; entry != nil && entry.conn != nil {
		state := entry.conn.GetState()
		if state == connectivity.Shutdown || state == connectivity.TransientFailure {
			_ = entry.conn.Close()
			delete(p.conns, key)
		} else {
			p.mu.Unlock()
			return entry.client, nil
		}
	}
	p.mu.Unlock()

	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	agentTraceTCPProbe(addr)
	agentTracef("host → agent: dialing pooled gRPC %s ...", addr)
	conn, err := vmlib.DialGuestAgentWithToken(addr, token)
	if err != nil {
		agentTracef("host → agent: pooled gRPC dial failed: %v", err)
		return nil, fmt.Errorf("connect agent: %w", err)
	}
	client := agentv1.NewAgentServiceClient(conn)

	if err := waitForAgentPing(context.Background(), client, 90*time.Second, "host → agent: pooled", nil); err != nil {
		_ = conn.Close()
		return nil, err
	}

	p.mu.Lock()
	if existing := p.conns[key]; existing != nil {
		p.mu.Unlock()
		_ = conn.Close()
		return existing.client, nil
	}
	p.conns[key] = &pooledAgentConn{conn: conn, client: client}
	p.mu.Unlock()
	agentTracef("host → agent: pooled gRPC connected (Ping OK)")
	return client, nil
}

func (p *agentConnPool) close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for key, entry := range p.conns {
		if entry != nil && entry.conn != nil {
			if err := entry.conn.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(p.conns, key)
	}
	return firstErr
}

// closePort 关闭并移除某个 VM agent 端口的所有缓存连接（VM 停止/重启后旧 token 的连接不再可用）。
func (p *agentConnPool) closePort(agentPort int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	prefix := strconv.Itoa(agentPort) + ":"
	for key, entry := range p.conns {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if entry != nil && entry.conn != nil {
			_ = entry.conn.Close()
		}
		delete(p.conns, key)
	}
}

func agentTokenForPort(agentPort int) string {
	return vmlib.AgentTokenForPort(config.VMDir(), agentPort)
}

// defaultVMName 返回 guest 架构对应的默认 VM 名称（default-arm64 或 default-amd64）。
func defaultVMName() string {
	return defaultVMNameForArch(guestRuntimeArch())
}

// resolveVM 解析 VM 名称，确保 VM 在线，返回 agent 端口
func resolveVM(vmName string) (int, error) {
	state, err := resolveVMState(context.Background(), vmName)
	if err != nil {
		return 0, err
	}
	return state.AgentPort, nil
}

var vmEnsureLocks keyedmutex.Mutex[string]

// networkIPAMLocks 按网络名串行化 IPAM 分配段（hydrate 从磁盘重建 IPAM，
// 不串行则并发 create 读到相同已用集合会分配重复 IP）；空 key 用于网络创建时子网分配。
var networkIPAMLocks keyedmutex.Mutex[string]

// ensureVMRunning 确保 VM 运行；同一 VM 的并发 ensure 只启动一次（per-VM 锁 + 双重检查）。
// 调用方不得持有 daemonServer.mu（autoStartVM 跨架构可达数分钟）。
func ensureVMRunning(ctx context.Context, name, arch string) error {
	daemon := getDaemon()
	if daemon.IsRunning(name) {
		return nil
	}
	unlock := vmEnsureLocks.Lock(vmlib.VMStateKey(name))
	defer unlock()
	if daemon.IsRunning(name) {
		return nil
	}
	if err := autoStartVM(ctx, name, arch); err != nil && !daemon.IsRunning(name) {
		return fmt.Errorf("auto-start VM failed: %w", err)
	}
	return nil
}

func resolveVMState(ctx context.Context, vmName string) (*vmlib.VMState, error) {
	if vmName == "" {
		vmName = defaultVMName()
	}
	daemon := getDaemon()

	if !daemon.IsRunning(vmName) {
		fmt.Fprintf(os.Stderr, "VM %s not running, starting...\n", vmName)
		if err := ensureVMRunning(ctx, vmName, ""); err != nil {
			return nil, err
		}
	}

	port, err := daemon.GetAgentPort(vmName)
	if err != nil {
		return nil, fmt.Errorf("VM %s not available: %w", vmName, err)
	}
	state, err := daemon.GetState(vmName)
	if err != nil {
		return nil, fmt.Errorf("VM %s state unavailable: %w", vmName, err)
	}
	state.AgentPort = port

	daemon.Touch(vmName)
	return state, nil
}

// peekVMState 读取 VM 状态但不触发启动；VM 未运行或状态不可用时返回 nil。
// 供只读查询路径（如容器状态刷新）使用，避免冷启动休眠 VM。
func peekVMState(vmName string) *vmlib.VMState {
	if vmName == "" {
		return nil
	}
	daemon := getDaemon()
	if !daemon.IsRunning(vmName) {
		return nil
	}
	state, err := daemon.GetState(vmName)
	if err != nil {
		return nil
	}
	return state
}

// shortID 截取容器 ID 前 12 位
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func newRunCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run [-d|-it] [--rm] [--vm NAME] [--network NAME] [-p HOST:CONTAINER] IMAGE [COMMAND...]",
		Short: "Run a container",
		Long: `Run a container. Flags support both "--flag value" and "--flag=value" forms.
See also: runtime help run (Cobra) lists standard flags when not using raw argv.`,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, rawArgs []string) error {
			opts, args, err := parseRunArgs(cmd, rawArgs)
			if errors.Is(err, errHelpPrinted) {
				return nil
			}
			if err != nil {
				return err
			}
			detach := opts.Detach
			interactive := opts.Interactive
			autoRemove := opts.AutoRemove

			if detach && interactive {
				return fmt.Errorf("-d and -it cannot be used together")
			}

			if len(args) == 0 {
				return fmt.Errorf("image name required")
			}

			req, err := createRequestFromRunOpts(opts, args)
			if err != nil {
				return err
			}
			interactiveCmd := req.Command
			userCommandLen := len(req.Command)
			if interactive {
				req.Command = []string{"sleep", "86400"}
				if len(interactiveCmd) == 0 {
					interactiveCmd = []string{"/bin/sh"}
				}
			}
			ctx := context.Background()
			createResp, err := daemonContainerCreate(ctx, req)
			if err != nil {
				return err
			}
			startResp, err := daemonContainerStart(ctx, createResp.ID)
			if err != nil {
				return err
			}
			state := startResp.State
			if state == nil {
				state = createResp.State
			}
			if state == nil {
				return fmt.Errorf("daemon returned no container state")
			}
			cleanupContainer := func() {
				_ = daemonContainerRemove(context.Background(), state.ID)
			}
			if detach || (userCommandLen == 0 && !interactive) {
				fmt.Println(shortID(state.ID))
				return nil
			}
			client, conn, err := connectAgent(state.AgentPort)
			if err != nil {
				return err
			}
			defer conn.Close()
			if interactive && len(interactiveCmd) > 0 {
				exitCode, err := execInteractive(ctx, client, state.ID, interactiveCmd)
				if err != nil {
					fmt.Fprintf(os.Stderr, "interactive exec failed: %v\n", err)
				}
				if autoRemove {
					cleanupContainer()
				} else {
					_ = daemonContainerStop(context.Background(), state.ID)
				}
				if exitCode != 0 {
					os.Exit(exitCode)
				}
				return nil
			}

			if userCommandLen > 0 {
				waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Hour)
				waitResp, waitErr := client.WaitTask(waitCtx, &agentv1.WaitTaskRequest{ContainerId: state.ID})
				waitCancel()
				exitCode := 0
				if waitErr != nil {
					fmt.Fprintf(os.Stderr, "wait task: %v\n", waitErr)
					exitCode = 1
				} else if waitResp != nil {
					exitCode = int(waitResp.ExitCode)
				}
				logPath := fmt.Sprintf("/var/log/containers/%s.log", state.ID)
				logCtx, logCancel := context.WithTimeout(context.Background(), 30*time.Second)
				logResp, logErr := client.ExecInVM(logCtx, &agentv1.ExecCommandRequest{Command: []string{"cat", logPath}})
				logCancel()
				if logErr == nil && logResp != nil {
					if logResp.Stdout != "" {
						fmt.Print(logResp.Stdout)
					}
					if logResp.Stderr != "" {
						fmt.Fprint(os.Stderr, logResp.Stderr)
					}
				}

				if autoRemove {
					cleanupContainer()
				} else {
					_ = daemonContainerStop(context.Background(), state.ID)
				}
				if exitCode != 0 {
					os.Exit(exitCode)
				}
				return nil
			}
			fmt.Println(shortID(state.ID))
			fmt.Fprintf(os.Stderr, "Use: runtime exec %s /bin/sh\n", shortID(state.ID))
			return nil
		},
	}
	attachRunCLIFlags(cmd)
	return cmd
}

func newCreateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "create [OPTIONS] IMAGE [COMMAND...]",
		Short:              "Create a container (without starting it)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, rawArgs []string) error {
			opts, args, err := parseCreateArgs(cmd, rawArgs)
			if errors.Is(err, errHelpPrinted) {
				return nil
			}
			if err != nil {
				return err
			}
			if len(args) == 0 {
				return fmt.Errorf("image name required")
			}
			req, err := createRequestFromRunOpts(opts, args)
			if err != nil {
				return err
			}
			resp, err := daemonContainerCreate(context.Background(), req)
			if err != nil {
				return err
			}
			fmt.Println(shortID(resp.ID))
			return nil
		},
	}
	attachCreateCLIFlags(cmd)
	return cmd
}

func newStartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "start CONTAINER...",
		Short: "Start one or more stopped/created containers",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, ref := range args {
				resp, err := daemonContainerStart(context.Background(), ref)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error starting %s: %v\n", ref, err)
					continue
				}
				fmt.Println(shortID(resp.ID))
			}
			return nil
		},
	}
}

type interactiveStream = grpc.BidiStreamingClient[agentv1.ExecInteractiveRequest, agentv1.ExecInteractiveResponse]

// interactiveExec 交互式执行公共泵：open 建立双向流后发送 start，桥接 stdin/stdout，返回退出码。
func interactiveExec(ctx context.Context, open func(context.Context) (interactiveStream, error), start *agentv1.ExecInteractiveStart) (int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := open(ctx)
	if err != nil {
		return -1, fmt.Errorf("open stream: %w", err)
	}

	// 发送 start 消息
	if err := stream.Send(&agentv1.ExecInteractiveRequest{
		Payload: &agentv1.ExecInteractiveRequest_Start{Start: start},
	}); err != nil {
		return -1, fmt.Errorf("send start: %w", err)
	}

	// 设置终端 raw mode
	oldState, err := makeRaw(os.Stdin.Fd())
	if err == nil {
		defer restore(os.Stdin.Fd(), oldState)
	}

	exitCode := 0
	done := make(chan struct{})

	// stdin → stream
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&agentv1.ExecInteractiveRequest{
					Payload: &agentv1.ExecInteractiveRequest_StdinData{
						StdinData: append([]byte{}, buf[:n]...),
					},
				}); sendErr != nil {
					return
				}
			}
			if err != nil {
				stream.CloseSend()
				return
			}
		}
	}()

	// stream → stdout/stderr
	go func() {
		defer close(done)
		for {
			resp, err := stream.Recv()
			if err != nil {
				return
			}
			switch p := resp.Payload.(type) {
			case *agentv1.ExecInteractiveResponse_StdoutData:
				os.Stdout.Write(p.StdoutData)
			case *agentv1.ExecInteractiveResponse_StderrData:
				os.Stderr.Write(p.StderrData)
			case *agentv1.ExecInteractiveResponse_ExitCode:
				exitCode = int(p.ExitCode)
				return
			case *agentv1.ExecInteractiveResponse_Error:
				fmt.Fprintf(os.Stderr, "error: %s\n", p.Error)
				exitCode = 1
				return
			}
		}
	}()

	<-done
	cancel()
	if oldState != nil {
		restore(os.Stdin.Fd(), oldState)
	}
	return exitCode, nil
}

// execInteractive 通过流式 gRPC 执行交互式命令
func execInteractive(ctx context.Context, client agentv1.AgentServiceClient, containerID string, command []string) (int, error) {
	open := func(ctx context.Context) (interactiveStream, error) {
		stream, err := client.ExecInteractive(ctx)
		if err != nil {
			return nil, err
		}
		agentTracef("host → agent: ExecInteractive stream ready id=%s cmd=%v", shortID(containerID), command)
		return stream, nil
	}
	exitCode, err := interactiveExec(ctx, open, &agentv1.ExecInteractiveStart{
		ContainerId: containerID,
		Command:     command,
		Tty:         true,
	})
	agentTracef("host → agent: ExecInteractive finished exit=%d id=%s", exitCode, shortID(containerID))
	return exitCode, err
}

// vmExecInteractive 在 VM 内交互式执行命令
func vmExecInteractive(ctx context.Context, client agentv1.AgentServiceClient, command []string) (int, error) {
	open := func(ctx context.Context) (interactiveStream, error) {
		return client.ExecInVMInteractive(ctx)
	}
	return interactiveExec(ctx, open, &agentv1.ExecInteractiveStart{
		Command: command,
		Tty:     true,
	})
}

// parseFloat 解析浮点数
func parseFloat(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty float value")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid float value %q: %w", s, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, fmt.Errorf("invalid float value %q", s)
	}
	return v, nil
}

// parseMemory 解析内存大小（支持 m/g 后缀）
func parseMemory(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return 0, fmt.Errorf("empty memory value")
	}
	suffix := s[len(s)-1]
	switch suffix {
	case 'g', 'G':
		return parseMemoryWithMultiplier(s, s[:len(s)-1], 1024*1024*1024)
	case 'm', 'M':
		return parseMemoryWithMultiplier(s, s[:len(s)-1], 1024*1024)
	case 'k', 'K':
		return parseMemoryWithMultiplier(s, s[:len(s)-1], 1024)
	default:
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid memory value %q: %w", s, err)
		}
		if v <= 0 {
			return 0, fmt.Errorf("invalid memory value %q", s)
		}
		return v, nil
	}
}

func parseMemoryWithMultiplier(original, value string, multiplier int64) (int64, error) {
	if value == "" {
		return 0, fmt.Errorf("invalid memory value %q", original)
	}
	v, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory value %q: %w", original, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, fmt.Errorf("invalid memory value %q", original)
	}
	bytes := v * float64(multiplier)
	const maxInt64 = 1<<63 - 1
	if bytes > float64(maxInt64) {
		return 0, fmt.Errorf("memory value %q overflows int64", original)
	}
	return int64(bytes), nil
}

// autoStartVM 自动启动 VM
func autoStartVM(ctx context.Context, name, arch string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	vmDef := cfg.GetVMDef(name)
	if vmDef.Port == 0 || !agentPortAvailable(vmDef.Port) {
		vmDef.Port = nextAvailableAgentPort(cfg)
	}

	// 架构优先级：调用方显式指定 > 配置里记住的 > VM 名后缀 > 宿主架构。
	// 显式指定的要落盘，供后续只有 VM 名称的启动路径复用。
	requestedArch, err := validateRuntimeArch(arch)
	if err != nil {
		return err
	}
	vmArch, err := resolveVMArch(name, requestedArch, vmDef.Arch)
	if err != nil {
		return fmt.Errorf("VM %s config: %w", name, err)
	}
	if requestedArch != "" && vmDef.Arch != requestedArch {
		vmDef.Arch = requestedArch
		cfg.VMs[name] = vmDef
		if err := config.Save(cfg); err != nil {
			return fmt.Errorf("persist VM arch: %w", err)
		}
	}

	kernelVersion := effectiveKernelVersion(vmDef.Kernel)
	initHub.add(name, "vm", "vm", "", "", fmt.Sprintf("检查启动资产：内核 %s / initramfs / 磁盘模板（%s）…", kernelVersion, vmArch))
	kernelPath, initrdPath, err := bootAssetsFor(kernelVersion, vmArch)
	if err != nil {
		initHub.add(name, "vm", "vm", "warn", "", fmt.Sprintf("启动资产检查失败：%v", err))
		return err
	}
	initHub.add(name, "vm", "vm", "", "", fmt.Sprintf("启动资产就绪：kernel=%s · initramfs=%s", kernelPath, initrdPath))

	daemon := getDaemon()
	initHub.add(name, "vm", "vm", "", "", fmt.Sprintf("启动虚拟机 %s · %s · %d vCPU · %d MB 内存 · 内核 %s", name, vmArch, vmDef.CPUs, vmDef.Memory, kernelVersion))
	initHub.add(name, "vm", "vm", "", "", "准备虚拟机磁盘（首次启动或上次初始化中断会使用干净磁盘，避免残留占用）并探测硬件加速器，随后拉起 QEMU…")
	state, exited, err := daemon.Start(name, kernelPath, initrdPath, vmArch, vmDef.Memory, vmDef.CPUs, vmDef.Port, vmDef.DiskSize, currentRegistryPort(), 30*time.Minute)
	if err != nil {
		initHub.add(name, "vm", "vm", "warn", "", fmt.Sprintf("启动虚拟机失败：%v", err))
		return err
	}

	agentTracef("VM %s started (PID %d, port %d)", name, state.PID, state.AgentPort)
	initHub.add(name, "vm", "vm", "", "", fmt.Sprintf("QEMU 已启动（PID %d）· 加速器 %s · agent 端口 %d", state.PID, state.QEMUAccel, state.AgentPort))
	if strings.EqualFold(state.QEMUAccel, "tcg") {
		initHub.add(name, "vm", "vm", "warn", "", "硬件加速不可用 → 使用 TCG 软件模拟（速度较慢，首次启动可能需数分钟）")
	} else if state.QEMUAccel != "" {
		initHub.add(name, "vm", "vm", "ok", "", fmt.Sprintf("使用 %s 硬件加速", strings.ToUpper(state.QEMUAccel)))
	}
	if state.LogFile != "" {
		initHub.add(name, "vm", "vm", "", "", fmt.Sprintf("串口日志接入：%s", state.LogFile))
		go tailVMLog(name, state.LogFile, exited)
	}

	if hostArch := hostRuntimeArch(); hostArch != "" && vmArch != hostArch {
		fmt.Fprintf(os.Stderr, "Cross-arch VM (%s on %s), this may take a while...\n", vmArch, hostArch)
	}
	client, conn, err := connectAgentInteractive(ctx, state.AgentPort, exited, name)
	if err != nil {
		// 只有用户取消（ctx 取消）或 VM 进程退出才会走到这里；不再因为"慢"自动停止。
		if stopErr := daemon.Stop(name); stopErr != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("初始化已停止: %w (cleanup failed: %v)", err, stopErr)
			}
			return fmt.Errorf("VM started but agent not ready: %w (cleanup failed: %v)", err, stopErr)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("初始化已停止: %w", err)
		}
		return fmt.Errorf("VM started but agent not ready: %w", err)
	}
	conn.Close()
	_ = client
	fmt.Fprintf(os.Stderr, "VM %s ready\n", name)
	// agent 已就绪，后台与 guest 容器状态对齐，不阻塞 VM ensure 路径
	if defaultDaemonServer != nil {
		go defaultDaemonServer.reconcileContainersAfterVMStart(context.Background(), state)
	}
	return nil
}

func newPsCommand() *cobra.Command {
	var all bool
	var vmFilter string
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			containers, err := daemonListContainers(context.Background())
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "CONTAINER ID\tIMAGE\tCOMMAND\tSTATUS\tARCH\tVM\tCREATED")

			for _, c := range containers {
				// --vm 过滤
				if vmFilter != "" && c.VMName != vmFilter {
					continue
				}
				// 默认只显示 running，-a 显示全部（除 removed）
				if !all && c.Status != "running" {
					continue
				}
				if all && c.Status == "removed" {
					continue
				}

				cmdStr := ""
				if len(c.Command) > 0 {
					cmdStr = fmt.Sprintf("%v", c.Command)
					if len(cmdStr) > 20 {
						cmdStr = cmdStr[:20] + "..."
					}
				}
				vm := c.VMName
				if vm == "" {
					vm = "-"
				}
				arch := c.Arch
				if arch == "" {
					arch = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
					shortID(c.ID), c.Image, cmdStr, c.Status, arch, vm,
					timeSince(c.CreatedAt))
			}

			w.Flush()
			return nil
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "Show all containers (default: running only)")
	cmd.Flags().StringVar(&vmFilter, "vm", "", "Filter by VM name")
	return cmd
}

func newStopCommand() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "stop [container...]",
		Short: "Stop one or more containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			var targets []string
			if all {
				containers, err := daemonListContainers(context.Background())
				if err != nil {
					return err
				}
				for _, c := range containers {
					if c.Status == "running" {
						targets = append(targets, c.ID)
					}
				}
			} else {
				if len(args) == 0 {
					return fmt.Errorf("requires at least 1 container ID, or use --all")
				}
				targets = args
			}
			for _, ref := range targets {
				if err := daemonContainerStop(context.Background(), ref); err != nil {
					fmt.Fprintf(os.Stderr, "Error stopping %s: %v\n", ref, err)
					continue
				}
				fmt.Println(shortID(ref))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Stop all running containers")
	return cmd
}

func newRmCommand() *cobra.Command {
	var force, all bool
	cmd := &cobra.Command{
		Use:   "rm [container...]",
		Short: "Remove one or more containers",
		RunE: func(cmd *cobra.Command, args []string) error {
			containers, err := daemonListContainers(context.Background())
			if err != nil {
				return err
			}
			byRef := make(map[string]*container.PersistedState)
			for _, c := range containers {
				byRef[c.ID] = c
				byRef[shortID(c.ID)] = c
			}
			var targets []string
			if all {
				for _, c := range containers {
					if force || c.Status != "running" {
						targets = append(targets, c.ID)
					}
				}
			} else {
				if len(args) == 0 {
					return fmt.Errorf("requires at least 1 container ID, or use --all")
				}
				targets = args
			}
			for _, ref := range targets {
				if st := byRef[ref]; st != nil && st.Status == "running" && !force {
					fmt.Fprintf(os.Stderr, "Error: cannot remove running container %s, use -f\n", shortID(st.ID))
					continue
				}
				if err := daemonContainerRemove(context.Background(), ref); err != nil {
					fmt.Fprintf(os.Stderr, "Error removing %s: %v\n", ref, err)
					continue
				}
				fmt.Println(shortID(ref))
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&force, "force", "f", false, "Force remove running containers")
	cmd.Flags().BoolVar(&all, "all", false, "Remove all containers")
	return cmd
}

func newExecCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "exec [-it] [--vm NAME|--vm=NAME] CONTAINER COMMAND...",
		Short:              "Execute a command in a container",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, rawArgs []string) error {
			vmOverride, interactive, args, err := parseExecArgs(cmd, rawArgs)
			if errors.Is(err, errHelpPrinted) {
				return nil
			}
			if err != nil {
				return err
			}

			if len(args) < 2 {
				return fmt.Errorf("usage: exec [-it] [--vm NAME] CONTAINER COMMAND...")
			}

			containerRef := args[0]
			command := args[1:]

			containerResp, err := daemonGetContainer(context.Background(), containerRef)
			if err != nil {
				return err
			}
			state := containerResp.State
			if state == nil {
				return fmt.Errorf("daemon returned no container state")
			}

			if state.Status != "running" {
				return fmt.Errorf("container %s is not running (status: %s)", containerRef, state.Status)
			}

			// 确定 agent 端口：优先 --vm 覆盖，否则从 state 读取
			agentPort := state.AgentPort
			if vmOverride != "" {
				port, err := resolveVM(vmOverride)
				if err != nil {
					return err
				}
				agentPort = port
			}
			if agentPort == 0 {
				return fmt.Errorf("container %s has no associated VM, use --vm to specify", containerRef)
			}

			agentTraceVMLog(state.VMName)
			client, conn, err := connectAgent(agentPort)
			if err != nil {
				return err
			}
			defer conn.Close()

			if interactive {
				ctx := context.Background()
				exitCode, err := execInteractive(ctx, client, state.ID, command)
				if err != nil {
					return fmt.Errorf("interactive exec failed: %v", err)
				}
				if exitCode != 0 {
					os.Exit(exitCode)
				}
				return nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			agentTracef("host → agent: RPC ExecCommand id=%s cmd=%v", shortID(state.ID), command)
			execResp, err := client.ExecCommand(ctx, &agentv1.ExecCommandRequest{
				ContainerId: state.ID,
				Command:     command,
			})
			if err != nil {
				return fmt.Errorf("exec failed: %v", err)
			}
			agentTracef("host → agent: ExecCommand OK id=%s exit=%d", shortID(state.ID), execResp.ExitCode)

			if execResp.Stdout != "" {
				fmt.Print(execResp.Stdout)
			}
			if execResp.Stderr != "" {
				fmt.Fprint(os.Stderr, execResp.Stderr)
			}

			if execResp.ExitCode != 0 {
				os.Exit(int(execResp.ExitCode))
			}
			return nil
		},
	}
}

func newCpCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "cp SRC DEST",
		Short: "Copy files between host and container (CONTAINER:PATH or local path)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			src, dst := args[0], args[1]

			// 判断方向：CONTAINER:/path 或 本地路径
			srcContainer, srcPath := parseCpArg(src)
			dstContainer, dstPath := parseCpArg(dst)

			if srcContainer != "" && dstContainer != "" {
				return fmt.Errorf("cannot copy between two containers")
			}
			if srcContainer == "" && dstContainer == "" {
				return fmt.Errorf("one of SRC or DEST must be CONTAINER:PATH")
			}

			if dstContainer != "" {
				// host → container
				data, err := os.ReadFile(srcPath)
				if err != nil {
					return fmt.Errorf("read %s: %w", srcPath, err)
				}

				resp, err := daemonGetContainer(context.Background(), dstContainer)
				if err != nil {
					return err
				}
				state := resp.State
				if state == nil {
					return fmt.Errorf("daemon returned no container state")
				}
				if state.AgentPort == 0 {
					return fmt.Errorf("container %s has no VM", dstContainer)
				}

				client, conn, err := connectAgent(state.AgentPort)
				if err != nil {
					return err
				}
				defer conn.Close()

				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				containerDst, err := cleanContainerCopyPath(dstPath)
				if err != nil {
					return err
				}
				tmpRel := fmt.Sprintf("cp-%s", shortID(state.ID))
				tmpAbs := path.Join(agentFileRoot, tmpRel)
				// guest 侧临时文件用完即删（尽力而为）
				defer func() {
					cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cleanupCancel()
					_, _ = client.ExecInVM(cleanupCtx, &agentv1.ExecCommandRequest{Command: []string{"rm", "-f", tmpAbs}})
				}()
				_, err = client.CopyFileToGuest(ctx, &agentv1.CopyFileToGuestRequest{
					Path: tmpRel,
					Data: data,
					Mode: 0644,
				})
				if err != nil {
					return fmt.Errorf("copy to VM: %w", err)
				}

				// 通过 ExecInVM 复制到容器的 rootfs
				containerRootfs := fmt.Sprintf("/run/containerd/io.containerd.runtime.v2.task/default/%s/rootfs", state.ID)
				copyResp, err := client.ExecInVM(ctx, &agentv1.ExecCommandRequest{
					Command: []string{"cp", tmpAbs, path.Join(containerRootfs, containerDst)},
				})
				if err != nil {
					return fmt.Errorf("copy to container: %w", err)
				}
				if copyResp.ExitCode != 0 {
					return fmt.Errorf("copy to container failed: %s%s", copyResp.Stderr, copyResp.Error)
				}

				fmt.Fprintf(os.Stderr, "Copied %s → %s:%s\n", srcPath, shortID(state.ID), dstPath)
				return nil
			}

			// container → host
			resp, err := daemonGetContainer(context.Background(), srcContainer)
			if err != nil {
				return err
			}
			state := resp.State
			if state == nil {
				return fmt.Errorf("daemon returned no container state")
			}
			if state.AgentPort == 0 {
				return fmt.Errorf("container %s has no VM", srcContainer)
			}

			client, conn, err := connectAgent(state.AgentPort)
			if err != nil {
				return err
			}
			defer conn.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			containerSrc, err := cleanContainerCopyPath(srcPath)
			if err != nil {
				return err
			}
			tmpRel := fmt.Sprintf("cp-%s", shortID(state.ID))
			tmpAbs := path.Join(agentFileRoot, tmpRel)
			// guest 侧临时文件用完即删（尽力而为）
			defer func() {
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanupCancel()
				_, _ = client.ExecInVM(cleanupCtx, &agentv1.ExecCommandRequest{Command: []string{"rm", "-f", tmpAbs}})
			}()

			// 从容器 rootfs 复制到 agent 文件交换目录，再按字节读回宿主机。
			containerRootfs := fmt.Sprintf("/run/containerd/io.containerd.runtime.v2.task/default/%s/rootfs", state.ID)
			copyResp, err := client.ExecInVM(ctx, &agentv1.ExecCommandRequest{
				Command: []string{"cp", path.Join(containerRootfs, containerSrc), tmpAbs},
			})
			if err != nil {
				return fmt.Errorf("read from container: %w", err)
			}
			if copyResp.ExitCode != 0 {
				return fmt.Errorf("read from container failed: %s%s", copyResp.Stderr, copyResp.Error)
			}
			readResp, err := client.GetFileFromGuest(ctx, &agentv1.GetFileFromGuestRequest{Path: tmpRel})
			if err != nil {
				return fmt.Errorf("read from VM: %w", err)
			}

			if err := os.WriteFile(dstPath, readResp.Data, 0644); err != nil {
				return fmt.Errorf("write %s: %w", dstPath, err)
			}

			fmt.Fprintf(os.Stderr, "Copied %s:%s → %s\n", shortID(state.ID), srcPath, dstPath)
			return nil
		},
	}
}

func cleanContainerCopyPath(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("container path required")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fmt.Errorf("container path escapes root: %q", raw)
		}
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(raw, "/"))
	if cleaned == "/" || cleaned == "." {
		return "", fmt.Errorf("invalid container path %q", raw)
	}
	return strings.TrimPrefix(cleaned, "/"), nil
}

// parseCpArg 解析 cp 参数，返回 (container, path)
// "abc123:/tmp/file" → ("abc123", "/tmp/file")
// "./local/file" → ("", "./local/file")
func parseCpArg(arg string) (string, string) {
	// 跳过 Windows 盘符如 C:\
	if len(arg) == 2 && arg[1] == ':' {
		return "", arg
	}
	for i, c := range arg {
		if c == ':' && i > 0 {
			return arg[:i], arg[i+1:]
		}
		if c == '/' || c == '\\' {
			break // 路径分隔符出现在 : 之前，说明不是 container:path
		}
	}
	return "", arg
}

func newLogsCommand() *cobra.Command {
	var follow bool
	var tail string

	cmd := &cobra.Command{
		Use:   "logs CONTAINER",
		Short: "Fetch logs of a container",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := daemonGetContainer(context.Background(), args[0])
			if err != nil {
				return err
			}
			state := resp.State
			if state == nil {
				return fmt.Errorf("daemon returned no container state")
			}
			if state.AgentPort == 0 {
				return fmt.Errorf("container %s has no VM", args[0])
			}

			client, conn, err := connectAgent(state.AgentPort)
			if err != nil {
				return err
			}
			defer conn.Close()

			logPath := fmt.Sprintf("/var/log/containers/%s.log", state.ID)

			if follow {
				// -f: 用流式 ExecInVMInteractive 执行 tail -f
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				tailCmd := []string{"tail", "-f"}
				if tail != "" {
					tailCmd = append(tailCmd, "-n", tail)
				}
				tailCmd = append(tailCmd, logPath)

				stream, err := client.ExecInVMInteractive(ctx)
				if err != nil {
					return fmt.Errorf("logs follow: %w", err)
				}
				if err := stream.Send(&agentv1.ExecInteractiveRequest{
					Payload: &agentv1.ExecInteractiveRequest_Start{
						Start: &agentv1.ExecInteractiveStart{
							Command: tailCmd,
							Tty:     false,
						},
					},
				}); err != nil {
					return fmt.Errorf("logs follow send: %w", err)
				}

				// Ctrl+C → cancel context → 中断 stream
				sigCh := make(chan os.Signal, 1)
				signal.Notify(sigCh, os.Interrupt)
				go func() {
					<-sigCh
					cancel()
				}()

				for {
					resp, err := stream.Recv()
					if err != nil {
						break
					}
					switch p := resp.Payload.(type) {
					case *agentv1.ExecInteractiveResponse_StdoutData:
						os.Stdout.Write(p.StdoutData)
					case *agentv1.ExecInteractiveResponse_StderrData:
						os.Stderr.Write(p.StderrData)
					case *agentv1.ExecInteractiveResponse_ExitCode:
						return nil
					case *agentv1.ExecInteractiveResponse_Error:
						return fmt.Errorf("logs: %s", p.Error)
					}
				}
				return nil
			}

			// 非 follow 模式
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			var command []string
			if tail != "" {
				command = []string{"tail", "-n", tail, logPath}
			} else {
				command = []string{"cat", logPath}
			}

			logResp, err := client.ExecInVM(ctx, &agentv1.ExecCommandRequest{
				Command: command,
			})
			if err != nil {
				return fmt.Errorf("logs failed: %v", err)
			}
			if logResp.Stdout != "" {
				fmt.Print(logResp.Stdout)
			} else {
				fmt.Fprintf(os.Stderr, "No logs available for container %s\n", shortID(state.ID))
			}
			if logResp.Stderr != "" {
				fmt.Fprint(os.Stderr, logResp.Stderr)
			}
			return nil
		},
	}

	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow log output")
	cmd.Flags().StringVarP(&tail, "tail", "n", "", "Number of lines to show from the end")
	return cmd
}

func newImagesCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "images",
		Short: "List images",
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := getImageManager()
			if err != nil {
				return err
			}

			ctx := context.Background()
			images, err := mgr.List(ctx)
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "REPOSITORY\tTAG\tARCH\tDIGEST\tSIZE")

			for _, img := range images {
				shortDigest := img.Digest
				if len(shortDigest) > 19 {
					shortDigest = shortDigest[:19]
				}
				arch := img.Arch
				if arch == "" {
					arch = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
					img.Name, img.Tag, arch, shortDigest, formatSize(img.Size))
			}

			w.Flush()
			return nil
		},
	}
}

func newPullCommand() *cobra.Command {
	var username, password string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "pull [image]",
		Short: "Pull an image",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			auth, err := registryAuthFromFlags(args[0], username, password, passwordStdin)
			if err != nil {
				return err
			}
			mgr, err := getImageManagerWithAuth(auth)
			if err != nil {
				return err
			}

			ctx := context.Background()
			fmt.Printf("Pulling %s...\n", args[0])
			if err := mgr.Pull(ctx, args[0]); err != nil {
				return err
			}

			fmt.Printf("Successfully pulled %s\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&username, "registry-username", "", "Registry username for this pull")
	cmd.Flags().StringVar(&password, "registry-password", "", "Registry password for this pull (may be visible in shell history)")
	cmd.Flags().BoolVar(&passwordStdin, "registry-password-stdin", false, "Read registry password from stdin")
	return cmd
}

func newLoginCommand() *cobra.Command {
	var username, password string
	var passwordStdin bool
	cmd := &cobra.Command{
		Use:   "login REGISTRY",
		Short: "Log in to a private OCI registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			username = strings.TrimSpace(username)
			if username == "" {
				return fmt.Errorf("--username is required")
			}
			if password != "" && passwordStdin {
				return fmt.Errorf("--password and --password-stdin cannot be used together")
			}
			if passwordStdin {
				data, err := io.ReadAll(passwordInput)
				if err != nil {
					return fmt.Errorf("read password from stdin: %w", err)
				}
				password = strings.TrimRight(string(data), "\r\n")
			}
			if password == "" {
				return fmt.Errorf("password is required; use --password-stdin or --password")
			}
			auth := image.RegistryAuth{Registry: args[0], Username: username, Password: password}
			if err := image.SaveRegistryAuth("", auth); err != nil {
				return err
			}
			fmt.Printf("Login succeeded for %s as %s\n", auth.Normalized().Registry, username)
			return nil
		},
	}
	cmd.Flags().StringVarP(&username, "username", "u", "", "Registry username")
	cmd.Flags().StringVar(&password, "password", "", "Registry password (may be visible in shell history)")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "Read registry password from stdin")
	return cmd
}

func newLogoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout REGISTRY",
		Short: "Remove saved credentials for a registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := image.DeleteRegistryAuth("", args[0]); err != nil {
				return err
			}
			fmt.Printf("Removed credentials for %s\n", strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(args[0], "https://"), "http://"), "/"))
			return nil
		},
	}
}

func newRmiCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "rmi [image]",
		Short: "Remove an image",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mgr, err := getImageManager()
			if err != nil {
				return err
			}

			ctx := context.Background()
			if err := mgr.Delete(ctx, args[0]); err != nil {
				return err
			}

			fmt.Printf("Removed %s\n", args[0])
			return nil
		},
	}
}

func newNetworkCommand() *cobra.Command {
	networkCmd := &cobra.Command{
		Use:   "network",
		Short: "Manage networks",
	}

	var subnet string
	var netVMName string
	createCmd := &cobra.Command{
		Use:   "create [name]",
		Short: "Create a network",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			daemonNet, err := daemonCreateNetwork(context.Background(), networkCreateRequest{Name: args[0], Subnet: subnet, VM: netVMName})
			if err != nil {
				return err
			}
			fmt.Printf("Network %s created (subnet=%s, gateway=%s)\n", daemonNet.Name, daemonNet.Subnet, daemonNet.Gateway)
			return nil
		},
	}
	createCmd.Flags().StringVar(&subnet, "subnet", "", "Subnet CIDR (default: 172.18.0.0/16)")
	createCmd.Flags().StringVar(&netVMName, "vm", "", "VM to create the bridge in (default: default VM)")
	networkCmd.AddCommand(createCmd)

	networkCmd.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: "List networks",
		RunE: func(cmd *cobra.Command, args []string) error {
			networks, err := daemonListNetworks(context.Background())
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tDRIVER\tSUBNET\tGATEWAY")
			for _, n := range networks {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", n.Name, n.Driver, n.Subnet, n.Gateway)
			}
			w.Flush()
			return nil
		},
	})

	rmNetCmd := &cobra.Command{
		Use:   "rm [name]",
		Short: "Remove a network",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := daemonRemoveNetwork(context.Background(), args[0]); err != nil {
				return err
			}
			fmt.Printf("Network %s removed\n", args[0])
			return nil
		},
	}
	networkCmd.AddCommand(rmNetCmd)

	return networkCmd
}

// autoAllocSubnet 自动分配不重复的 /24 子网
// 从 172.19.0.0/24 开始递增（172.18.0.0/16 留给 default）
func autoAllocSubnet(store *container.StateStore) (string, error) {
	networks, _ := store.ListNetworks()
	used := make(map[string]bool)
	for _, n := range networks {
		used[n.Subnet] = true
	}

	for third := 19; third <= 254; third++ {
		candidate := fmt.Sprintf("172.%d.0.0/24", third)
		if !used[candidate] {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no available /24 subnet")
}

func timeSince(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d seconds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

func formatSize(bytes int64) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(bytes)/(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(bytes)/(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(bytes)/(1<<10))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

func makeRaw(fd uintptr) (*term.State, error) {
	return term.MakeRaw(int(fd))
}

func restore(fd uintptr, state *term.State) {
	term.Restore(int(fd), state)
}

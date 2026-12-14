package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	agentv1 "pwnbox/runtime/api/agent/v1"
	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/container"
	"pwnbox/runtime/pkg/image"
	"pwnbox/runtime/pkg/portutil"
	vmlib "pwnbox/runtime/pkg/vm"
	"pwnbox/runtime/pkg/vm/kernel"
)

func startTestDaemonHTTP(t *testing.T, store *container.StateStore) (*http.Server, string) {
	t.Helper()
	tempRoot := os.TempDir()
	if runtime.GOOS != "windows" {
		tempRoot = "/tmp" // 保持 Unix socket 路径短于 darwin 的 104 字节限制
	}
	sockDir, err := os.MkdirTemp(tempRoot, "pwnbox-sock-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sockDir)
	})
	sock := filepath.Join(sockDir, "pwnbox.sock")
	t.Setenv(daemonSocketEnv, sock)
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sock, 0600); err != nil {
		t.Fatal(err)
	}
	handler, _ := newDaemonHTTPServer(store)
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = os.Remove(sock)
	})
	return srv, sock
}

func TestDaemonHTTPUnixSocketHealth(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, sock := startTestDaemonHTTP(t, store)
	if _, err := os.Stat(sock); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(sock); err != nil {
		t.Fatal(err)
	} else if runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		t.Fatalf("socket permissions = %o, want no group/other permissions", st.Mode().Perm())
	}

	body, err := daemonRequest(context.Background(), http.MethodGet, "/v1/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ready"] != true {
		t.Fatalf("ready = %v, want true", resp["ready"])
	}
	if resp["guest_arch"] != "amd64" {
		t.Fatalf("guest_arch = %v, want amd64", resp["guest_arch"])
	}
	if resp["vm"] == "" {
		t.Fatalf("vm should be included in health response: %#v", resp)
	}
	if resp["vm_status"] != "not_started" {
		t.Fatalf("vm_status = %v, want not_started", resp["vm_status"])
	}
	if count, ok := resp["vm_count"].(float64); !ok || count != 0 {
		t.Fatalf("vm_count = %v, want 0", resp["vm_count"])
	}
	if _, ok := resp["vms"].([]any); !ok {
		t.Fatalf("vms missing or wrong type: %#v", resp["vms"])
	}
}

func TestValidateLoopbackTCPAddr(t *testing.T) {
	tests := []struct {
		name    string
		addr    string
		wantErr bool
	}{
		{name: "ipv4 loopback", addr: "127.0.0.1:19090"},
		{name: "ipv6 loopback", addr: "[::1]:19090"},
		{name: "localhost", addr: "localhost:19090"},
		{name: "wildcard ipv4", addr: "0.0.0.0:19090", wantErr: true},
		{name: "wildcard ipv6", addr: "[::]:19090", wantErr: true},
		{name: "lan", addr: "192.168.1.2:19090", wantErr: true},
		{name: "invalid", addr: "127.0.0.1", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateLoopbackTCPAddr(tt.addr)
			if tt.wantErr && err == nil {
				t.Fatalf("validateLoopbackTCPAddr(%q) succeeded, want error", tt.addr)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("validateLoopbackTCPAddr(%q) = %v", tt.addr, err)
			}
		})
	}
}

func blockingSleepCommand() *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 3600")
	}
	return exec.Command("sleep", "3600")
}

// TestDaemonHelperProcess 是测试自执行辅助子进程：与测试二进制同名，可通过 daemon 进程名校验。
func TestDaemonHelperProcess(t *testing.T) {
	if os.Getenv("PWNBOX_TEST_HELPER_PROCESS") != "1" {
		return
	}
	time.Sleep(time.Hour)
}

func blockingDaemonProcessCommand() *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run", "^TestDaemonHelperProcess$")
	cmd.Env = append(os.Environ(), "PWNBOX_TEST_HELPER_PROCESS=1")
	return cmd
}

func TestDaemonPingHasRequestDeadline(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	if _, err := ensureDaemonAdminToken(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	t.Setenv(daemonAddressEnv, listener.Addr().String())

	release := make(chan struct{})
	accepted := make(chan struct{})
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		close(accepted)
		<-release
		_ = conn.Close()
	}()
	result := make(chan error, 1)
	started := time.Now()
	go func() { result <- daemonPing() }()
	select {
	case err = <-result:
		if err == nil {
			t.Fatal("daemonPing unexpectedly succeeded against a silent server")
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Fatalf("daemonPing took %s, want bounded request", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemonPing did not honor its request deadline")
	}
	close(release)
	<-accepted
}

func TestProcessIdentityUsesFullExecutablePathOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux procfs identity test")
	}
	name, _, ok := processIdentity(os.Getpid())
	if !ok {
		t.Fatal("processIdentity did not resolve current process")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(executable)
	if err != nil {
		want = executable
	}
	got, err := filepath.EvalSymlinks(name)
	if err != nil {
		got = name
	}
	if filepath.Clean(got) != filepath.Clean(want) {
		t.Fatalf("processIdentity path = %q, want full executable path %q", name, executable)
	}
}

func TestRecoverStaleGameboxDaemonPID_RemovesPidFileWhenProcessGone(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	runDir := filepath.Join(home, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(daemonSocketEnv, filepath.Join(runDir, "pwnbox.sock"))
	pid := 1999939999
	if err := os.WriteFile(daemonPIDPath(), []byte(strconv.Itoa(pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverStaleGameboxDaemonPID(pid); err != nil {
		t.Fatalf("recoverStaleGameboxDaemonPID: %v", err)
	}
	if _, err := os.Stat(daemonPIDPath()); !os.IsNotExist(err) {
		t.Fatalf("pid file should be removed, err=%v", err)
	}
}

func TestRecoverStaleGameboxDaemonPID_KillsChildProcess(t *testing.T) {
	home := t.TempDir()
	runDir := filepath.Join(home, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_HOME", home)
	t.Setenv(daemonSocketEnv, filepath.Join(runDir, "pwnbox.sock"))
	cmd := blockingDaemonProcessCommand()
	if err := cmd.Start(); err != nil {
		t.Skip("blocking helper:", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			<-done
		}
	})
	if err := os.WriteFile(daemonPIDPath(), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !daemonPIDFileMatches(cmd.Process.Pid, daemonPIDPath()) {
		name, started, identityOK := processIdentity(cmd.Process.Pid)
		info, _ := os.Stat(daemonPIDPath())
		exe, _ := os.Executable()
		var mtime any = "<missing>"
		if info != nil {
			mtime = info.ModTime()
		}
		t.Fatalf("test daemon PID should match: name=%q exe=%q start=%s identityOK=%v pidMtime=%v", name, exe, started, identityOK, mtime)
	}
	if err := recoverStaleGameboxDaemonPID(cmd.Process.Pid); err != nil {
		t.Fatalf("recoverStaleGameboxDaemonPID: %v", err)
	}
	select {
	case <-done:
		waited = true
	case <-time.After(5 * time.Second):
		t.Fatal("recoverStaleGameboxDaemonPID did not kill matching child")
	}
}

// 进程名不含 pwnbox，模拟 daemon 崩溃后 PID 被无关进程复用：
// recover 不得发信号，只按 stale 清理 pid 文件。
func TestRecoverStaleGameboxDaemonPID_RefusesReusedPID(t *testing.T) {
	home := t.TempDir()
	runDir := filepath.Join(home, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_HOME", home)
	t.Setenv(daemonSocketEnv, filepath.Join(runDir, "pwnbox.sock"))
	cmd := blockingSleepCommand()
	if err := cmd.Start(); err != nil {
		t.Skip("blocking helper:", err)
	}
	if daemonPIDFileMatches(cmd.Process.Pid, daemonPIDPath()) {
		t.Fatal("daemonPIDFileMatches = true for non-pwnbox process")
	}
	if err := os.WriteFile(daemonPIDPath(), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverStaleGameboxDaemonPID(cmd.Process.Pid); err != nil {
		t.Fatalf("recoverStaleGameboxDaemonPID: %v", err)
	}
	if _, err := os.Stat(daemonPIDPath()); !os.IsNotExist(err) {
		t.Fatalf("pid file should be removed, err=%v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = cmd.Process.Kill()
			<-done
		}
	})
	select {
	case err := <-done:
		waited = true
		t.Fatalf("unrelated process was killed: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestDaemonHTTPUnixSocketListsState(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(&container.PersistedState{ID: "abcdef123456", Name: "web", Image: "nginx", Status: "created", VMName: "default"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveNetwork(&container.NetworkState{Name: "gb0", Subnet: "172.18.0.0/16", Gateway: "172.18.0.1", Driver: "bridge"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveProxy(container.NewProxyState("default", 9090, 18080, "abcdef123456", "172.18.0.2", 80, "tcp")); err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	var containers []*container.PersistedState
	body, err := daemonRequest(context.Background(), http.MethodGet, "/v1/containers", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &containers); err != nil {
		t.Fatal(err)
	}
	if len(containers) != 1 || containers[0].Name != "web" {
		t.Fatalf("containers = %#v", containers)
	}

	var networks []*container.NetworkState
	body, err = daemonRequest(context.Background(), http.MethodGet, "/v1/networks", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &networks); err != nil {
		t.Fatal(err)
	}
	if len(networks) != 1 || networks[0].Name != "gb0" {
		t.Fatalf("networks = %#v", networks)
	}

	var proxies []*container.ProxyState
	body, err = daemonRequest(context.Background(), http.MethodGet, "/v1/proxies", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &proxies); err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 1 || proxies[0].HostPort != 18080 {
		t.Fatalf("proxies = %#v", proxies)
	}
}

func TestDaemonCreateValidation(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := &daemonServer{store: store, proxy: container.NewPortProxyManager(store, "")}

	if _, err := srv.createContainer(context.Background(), containerCreateRequest{Image: "nginx", Ports: []string{"18080:80/tcp"}}); err == nil {
		t.Fatal("expected ports without user bridge network to fail")
	}
	if _, err := srv.createContainer(context.Background(), containerCreateRequest{Image: "nginx", Network: "gb0", Ports: []string{"18080:80/udp"}}); err == nil {
		t.Fatal("expected udp publish to fail")
	}

	if err := store.SaveContainer(&container.PersistedState{ID: "existing123456", Image: "nginx", Status: "created", Network: "gb0", PortPublish: []string{"18080:80/tcp"}}); err != nil {
		t.Fatal(err)
	}
	if err := validatePortPublishes(store, "new123456", "gb0", []string{"18080:8080/tcp"}); err == nil {
		t.Fatal("expected duplicate host port to fail")
	}
	if err := validatePortPublishes(store, "new123456", "gb0", []string{"18081:8080/tcp", "18081:8081/tcp"}); err == nil {
		t.Fatal("expected duplicate host port in request to fail")
	}
}

func TestNormalizePortPublishesAutoAssign(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ports, err := normalizePortPublishes(store, []string{"0:80/tcp", "0:443/tcp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 2 {
		t.Fatalf("ports = %#v", ports)
	}
	firstHost, firstContainer, _, err := portutil.ParsePortPublishAllowAuto(ports[0])
	if err != nil {
		t.Fatal(err)
	}
	secondHost, secondContainer, _, err := portutil.ParsePortPublishAllowAuto(ports[1])
	if err != nil {
		t.Fatal(err)
	}
	if firstHost <= 0 || secondHost <= 0 || firstHost == secondHost {
		t.Fatalf("normalized ports = %#v", ports)
	}
	if firstContainer != 80 || secondContainer != 443 {
		t.Fatalf("normalized ports = %#v", ports)
	}
}

func TestNormalizePortPublishesAutoAssignKeepsListener(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ports, listeners, err := normalizePortPublishesWithUsage([]string{"0:80/tcp", "0:443/tcp"}, make(map[int]struct{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 2 || len(listeners) != 2 {
		t.Fatalf("ports = %#v, listeners = %d", ports, len(listeners))
	}
	for i, lis := range listeners {
		if lis == nil {
			t.Fatalf("listener %d is nil", i)
		}
		// 监听器应仍处于打开状态并可被关闭
		if err := lis.Close(); err != nil {
			t.Fatalf("close listener %d: %v", i, err)
		}
		hostPort, _, _, err := portutil.ParsePortPublish(ports[i])
		if err != nil {
			t.Fatal(err)
		}
		if hostPort != lis.Addr().(*net.TCPAddr).Port {
			t.Fatalf("port mismatch: allocated %d, listener %d", hostPort, lis.Addr().(*net.TCPAddr).Port)
		}
	}
	// 关闭后重新监听相同端口应成功（端口已释放）
	hostPort, _, _, err := portutil.ParsePortPublish(ports[0])
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", hostPort))
	if err != nil {
		t.Fatalf("rebind allocated port: %v", err)
	}
	lis.Close()

	_ = store
}

func TestPreboundListenerUsedByProxy(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ports, listeners, err := normalizePortPublishesWithUsage([]string{"0:80/tcp"}, make(map[int]struct{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 1 || len(listeners) != 1 {
		t.Fatalf("ports = %#v, listeners = %d", ports, len(listeners))
	}
	hostPort, _, _, err := portutil.ParsePortPublish(ports[0])
	if err != nil {
		t.Fatal(err)
	}

	s := &daemonServer{
		store:       store,
		proxy:       container.NewPortProxyManager(store, ""),
		preboundLis: make(map[string]net.Listener),
	}
	s.storePreboundListeners("c1", []string{"0:80/tcp"}, ports, listeners)

	proxy := container.NewProxyState("default", 9090, hostPort, "c1", "172.18.0.2", 80, "tcp")
	lis := s.takePreboundListener("c1", hostPort)
	if lis == nil {
		t.Fatal("prebound listener not found")
	}
	if err := s.proxy.AddProxy(proxy, lis); err != nil {
		t.Fatalf("AddProxy with prebound listener: %v", err)
	}
	// 监听应已被 proxy 接管，外部无法再次绑定同一端口
	if _, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", hostPort)); err == nil {
		t.Fatal("port should be held by proxy listener")
	}
}

func TestContainerStatusRefreshFromAgent(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())

	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	agentPort := lis.Addr().(*net.TCPAddr).Port

	srv := grpc.NewServer()
	fake := &ipReconcileAgent{
		containers: []*agentv1.Container{
			{Id: "abc123456789", Status: "running", Ip: "172.18.0.99"},
		},
	}
	agentv1.RegisterAgentServiceServer(srv, fake)
	go srv.Serve(lis)
	defer srv.Stop()

	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(&container.PersistedState{
		ID:        "abc123456789",
		Name:      "web",
		Image:     "nginx",
		Status:    "running",
		VMName:    "default-amd64",
		IP:        "172.18.0.2",
		AgentPort: agentPort,
	}); err != nil {
		t.Fatal(err)
	}

	s := &daemonServer{
		store:              store,
		proxy:              container.NewPortProxyManager(store, gbconfig.VMDir()),
		agentPool:          newAgentConnPool(),
		statusRefreshCache: make(map[string]statusRefreshEntry),
		preboundLis:        make(map[string]net.Listener),
	}
	refreshed := s.refreshContainerStatusFromAgent(&container.PersistedState{
		ID:        "abc123456789",
		Status:    "running",
		VMName:    "default-amd64",
		IP:        "172.18.0.2",
		AgentPort: agentPort,
	})
	if refreshed.Status != "running" {
		t.Fatalf("status = %q, want running", refreshed.Status)
	}
	if refreshed.IP != "172.18.0.99" {
		t.Fatalf("IP = %q, want 172.18.0.99", refreshed.IP)
	}
	// 持久化状态应已被更新
	updated, err := store.GetContainer("abc123456789")
	if err != nil {
		t.Fatal(err)
	}
	if updated.IP != "172.18.0.99" {
		t.Fatalf("persisted IP = %q, want 172.18.0.99", updated.IP)
	}

	// 缓存有效期内再次刷新不应再次访问 agent；修改 fake IP 验证缓存生效
	fake.containers[0].Ip = "172.18.0.100"
	cached := s.refreshContainerStatusFromAgent(&container.PersistedState{
		ID:        "abc123456789",
		Status:    "running",
		VMName:    "default-amd64",
		IP:        "172.18.0.99",
		AgentPort: agentPort,
	})
	if cached.IP != "172.18.0.99" {
		t.Fatalf("cached refresh IP = %q, want 172.18.0.99", cached.IP)
	}
}

func TestInjectPublishedPortEnv(t *testing.T) {
	req := containerCreateRequest{
		Ports: []string{"18080:80/tcp", "18081:443/tcp"},
		Env:   map[string]string{"CONTAINER_ENDPOINT": "challenge.example"},
	}
	injectPublishedPortEnv(&req)
	if got := req.Env["CONTAINER_PORT"]; got != "18080,18081" {
		t.Fatalf("CONTAINER_PORT = %q", got)
	}
	if got := req.Env["CONTAINER_ENDPOINT"]; got != "challenge.example" {
		t.Fatalf("CONTAINER_ENDPOINT = %q", got)
	}

	req.Env["CONTAINER_PORT"] = "custom"
	injectPublishedPortEnv(&req)
	if got := req.Env["CONTAINER_PORT"]; got != "custom" {
		t.Fatalf("CONTAINER_PORT override = %q", got)
	}
}

func TestDaemonVMEnsureEndpoint(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	if _, err := daemonRequest(context.Background(), http.MethodGet, "/v1/vm/ensure", nil); err == nil {
		t.Fatal("GET /v1/vm/ensure should fail with 405")
	}
	// 无 kernel 环境下 autoStartVM 必然失败，接口应返回错误而不是挂起
	_, err = daemonRequest(context.Background(), http.MethodPost, "/v1/vm/ensure", vmEnsureRequest{Name: "default-amd64", Arch: "amd64"})
	if err == nil {
		t.Fatal("POST /v1/vm/ensure without kernel should fail")
	}
}

func TestValidateRuntimeArch(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: ""},
		{in: "auto", want: ""},
		{in: "amd64", want: "amd64"},
		{in: "x86_64", want: "amd64"},
		{in: "linux/amd64", want: "amd64"},
		{in: "arm64", want: "arm64"},
		{in: " ARM64 ", want: "arm64"},
		{in: "linux/aarch64", want: "arm64"},
		{in: "linux/amd64/v2", want: "amd64"},
		{in: "linux/auto", wantErr: true},
		{in: "mips", wantErr: true},
		{in: "386", wantErr: true},
		{in: "ppc64le", wantErr: true},
		{in: "amd64/v2", wantErr: true},
	}
	for _, tc := range cases {
		got, err := validateRuntimeArch(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("validateRuntimeArch(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("validateRuntimeArch(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

func TestPlatformArchValidation(t *testing.T) {
	if got, ok := platformArch("linux/x86_64/v2"); !ok || got != "amd64" {
		t.Fatalf("platformArch alias = (%q, %v)", got, ok)
	}
	for _, platform := range []string{"amd64", "windows/amd64", "linux/mips", "linux/amd64/"} {
		if got, ok := platformArch(platform); ok {
			t.Errorf("platformArch(%q) = (%q, true), want invalid", platform, got)
		}
	}
}

func TestAutoStartVMExplicitArchOverridesAndPersists(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)

	cfg := gbconfig.DefaultConfig()
	cfg.VMs["helloctf-vm"] = &gbconfig.VMDef{
		Kernel: "6.12-lts",
		Memory: 512,
		CPUs:   1,
		Arch:   "arm64",
	}
	if err := gbconfig.Save(cfg); err != nil {
		t.Fatal(err)
	}
	kernelDir := filepath.Join(home, "kernels")
	if err := os.MkdirAll(kernelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kernelDir, "vmlinuz-"+kernel.DefaultVersion+"-amd64"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 旧配置为 arm64，显式指定 amd64 必须覆盖并落盘，且真正按 amd64 查找内核。
	err := autoStartVM(context.Background(), "helloctf-vm", "amd64")
	if err == nil || !strings.Contains(err.Error(), "initramfs") {
		t.Fatalf("autoStartVM(amd64) error = %v, want missing initramfs after finding amd64 kernel", err)
	}
	saved, err := gbconfig.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := saved.VMs["helloctf-vm"].Arch; got != "amd64" {
		t.Fatalf("persisted arch = %q, want amd64", got)
	}

	// 后续无显式 arch 的调用（如 resolveVMState）应沿用已落盘的 amd64，而不是退回宿主架构。
	err = autoStartVM(context.Background(), "helloctf-vm", "")
	if err == nil || !strings.Contains(err.Error(), "initramfs-"+kernel.DefaultVersion+"-amd64.img") {
		t.Fatalf("autoStartVM(remembered) error = %v, want missing amd64 initramfs", err)
	}
}

func TestAutoStartVMRejectsInvalidArch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)

	if err := autoStartVM(context.Background(), "helloctf-vm", "mips"); err == nil || !strings.Contains(err.Error(), "unsupported arch") {
		t.Fatalf("autoStartVM(mips) error = %v, want unsupported arch", err)
	}
	if _, err := os.Stat(gbconfig.ConfigPath()); !os.IsNotExist(err) {
		t.Fatalf("config.json should not be written for invalid arch, stat err = %v", err)
	}

	cfg := gbconfig.DefaultConfig()
	cfg.VMs["helloctf-vm"] = &gbconfig.VMDef{Arch: "mips"}
	if err := gbconfig.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := autoStartVM(context.Background(), "helloctf-vm", ""); err == nil || !strings.Contains(err.Error(), "unsupported arch") {
		t.Fatalf("autoStartVM(config mips) error = %v, want unsupported arch", err)
	}
}

func TestAutoStartVMPersistArchError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)

	// 悬空符号链接让 config.Load 按未初始化处理，而 config.Save 写入不存在的目标目录时失败。
	if err := os.Symlink(filepath.Join(home, "missing", "config.json"), gbconfig.ConfigPath()); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := autoStartVM(context.Background(), "helloctf-vm", "amd64"); err == nil || !strings.Contains(err.Error(), "persist VM arch") {
		t.Fatalf("autoStartVM error = %v, want persist VM arch error", err)
	}
}

func startFakeQEMUProcess(t *testing.T) int {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Skipf("open test binary: %v", err)
	}
	defer src.Close()

	ext := filepath.Ext(exe)
	if runtime.GOOS == "windows" && ext == "" {
		ext = ".exe"
	}
	dstPath := filepath.Join(t.TempDir(), "qemu-system-test"+ext)
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Skipf("create fake qemu binary: %v", err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		t.Skipf("copy fake qemu binary: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Skipf("close fake qemu binary: %v", err)
	}

	cmd := exec.Command(dstPath, "-test.run", "^TestDaemonHelperProcess$")
	cmd.Env = append(os.Environ(), "PWNBOX_TEST_HELPER_PROCESS=1")
	if err := cmd.Start(); err != nil {
		t.Skipf("start fake qemu process: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd.Process.Pid
}

func writeTestVMState(t *testing.T, name string, pid int, arch string) {
	t.Helper()
	if err := os.MkdirAll(gbconfig.VMDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(&vmlib.VMState{
		Name:      name,
		PID:       pid,
		Arch:      arch,
		AgentPort: 19099,
		StartedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gbconfig.VMDir(), name+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonVMEnsureArchHandling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	t.Run("reject invalid arch", func(t *testing.T) {
		_, err := daemonRequest(context.Background(), http.MethodPost, "/v1/vm/ensure", vmEnsureRequest{Name: "helloctf-vm", Arch: "mips"})
		if err == nil || !strings.Contains(err.Error(), "unsupported arch") {
			t.Fatalf("ensure(mips) error = %v, want unsupported arch", err)
		}
		if _, statErr := os.Stat(gbconfig.ConfigPath()); !os.IsNotExist(statErr) {
			t.Fatalf("config.json should not be written for invalid arch, stat err = %v", statErr)
		}

		_, err = daemonRequest(context.Background(), http.MethodPost, "/v1/containers/create", containerCreateRequest{Image: "busybox:latest", Arch: "mips"})
		if err == nil || !strings.Contains(err.Error(), "unsupported arch") {
			t.Fatalf("createContainer(mips) error = %v, want unsupported arch", err)
		}
	})

	t.Run("explicit arch overrides and persists", func(t *testing.T) {
		cfg := gbconfig.DefaultConfig()
		cfg.VMs["helloctf-vm"] = &gbconfig.VMDef{Arch: "arm64", Memory: 512, CPUs: 1}
		if err := gbconfig.Save(cfg); err != nil {
			t.Fatal(err)
		}
		_, err := daemonRequest(context.Background(), http.MethodPost, "/v1/vm/ensure", vmEnsureRequest{Name: "helloctf-vm", Arch: "x86_64"})
		if err == nil || !strings.Contains(err.Error(), "not found for arch amd64") {
			t.Fatalf("ensure(x86_64) error = %v, want amd64 kernel lookup", err)
		}
		saved, err := gbconfig.Load()
		if err != nil {
			t.Fatal(err)
		}
		if got := saved.VMs["helloctf-vm"].Arch; got != "amd64" {
			t.Fatalf("persisted arch = %q, want amd64", got)
		}
	})

	t.Run("running VM reports actual arch", func(t *testing.T) {
		pid := startFakeQEMUProcess(t)
		writeTestVMState(t, "helloctf-vm", pid, "amd64")
		if !getDaemon().IsRunning("helloctf-vm") {
			t.Skip("fake qemu process not recognized on this platform")
		}

		for _, reqArch := range []string{"", "arm64", "amd64"} {
			body, err := daemonRequest(context.Background(), http.MethodPost, "/v1/vm/ensure", vmEnsureRequest{Name: "helloctf-vm", Arch: reqArch})
			if err != nil {
				t.Fatalf("ensure(%q) on running VM: %v", reqArch, err)
			}
			var resp vmEnsureResponse
			if err := json.Unmarshal(body, &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Name != "helloctf-vm" || !resp.Running || resp.Arch != "amd64" {
				t.Fatalf("ensure(%q) resp = %+v, want running amd64 VM", reqArch, resp)
			}
		}

		if _, err := daemonRequest(context.Background(), http.MethodPost, "/v1/vm/ensure", vmEnsureRequest{Name: "helloctf-vm", Arch: "mips"}); err == nil || !strings.Contains(err.Error(), "unsupported arch") {
			t.Fatalf("ensure(mips) on running VM error = %v, want unsupported arch", err)
		}
	})
}

func TestAgentConnPoolClosePort(t *testing.T) {
	p := newAgentConnPool()
	p.conns["19090:aaa"] = &pooledAgentConn{}
	p.conns["19090:bbb"] = &pooledAgentConn{}
	p.conns["19091:ccc"] = &pooledAgentConn{}
	p.closePort(19090)
	if len(p.conns) != 1 || p.conns["19091:ccc"] == nil {
		t.Fatalf("conns = %#v, want only 19091 entry left", p.conns)
	}
	p.closePort(19091)
	if len(p.conns) != 0 {
		t.Fatalf("conns = %#v, want empty", p.conns)
	}
}

func TestExecFrameRoundTrip(t *testing.T) {
	left, right := net.Pipe()
	defer left.Close()
	defer right.Close()

	payload := []byte("hello")
	errCh := make(chan error, 1)
	go func() {
		errCh <- writeExecFrame(left, execFrameStdout, payload)
	}()
	frameType, got, err := readExecFrame(right)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if frameType != execFrameStdout || string(got) != string(payload) {
		t.Fatalf("frame = (%d,%q)", frameType, string(got))
	}
}

func TestEnsureDaemonAdminToken(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())

	token, err := ensureDaemonAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 64 {
		t.Fatalf("token len = %d, want 64 hex chars", len(token))
	}
	st, err := os.Stat(daemonAdminTokenPath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		t.Fatalf("token file permissions = %o, want no group/other permissions", st.Mode().Perm())
	}
	again, err := ensureDaemonAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	if again != token {
		t.Fatal("existing token should be reused, not regenerated")
	}

	if err := os.WriteFile(daemonAdminTokenPath(), []byte("preset-token"), 0600); err != nil {
		t.Fatal(err)
	}
	reused, err := ensureDaemonAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	if reused != "preset-token" {
		t.Fatalf("reused = %q, want preset-token", reused)
	}
}

func TestDaemonAuthMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := daemonAuthMiddleware("secret", next)

	cases := []struct {
		name   string
		path   string
		header string
		want   int
	}{
		{"health exempt", "/v1/health", "", http.StatusOK},
		{"missing token", "/v1/containers", "", http.StatusUnauthorized},
		{"wrong token", "/v1/containers", "Bearer nope", http.StatusUnauthorized},
		{"valid token", "/v1/containers", "Bearer secret", http.StatusOK},
		{"shutdown needs token", "/v1/shutdown", "", http.StatusUnauthorized},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func TestDaemonTCPAuthEndToEnd(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	token, err := ensureDaemonAdminToken()
	if err != nil {
		t.Fatal(err)
	}
	handler, _ := newDaemonHTTPServer(store)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(daemonAddressEnv, lis.Addr().String())
	srv := &http.Server{Handler: daemonAuthMiddleware(token, handler)}
	go func() {
		_ = srv.Serve(lis)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	// CLI helper 自动读 token 文件并带 header
	if _, err := daemonRequest(context.Background(), http.MethodGet, "/v1/containers", nil); err != nil {
		t.Fatalf("daemonRequest with auto token: %v", err)
	}
	// /v1/health 豁免
	if _, err := daemonRequest(context.Background(), http.MethodGet, "/v1/health", nil); err != nil {
		t.Fatalf("health: %v", err)
	}
	// 无 header 直接请求 -> 401
	resp, err := http.Get("http://" + lis.Addr().String() + "/v1/containers")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no-token status = %d, want 401", resp.StatusCode)
	}
	// token 文件缺失时 CLI 报错提示
	if err := os.Remove(daemonAdminTokenPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := daemonRequest(context.Background(), http.MethodGet, "/v1/containers", nil); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Fatalf("missing token err = %v, want admin token hint", err)
	}
}

func TestImageKeepRefs(t *testing.T) {
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(&container.PersistedState{ID: "aaa111", Image: "nginx", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(&container.PersistedState{ID: "bbb222", Image: "example.com/lab/pwn-challenge:v1", Status: "stopped"}); err != nil {
		t.Fatal(err)
	}
	keep, err := imageKeepRefs(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(keep) != 2 || !keep["nginx:latest"] || !keep["example.com/lab/pwn-challenge:v1"] {
		t.Fatalf("keep = %#v", keep)
	}
}

type ipReconcileAgent struct {
	agentv1.UnimplementedAgentServiceServer
	containers []*agentv1.Container
}

func (a *ipReconcileAgent) Ping(ctx context.Context, req *agentv1.PingRequest) (*agentv1.PingResponse, error) {
	return &agentv1.PingResponse{Message: "pong"}, nil
}

func (a *ipReconcileAgent) ListContainers(ctx context.Context, req *agentv1.ListContainersRequest) (*agentv1.ListContainersResponse, error) {
	return &agentv1.ListContainersResponse{Containers: a.containers}, nil
}

func TestReconcileContainersAfterVMStart_UpdatesContainerIP(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())

	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	agentPort := lis.Addr().(*net.TCPAddr).Port

	srv := grpc.NewServer()
	fake := &ipReconcileAgent{
		containers: []*agentv1.Container{
			{Id: "abc123456789", Status: "running", Ip: "172.18.0.99"},
		},
	}
	agentv1.RegisterAgentServiceServer(srv, fake)
	go srv.Serve(lis)
	defer srv.Stop()

	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(&container.PersistedState{
		ID:        "abc123456789",
		Name:      "web",
		Image:     "nginx",
		Status:    "running",
		VMName:    "default-amd64",
		IP:        "172.18.0.2",
		AgentPort: agentPort,
	}); err != nil {
		t.Fatal(err)
	}

	s := &daemonServer{
		store:     store,
		proxy:     container.NewPortProxyManager(store, gbconfig.VMDir()),
		agentPool: newAgentConnPool(),
	}
	s.reconcileContainersAfterVMStart(context.Background(), &vmlib.VMState{
		Name:      "default-amd64",
		AgentPort: agentPort,
	})

	updated, err := store.GetContainer("abc123456789")
	if err != nil {
		t.Fatal(err)
	}
	if updated.IP != "172.18.0.99" {
		t.Errorf("container IP = %q, want 172.18.0.99", updated.IP)
	}
}

func TestEnsureImageOfflineMissingFailsImmediately(t *testing.T) {
	t.Setenv("PWNBOX_HOME", t.TempDir())
	t.Setenv("PWNBOX_OFFLINE", "1")
	err := ensureImage(context.Background(), "example/missing:latest", nil, "linux/amd64")
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") || !strings.Contains(err.Error(), "not available locally") {
		t.Fatalf("ensureImage offline error = %v", err)
	}
}

func TestEnsureImageOfflineFastPathValidatesBlobs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", home)
	t.Setenv("PWNBOX_GUEST_ARCH", "amd64")
	mgr, err := image.NewManagerForTest(filepath.Join(home, "images"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Pull(context.Background(), "example/local:latest"); err != nil {
		t.Fatal(err)
	}
	manifest, err := mgr.GetManifest(context.Background(), "example/local:latest")
	if err != nil || len(manifest.Layers) == 0 {
		t.Fatalf("GetManifest() = %+v, %v", manifest, err)
	}
	blobPath := filepath.Join(home, "images", "blobs", "sha256", manifest.Layers[0].Digest.Hex())
	if err := os.Remove(blobPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_OFFLINE", "1")
	err = ensureImage(context.Background(), "example/local:latest", nil, "linux/amd64")
	if err == nil || !strings.Contains(err.Error(), "layer 1 blob") {
		t.Fatalf("ensureImage offline incomplete error = %v", err)
	}
}

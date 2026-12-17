package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	agentv1 "pwnbox/runtime/api/agent/v1"
)

const (
	defaultPort             = "9090"
	version                 = "0.1.0"
	containerdDisk          = "/dev/vda"
	containerdRoot          = "/var/lib/containerd"
	defaultFileTransferRoot = "/tmp/gamebox-agent-files"
	maxGuestFileBytes       = 64 << 20
)

func agentError(err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "not found"):
		return status.Error(codes.NotFound, s)
	case strings.Contains(s, "not running"), strings.Contains(s, "is not running"):
		return status.Error(codes.FailedPrecondition, s)
	case strings.Contains(s, "cannot delete running"), strings.Contains(s, "already exists"):
		return status.Error(codes.FailedPrecondition, s)
	default:
		return status.Error(codes.Internal, s)
	}
}

// agentListenPort 返回 agent 监听端口（AGENT_PORT 环境变量，缺省 9090）。
// 所有引用 agent 端口的代码（含容器网络封锁规则）必须从这里取，保持单一来源。
func agentListenPort() string {
	port := strings.TrimSpace(os.Getenv("AGENT_PORT"))
	if port == "" {
		port = defaultPort
	}
	return port
}

func main() {
	// --log-relay：把 stdin 逐行同时写入 tee 文件与串口（供 /init 实时转发 containerd 日志）
	if runLogRelay(os.Args[1:]) {
		return
	}
	log.SetPrefix("[guest-agent] ")
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	// --mount-disk：仅挂载磁盘后退出（由 init 脚本在 containerd 启动前调用）
	if len(os.Args) > 1 && os.Args[1] == "--mount-disk" {
		mountContainerdDisk()
		return
	}

	// 确保 PATH 包含常用路径
	os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")

	port := agentListenPort()

	agentToken := strings.TrimSpace(os.Getenv("AGENT_TOKEN"))
	if agentToken == "" {
		// fail-closed：空 token 拒绝启动，通常意味着 qemu_fw_cfg 模块未加载且 cmdline 回退缺失。
		log.Fatal("AGENT_TOKEN is empty, refusing to start unauthenticated")
	}
	server := grpc.NewServer(
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             20 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    60 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.UnaryInterceptor(agentAuthUnaryInterceptor(agentToken)),
		grpc.StreamInterceptor(agentAuthStreamInterceptor(agentToken)),
	)

	agentService := NewAgentService()

	agentv1.RegisterAgentServiceServer(server, agentService)

	// 监听端口（明确使用 IPv4，确保 QEMU 端口转发工作）
	listenAddr := fmt.Sprintf("0.0.0.0:%s", port)
	lis, err := net.Listen("tcp4", listenAddr)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", listenAddr, err)
	}

	log.Printf("Guest Agent v%s listening on %s", version, listenAddr)

	// 优雅关闭
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		<-sigCh

		log.Println("Shutting down gracefully...")
		server.GracefulStop()
	}()

	if err := server.Serve(lis); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}

func agentAuthUnaryInterceptor(token string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := validateAgentToken(ctx, token); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

func agentAuthStreamInterceptor(token string) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := validateAgentToken(stream.Context(), token); err != nil {
			return err
		}
		return handler(srv, stream)
	}
}

func validateAgentToken(ctx context.Context, token string) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing agent token")
	}
	for _, got := range md.Get("x-gamebox-agent-token") {
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1 {
			return nil
		}
	}
	return status.Error(codes.Unauthenticated, "invalid agent token")
}

// AgentService 实现 gRPC 服务
type AgentService struct {
	agentv1.UnimplementedAgentServiceServer
	containerManager *ContainerManager
}

// NewAgentService 创建 Agent 服务
func NewAgentService() *AgentService {
	mgr, err := NewContainerManager()
	if err != nil {
		log.Fatalf("Failed to create container manager: %v", err)
	}
	return &AgentService{
		containerManager: mgr,
	}
}

// NewAgentServiceWithBackend 使用指定后端创建 Agent 服务（用于测试）
func NewAgentServiceWithBackend(backend ContainerBackend) *AgentService {
	return &AgentService{
		containerManager: NewContainerManagerWithBackend(backend),
	}
}

// Ping 健康检查
func (s *AgentService) Ping(ctx context.Context, req *agentv1.PingRequest) (*agentv1.PingResponse, error) {
	return &agentv1.PingResponse{
		Message: "pong",
	}, nil
}

// GetStatus 获取 Agent 状态
func (s *AgentService) GetStatus(ctx context.Context, req *agentv1.GetStatusRequest) (*agentv1.GetStatusResponse, error) {
	containerCount := s.containerManager.Count()

	return &agentv1.GetStatusResponse{
		Version:        version,
		Ready:          true,
		ContainerCount: int32(containerCount),
	}, nil
}

// CreateContainer 创建容器
func (s *AgentService) CreateContainer(ctx context.Context, req *agentv1.CreateContainerRequest) (*agentv1.CreateContainerResponse, error) {
	if req.Config == nil {
		return nil, status.Error(codes.InvalidArgument, "container config is required")
	}
	log.Printf("RPC CreateContainer id=%s image=%s command=%v", req.Config.Id, req.Config.Image, req.Config.Command)

	containerID, err := s.containerManager.Create(ctx, req.Config)
	if err != nil {
		log.Printf("CreateContainer failed: %v", err)
		return nil, agentError(err)
	}
	log.Printf("CreateContainer OK id=%s", containerID)

	return &agentv1.CreateContainerResponse{
		ContainerId: containerID,
	}, nil
}

// StartContainer 启动容器
func (s *AgentService) StartContainer(ctx context.Context, req *agentv1.StartContainerRequest) (*agentv1.StartContainerResponse, error) {
	log.Printf("RPC StartContainer id=%s", req.ContainerId)
	err := s.containerManager.Start(ctx, req.ContainerId)
	if err != nil {
		log.Printf("StartContainer failed id=%s: %v", req.ContainerId, err)
		return nil, agentError(err)
	}
	log.Printf("StartContainer OK id=%s", req.ContainerId)

	return &agentv1.StartContainerResponse{
		Success: true,
	}, nil
}

// WaitTask 阻塞直到主 task 退出（containerd API，不依赖 ctr 命令行）
func (s *AgentService) WaitTask(ctx context.Context, req *agentv1.WaitTaskRequest) (*agentv1.WaitTaskResponse, error) {
	if req.GetContainerId() == "" {
		return nil, status.Error(codes.InvalidArgument, "container_id required")
	}
	be, ok := s.containerManager.backend.(*ContainerdBackend)
	if !ok {
		return nil, status.Error(codes.Unimplemented, "wait task requires containerd backend")
	}
	code, err := be.WaitTaskExit(ctx, req.ContainerId)
	if err != nil {
		return nil, agentError(err)
	}
	return &agentv1.WaitTaskResponse{ExitCode: int32(code)}, nil
}

// StopContainer 停止容器
func (s *AgentService) StopContainer(ctx context.Context, req *agentv1.StopContainerRequest) (*agentv1.StopContainerResponse, error) {
	log.Printf("RPC StopContainer id=%s", req.ContainerId)
	err := s.containerManager.Stop(ctx, req.ContainerId, req.Timeout)
	if err != nil {
		return nil, agentError(err)
	}

	return &agentv1.StopContainerResponse{
		Success: true,
	}, nil
}

// DeleteContainer 删除容器
func (s *AgentService) DeleteContainer(ctx context.Context, req *agentv1.DeleteContainerRequest) (*agentv1.DeleteContainerResponse, error) {
	log.Printf("RPC DeleteContainer id=%s", req.ContainerId)
	err := s.containerManager.Delete(ctx, req.ContainerId)
	if err != nil {
		return nil, agentError(err)
	}

	return &agentv1.DeleteContainerResponse{
		Success: true,
	}, nil
}

// ListContainers 列出所有容器
func (s *AgentService) ListContainers(ctx context.Context, req *agentv1.ListContainersRequest) (*agentv1.ListContainersResponse, error) {
	containers, err := s.containerManager.List(ctx)
	if err != nil {
		return nil, agentError(err)
	}

	return &agentv1.ListContainersResponse{
		Containers: containers,
	}, nil
}

// GetContainer 获取容器信息
func (s *AgentService) GetContainer(ctx context.Context, req *agentv1.GetContainerRequest) (*agentv1.GetContainerResponse, error) {
	container, err := s.containerManager.Get(ctx, req.ContainerId)
	if err != nil {
		return nil, agentError(err)
	}

	return &agentv1.GetContainerResponse{
		Container: container,
	}, nil
}

// ExecCommand 在容器中执行命令
func (s *AgentService) ExecCommand(ctx context.Context, req *agentv1.ExecCommandRequest) (*agentv1.ExecCommandResponse, error) {
	log.Printf("RPC ExecCommand id=%s cmd=%v", req.ContainerId, req.Command)
	result, err := s.containerManager.Exec(ctx, req.ContainerId, req.Command, req.Env, req.WorkingDir)
	if err != nil {
		log.Printf("ExecCommand failed id=%s: %v", req.ContainerId, err)
		return nil, agentError(err)
	}
	log.Printf("ExecCommand OK id=%s exit=%d", req.ContainerId, result.ExitCode)

	return result, nil
}

// ExecInteractive 交互式执行命令（双向流）
func (s *AgentService) ExecInteractive(stream agentv1.AgentService_ExecInteractiveServer) error {
	// 第一条消息必须是 start
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "first message must be start")
	}

	if err := s.containerManager.assertInteractiveRunnable(stream.Context(), start.ContainerId); err != nil {
		return agentError(err)
	}

	be, ok := s.containerManager.backend.(*ContainerdBackend)
	if !ok {
		return status.Error(codes.Unimplemented, "interactive exec requires containerd backend")
	}

	stdinR, stdinW := io.Pipe()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stdinW.Close()
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			if data := msg.GetStdinData(); len(data) > 0 {
				_, _ = stdinW.Write(data)
			}
		}
	}()

	stdoutW := &grpcStreamWriter{send: func(p []byte) {
		_ = stream.Send(&agentv1.ExecInteractiveResponse{
			Payload: &agentv1.ExecInteractiveResponse_StdoutData{StdoutData: append([]byte{}, p...)},
		})
	}}
	stderrW := &grpcStreamWriter{send: func(p []byte) {
		_ = stream.Send(&agentv1.ExecInteractiveResponse{
			Payload: &agentv1.ExecInteractiveResponse_StderrData{StderrData: append([]byte{}, p...)},
		})
	}}

	ctx := stream.Context()
	var outW, errW io.Writer = stdoutW, stderrW
	if start.Tty {
		errW = stdoutW
	}

	exitCode, err := be.ContainerInteractiveExec(ctx, start.ContainerId, start.Command, start.Tty, stdinR, outW, errW)
	_ = stdinR.Close()

	if err != nil {
		return status.Errorf(codes.Internal, "interactive exec: %v", err)
	}
	stream.Send(&agentv1.ExecInteractiveResponse{
		Payload: &agentv1.ExecInteractiveResponse_ExitCode{ExitCode: exitCode},
	})

	// Wait for stdin goroutine after sending ExitCode — the client will
	// cancel the stream upon receiving it, unblocking stream.Recv above.
	wg.Wait()

	return nil
}

type grpcStreamWriter struct {
	send func([]byte)
}

func (w *grpcStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.send(p)
	return len(p), nil
}

// OpenTCPProxy proxies one bidirectional byte stream to a TCP endpoint inside the guest.
func (s *AgentService) OpenTCPProxy(stream agentv1.AgentService_OpenTCPProxyServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "first message must be start")
	}
	proto := strings.ToLower(strings.TrimSpace(start.Proto))
	if proto != "" && proto != "tcp" {
		return status.Error(codes.InvalidArgument, "only tcp proxy is supported")
	}
	targetIP := strings.TrimSpace(start.TargetIp)
	if net.ParseIP(targetIP) == nil {
		return status.Error(codes.InvalidArgument, "invalid target_ip")
	}
	if start.TargetPort <= 0 || start.TargetPort > 65535 {
		return status.Error(codes.InvalidArgument, "invalid target_port")
	}

	addr := fmt.Sprintf("%s:%d", targetIP, start.TargetPort)
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(stream.Context(), "tcp", addr)
	if err != nil {
		_ = stream.Send(&agentv1.TCPProxyFrame{
			Payload: &agentv1.TCPProxyFrame_Error{Error: err.Error()},
		})
		return status.Errorf(codes.Unavailable, "dial target %s: %v", addr, err)
	}
	defer conn.Close()

	errCh := make(chan error, 2)
	done := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			frame, err := stream.Recv()
			if err != nil {
				if err != io.EOF {
					errCh <- err
				}
				closeTCPWrite(conn)
				return
			}
			if data := frame.GetData(); len(data) > 0 {
				if _, err := conn.Write(data); err != nil {
					errCh <- err
					return
				}
			}
			if closeFrame := frame.GetClose(); closeFrame != nil && closeFrame.WriteClosed {
				closeTCPWrite(conn)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&agentv1.TCPProxyFrame{
					Payload: &agentv1.TCPProxyFrame_Data{Data: append([]byte{}, buf[:n]...)},
				}); sendErr != nil {
					errCh <- sendErr
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					_ = stream.Send(&agentv1.TCPProxyFrame{
						Payload: &agentv1.TCPProxyFrame_Error{Error: err.Error()},
					})
				}
				_ = stream.Send(&agentv1.TCPProxyFrame{
					Payload: &agentv1.TCPProxyFrame_Close{Close: &agentv1.TCPProxyClose{WriteClosed: true}},
				})
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-stream.Context().Done():
		return stream.Context().Err()
	case err := <-errCh:
		return err
	case <-done:
		return nil
	}
}

func closeTCPWrite(conn net.Conn) {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.CloseWrite()
		return
	}
	_ = conn.Close()
}

// ExecInVM 在 VM 内直接执行命令（非容器内）。
// 注意：该 RPC 允许执行任意命令，安全性依赖于 agent 仅通过 QEMU hostfwd 暴露到 127.0.0.1。
func (s *AgentService) ExecInVM(ctx context.Context, req *agentv1.ExecCommandRequest) (*agentv1.ExecCommandResponse, error) {
	if len(req.Command) == 0 {
		return nil, status.Error(codes.InvalidArgument, "no command")
	}
	log.Printf("RPC ExecInVM cmd=%v", req.Command)

	cmd := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, status.Errorf(codes.Internal, "exec: %v", err)
		}
	}

	return &agentv1.ExecCommandResponse{
		ExitCode: int32(exitCode),
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}, nil
}

// ExecInVMInteractive 在 VM 内交互式执行命令
func (s *AgentService) ExecInVMInteractive(stream agentv1.AgentService_ExecInVMInteractiveServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "first message must be start")
	}

	if len(start.Command) == 0 {
		return status.Error(codes.InvalidArgument, "no command")
	}

	ctx := stream.Context()
	cmd := exec.CommandContext(ctx, start.Command[0], start.Command[1:]...)
	done := make(chan error, 1)
	sendErr := make(chan error, 1)
	var sendMu sync.Mutex
	reportSendErr := func(err error) {
		if err == nil {
			return
		}
		select {
		case sendErr <- err:
		default:
		}
	}
	send := func(resp *agentv1.ExecInteractiveResponse) bool {
		sendMu.Lock()
		err := stream.Send(resp)
		sendMu.Unlock()
		if err != nil {
			reportSendErr(err)
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			return false
		}
		return true
	}

	if start.Tty {
		ptmx, err := pty.Start(cmd)
		if err != nil {
			return status.Errorf(codes.Internal, "pty start: %v", err)
		}
		defer ptmx.Close()

		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := ptmx.Read(buf)
				if n > 0 {
					if !send(&agentv1.ExecInteractiveResponse{
						Payload: &agentv1.ExecInteractiveResponse_StdoutData{StdoutData: append([]byte{}, buf[:n]...)},
					}) {
						return
					}
				}
				if err != nil {
					break
				}
			}
		}()

		go func() {
			for {
				msg, err := stream.Recv()
				if err != nil {
					break
				}
				if data := msg.GetStdinData(); len(data) > 0 {
					if _, err := ptmx.Write(data); err != nil {
						reportSendErr(err)
						break
					}
				}
			}
		}()
	} else {
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			return status.Errorf(codes.Internal, "stdin pipe: %v", err)
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			return status.Errorf(codes.Internal, "stdout pipe: %v", err)
		}
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			return status.Errorf(codes.Internal, "stderr pipe: %v", err)
		}

		if err := cmd.Start(); err != nil {
			return status.Errorf(codes.Internal, "start command: %v", err)
		}

		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := stdoutPipe.Read(buf)
				if n > 0 {
					if !send(&agentv1.ExecInteractiveResponse{
						Payload: &agentv1.ExecInteractiveResponse_StdoutData{StdoutData: append([]byte{}, buf[:n]...)},
					}) {
						return
					}
				}
				if err != nil {
					break
				}
			}
		}()

		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := stderrPipe.Read(buf)
				if n > 0 {
					if !send(&agentv1.ExecInteractiveResponse{
						Payload: &agentv1.ExecInteractiveResponse_StderrData{StderrData: append([]byte{}, buf[:n]...)},
					}) {
						return
					}
				}
				if err != nil {
					break
				}
			}
		}()

		go func() {
			defer stdinPipe.Close()
			for {
				msg, err := stream.Recv()
				if err != nil {
					break
				}
				if data := msg.GetStdinData(); len(data) > 0 {
					if _, err := stdinPipe.Write(data); err != nil {
						reportSendErr(err)
						break
					}
				}
			}
		}()
	}

	go func() {
		done <- cmd.Wait()
	}()

	waitErr := <-done
	select {
	case err := <-sendErr:
		return status.Errorf(codes.Unavailable, "stream send: %v", err)
	default:
	}

	exitCode := 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		exitCode = 1
	}
	if !send(&agentv1.ExecInteractiveResponse{
		Payload: &agentv1.ExecInteractiveResponse_ExitCode{ExitCode: int32(exitCode)},
	}) {
		return status.Errorf(codes.Unavailable, "stream send: %v", <-sendErr)
	}
	return nil
}

func guestFileRoot() string {
	root := strings.TrimSpace(os.Getenv("AGENT_FILE_ROOT"))
	if root == "" {
		root = defaultFileTransferRoot
	}
	abs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return filepath.Clean(root)
	}
	return abs
}

func resolveGuestFilePath(raw string) (root, rel, full string, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", "", "", status.Error(codes.InvalidArgument, "path is required")
	}
	if filepath.IsAbs(raw) {
		return "", "", "", status.Error(codes.InvalidArgument, "absolute paths are not allowed")
	}
	cleaned := filepath.Clean(raw)
	if cleaned == "." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || cleaned == ".." {
		return "", "", "", status.Error(codes.InvalidArgument, "path traversal is not allowed")
	}
	root = guestFileRoot()
	full = filepath.Join(root, cleaned)
	rel, err = filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", "", status.Error(codes.InvalidArgument, "path escapes file root")
	}
	return root, rel, full, nil
}

func ensureGuestFileRoot(root string) error {
	if err := os.MkdirAll(root, 0700); err != nil {
		return status.Errorf(codes.Internal, "create file root: %v", err)
	}
	_ = os.Chmod(root, 0700)
	info, err := os.Lstat(root)
	if err != nil {
		return status.Errorf(codes.Internal, "stat file root: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return status.Error(codes.InvalidArgument, "file root is not a directory")
	}
	return nil
}

func ensureSecureParent(root, rel string) error {
	if err := ensureGuestFileRoot(root); err != nil {
		return err
	}
	dir := filepath.Dir(rel)
	if dir == "." {
		return nil
	}
	cur := root
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if err := os.Mkdir(cur, 0700); err != nil && !os.IsExist(err) {
				return status.Errorf(codes.Internal, "create parent dir: %v", err)
			}
			continue
		}
		if err != nil {
			return status.Errorf(codes.Internal, "stat parent dir: %v", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return status.Error(codes.InvalidArgument, "path contains unsafe directory")
		}
	}
	return nil
}

func openGuestFileForWrite(path string, mode os.FileMode) (*os.File, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, status.Error(codes.InvalidArgument, "path is a symlink")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, status.Errorf(codes.Internal, "stat file: %v", err)
	}
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_TRUNC|syscall.O_NOFOLLOW, uint32(mode))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "open file: %v", err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openGuestFileForRead(path string) (*os.File, os.FileInfo, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, status.Error(codes.InvalidArgument, "path is a symlink")
	} else if err != nil && !os.IsNotExist(err) {
		return nil, nil, status.Errorf(codes.Internal, "stat file: %v", err)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, nil, status.Errorf(codes.Internal, "open file: %v", err)
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, status.Errorf(codes.Internal, "stat file: %v", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, status.Error(codes.InvalidArgument, "path is not a regular file")
	}
	return f, info, nil
}

// CopyFileToGuest 复制文件到 Guest
func (s *AgentService) CopyFileToGuest(ctx context.Context, req *agentv1.CopyFileToGuestRequest) (*agentv1.CopyFileToGuestResponse, error) {
	if len(req.Data) > maxGuestFileBytes {
		return nil, status.Errorf(codes.InvalidArgument, "file too large: %d > %d", len(req.Data), maxGuestFileBytes)
	}
	root, rel, path, err := resolveGuestFilePath(req.Path)
	if err != nil {
		return nil, err
	}
	if err := ensureSecureParent(root, rel); err != nil {
		return nil, err
	}
	mode := os.FileMode(req.Mode) & 0777
	if mode == 0 {
		mode = 0644
	}
	f, err := openGuestFileForWrite(path, mode)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(req.Data); err != nil {
		_ = f.Close()
		return nil, status.Errorf(codes.Internal, "write file: %v", err)
	}
	if err := f.Close(); err != nil {
		return nil, status.Errorf(codes.Internal, "close file: %v", err)
	}

	return &agentv1.CopyFileToGuestResponse{
		Success: true,
	}, nil
}

// GetFileFromGuest 从 Guest 获取文件
func (s *AgentService) GetFileFromGuest(ctx context.Context, req *agentv1.GetFileFromGuestRequest) (*agentv1.GetFileFromGuestResponse, error) {
	root, _, path, err := resolveGuestFilePath(req.Path)
	if err != nil {
		return nil, err
	}
	if err := ensureGuestFileRoot(root); err != nil {
		return nil, err
	}
	f, info, err := openGuestFileForRead(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxGuestFileBytes {
		return nil, status.Errorf(codes.InvalidArgument, "file too large: %d > %d", info.Size(), maxGuestFileBytes)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read file: %v", err)
	}

	return &agentv1.GetFileFromGuestResponse{
		Data: data,
		Mode: int32(info.Mode()),
	}, nil
}

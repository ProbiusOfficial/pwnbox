package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"pwnbox/runtime/pkg/vm"
	"google.golang.org/grpc"
)

// PortProxyManager maintains host listeners that forward TCP connections through the guest agent.
type PortProxyManager struct {
	store     *StateStore
	stateDir  string
	daemon    *vm.Daemon
	listeners map[string]net.Listener
	proxies   map[string]*ProxyState
	conns     map[string]*grpc.ClientConn
	clients   map[string]agentv1.AgentServiceClient
	ctx       context.Context
	cancel    context.CancelFunc
	bindAddr  string
	mu        sync.Mutex
}

func NewPortProxyManager(store *StateStore, stateDir string) *PortProxyManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &PortProxyManager{
		store:     store,
		stateDir:  stateDir,
		daemon:    vm.NewDaemon(stateDir),
		listeners: make(map[string]net.Listener),
		proxies:   make(map[string]*ProxyState),
		conns:     make(map[string]*grpc.ClientConn),
		clients:   make(map[string]agentv1.AgentServiceClient),
		ctx:       ctx,
		cancel:    cancel,
	}
}

// SetBindAddress 设置端口代理监听的宿主机地址，空字符串表示使用每个 ProxyState.HostIP 的默认值。
func (m *PortProxyManager) SetBindAddress(addr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bindAddr = addr
}

// AddProxy adds a single proxy and starts its listener immediately (fast path for container start).
// 可传入 create 阶段预绑定的 net.Listener，避免端口在 create->start 之间被其他进程抢占。
func (m *PortProxyManager) AddProxy(p *ProxyState, lis ...net.Listener) error {
	if p == nil || (p.Proto != "" && strings.ToLower(p.Proto) != "tcp") {
		return nil
	}
	var existing net.Listener
	if len(lis) > 0 {
		existing = lis[0]
	}
	return m.ensureListener(p.ID, p, existing)
}

// RemoveProxy stops the listener for a single proxy (fast path for container stop/remove).
func (m *PortProxyManager) RemoveProxy(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lis, ok := m.listeners[id]; ok {
		_ = lis.Close()
		delete(m.listeners, id)
	}
	delete(m.proxies, id)
}

// Reconcile starts listeners for persisted proxies and closes listeners no longer present.
// 跳过 VM 未运行的代理；单个 ensureListener 失败时收集错误而不是直接返回。
func (m *PortProxyManager) Reconcile(ctx context.Context) error {
	proxies, err := m.store.ListProxies()
	if err != nil {
		return err
	}
	want := make(map[string]*ProxyState, len(proxies))
	for _, p := range proxies {
		if p.Proto != "" && strings.ToLower(p.Proto) != "tcp" {
			continue
		}
		// 若 state 文件存在且 VM 未运行，则跳过；无 state 文件时保留代理，等 VM ensure 后自动恢复。
		if !m.daemon.IsRunning(p.VMName) {
			if _, err := m.daemon.GetState(p.VMName); err == nil {
				continue
			}
		}
		want[p.ID] = p
	}

	m.mu.Lock()
	for id, lis := range m.listeners {
		if _, ok := want[id]; !ok {
			_ = lis.Close()
			delete(m.listeners, id)
			delete(m.proxies, id)
		}
	}
	m.mu.Unlock()

	var errs []error
	for id, p := range want {
		if err := m.ensureListener(id, p, nil); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("reconcile: %v", errs)
	}
	return nil
}

func (m *PortProxyManager) ensureListener(id string, p *ProxyState, existing net.Listener) error {
	m.refreshProxyState(p)
	m.mu.Lock()
	m.proxies[id] = p
	if _, ok := m.listeners[id]; ok {
		if existing != nil {
			_ = existing.Close()
		}
		m.mu.Unlock()
		return nil
	}
	hostIP := m.bindAddr
	if hostIP == "" {
		hostIP = p.HostIP
	}
	if hostIP == "" {
		hostIP = "127.0.0.1"
	}
	var lis net.Listener
	if existing != nil {
		if tcpAddr, ok := existing.Addr().(*net.TCPAddr); ok && tcpAddr.Port == p.HostPort {
			lis = existing
		} else {
			_ = existing.Close()
		}
	}
	if lis == nil {
		addr := net.JoinHostPort(hostIP, strconv.Itoa(p.HostPort))
		var err error
		lis, err = net.Listen("tcp", addr)
		if err != nil {
			m.mu.Unlock()
			return fmt.Errorf("listen %s: %w", addr, err)
		}
	}
	m.listeners[id] = lis
	m.mu.Unlock()

	go m.acceptLoop(id, lis, p)
	return nil
}

// refreshProxyState 在重新建立监听前，用当前 VM state 与 host container state 刷新 token/IP。
func (m *PortProxyManager) refreshProxyState(p *ProxyState) {
	if p == nil {
		return
	}
	if vmState, err := m.daemon.GetState(p.VMName); err == nil && vmState != nil {
		p.AgentPort = vmState.AgentPort
		p.AgentToken = vmState.AgentToken
	}
	if c, err := m.store.GetContainer(p.ContainerID); err == nil && c != nil && c.IP != "" {
		p.ContainerIP = c.IP
	}
}

func (m *PortProxyManager) acceptLoop(id string, lis net.Listener, p *ProxyState) {
	for {
		conn, err := lis.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Printf("port proxy accept %s: %v", id, err)
			}
			return
		}
		go func() {
			proxy := m.proxyState(id)
			if proxy == nil {
				_ = conn.Close()
				return
			}
			if err := m.proxyConn(m.ctx, proxy, conn); err != nil {
				log.Printf("port proxy %s: %v", id, err)
			}
		}()
	}
}

func (m *PortProxyManager) proxyState(id string) *ProxyState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.proxies[id]
}

func (m *PortProxyManager) proxyConn(ctx context.Context, p *ProxyState, local net.Conn) error {
	connCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer local.Close()

	var client agentv1.AgentServiceClient
	var stream agentv1.AgentService_OpenTCPProxyClient
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		client, err = m.agentClient(p.AgentPort, p.AgentToken)
		if err != nil {
			return err
		}
		// 10s 内完成 agent 连接与 OpenTCPProxy 建立；先用 Ping 强制 dial，再用 connCtx 创建长连接流。
		setupCtx, setupCancel := context.WithTimeout(m.ctx, 10*time.Second)
		_, pingErr := client.Ping(setupCtx, &agentv1.PingRequest{})
		setupCancel()
		if pingErr != nil {
			m.evictAgentClient(p.AgentPort, p.AgentToken)
			continue
		}
		stream, err = client.OpenTCPProxy(connCtx)
		if err != nil {
			m.evictAgentClient(p.AgentPort, p.AgentToken)
			continue
		}
		connID := randomID()
		if err := stream.Send(&agentv1.TCPProxyFrame{
			Payload: &agentv1.TCPProxyFrame_Start{Start: &agentv1.TCPProxyStart{
				ConnectionId: connID,
				TargetIp:     p.ContainerIP,
				TargetPort:   int32(p.ContainerPort),
				Proto:        "tcp",
			}},
		}); err != nil {
			_ = stream.CloseSend()
			m.evictAgentClient(p.AgentPort, p.AgentToken)
			continue
		}
		break
	}
	if stream == nil {
		if err == nil {
			err = fmt.Errorf("open tcp proxy stream failed")
		}
		return fmt.Errorf("open tcp proxy stream: %w", err)
	}
	defer stream.CloseSend()

	errCh := make(chan error, 2)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, err := local.Read(buf)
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
					errCh <- err
				} else {
					errCh <- nil
				}
				_ = stream.Send(&agentv1.TCPProxyFrame{
					Payload: &agentv1.TCPProxyFrame_Close{Close: &agentv1.TCPProxyClose{WriteClosed: true}},
				})
				_ = stream.CloseSend()
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for {
			frame, err := stream.Recv()
			if err != nil {
				if err != io.EOF {
					errCh <- err
					_ = local.Close() // 致命错误时全关，解除另一个 goroutine 的 local.Read 阻塞
				} else {
					closeLocalWrite(local)
				}
				return
			}
			if data := frame.GetData(); len(data) > 0 {
				if _, err := local.Write(data); err != nil {
					errCh <- err
					_ = local.Close()
					return
				}
			}
			if errText := frame.GetError(); errText != "" {
				errCh <- errors.New(errText)
				_ = local.Close()
				return
			}
			if closeFrame := frame.GetClose(); closeFrame != nil && closeFrame.WriteClosed {
				closeLocalWrite(local)
				errCh <- nil
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-connCtx.Done():
		err = connCtx.Err()
	case err := <-errCh:
		if err == nil || errors.Is(err, net.ErrClosed) {
			cancel()
			_ = local.Close()
			<-done
			return nil
		}
		cancel()
		_ = local.Close()
		<-done
		return err
	case <-done:
		return nil
	}
	_ = local.Close()
	<-done
	return err
}

func (m *PortProxyManager) agentClient(agentPort int, token string) (agentv1.AgentServiceClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if token == "" {
		token = vm.AgentTokenForPort(m.stateDir, agentPort)
	}
	key := fmt.Sprintf("%d:%s", agentPort, token)
	if client := m.clients[key]; client != nil {
		return client, nil
	}
	conn, err := vm.DialGuestAgentWithToken(net.JoinHostPort("127.0.0.1", strconv.Itoa(agentPort)), token)
	if err != nil {
		return nil, err
	}
	m.conns[key] = conn
	client := agentv1.NewAgentServiceClient(conn)
	m.clients[key] = client
	return client, nil
}

// evictAgentClient 关闭并移除指定 agent 端口的缓存 gRPC 连接（OpenTCPProxy 失败时清理旧连接）。
func (m *PortProxyManager) evictAgentClient(agentPort int, token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if token == "" {
		token = vm.AgentTokenForPort(m.stateDir, agentPort)
	}
	key := fmt.Sprintf("%d:%s", agentPort, token)
	if conn := m.conns[key]; conn != nil {
		_ = conn.Close()
	}
	delete(m.conns, key)
	delete(m.clients, key)
}

// EvictAgent 关闭并移除指定 agent 端口的所有缓存 gRPC 连接（VM 停止/重启后旧 token 连接不可用）。
func (m *PortProxyManager) EvictAgent(agentPort int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := strconv.Itoa(agentPort) + ":"
	for key, conn := range m.conns {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if conn != nil {
			_ = conn.Close()
		}
		delete(m.conns, key)
		delete(m.clients, key)
	}
}

// Close closes all listeners and agent connections.
func (m *PortProxyManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancel()
	var firstErr error
	for id, lis := range m.listeners {
		if err := lis.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(m.listeners, id)
	}
	for key, conn := range m.conns {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(m.conns, key)
		delete(m.clients, key)
	}
	m.proxies = make(map[string]*ProxyState)
	return firstErr
}

func closeLocalWrite(conn net.Conn) {
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.CloseWrite()
		return
	}
	_ = conn.Close()
}

func randomID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b[:])
}

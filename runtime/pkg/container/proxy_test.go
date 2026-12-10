package container

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"google.golang.org/grpc"
)

type echoProxyAgent struct {
	agentv1.UnimplementedAgentServiceServer
}

func (s *echoProxyAgent) Ping(ctx context.Context, req *agentv1.PingRequest) (*agentv1.PingResponse, error) {
	return &agentv1.PingResponse{Message: "pong"}, nil
}

func (s *echoProxyAgent) OpenTCPProxy(stream agentv1.AgentService_OpenTCPProxyServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.GetStart() == nil {
		return nil
	}
	for {
		frame, err := stream.Recv()
		if err != nil {
			return nil
		}
		if data := frame.GetData(); len(data) > 0 {
			if err := stream.Send(&agentv1.TCPProxyFrame{
				Payload: &agentv1.TCPProxyFrame_Data{Data: data},
			}); err != nil {
				return err
			}
		}
		if closeFrame := frame.GetClose(); closeFrame != nil {
			return stream.Send(&agentv1.TCPProxyFrame{
				Payload: &agentv1.TCPProxyFrame_Close{Close: &agentv1.TCPProxyClose{WriteClosed: true}},
			})
		}
	}
}

func startTestAgent(t *testing.T) (int, func()) {
	t.Helper()
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, &echoProxyAgent{})
	go srv.Serve(lis)
	port := lis.Addr().(*net.TCPAddr).Port
	return port, func() {
		srv.Stop()
		_ = lis.Close()
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().(*net.TCPAddr).Port
}

func TestPortProxyManagerForwardsConnection(t *testing.T) {
	agentPort, cleanup := startTestAgent(t)
	defer cleanup()

	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hostPort := freePort(t)
	proxy := NewProxyState("test-vm", agentPort, hostPort, "cid", "172.18.0.2", 80, "tcp")
	proxy.HostIP = "127.0.0.1"
	if err := store.SaveProxy(proxy); err != nil {
		t.Fatal(err)
	}

	mgr := NewPortProxyManager(store, "")
	defer mgr.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}

	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := conn.Read(buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("got %q", string(buf))
	}
}

func TestPortProxyManagerSurvivesReconcileContextCancel(t *testing.T) {
	agentPort, cleanup := startTestAgent(t)
	defer cleanup()

	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hostPort := freePort(t)
	proxy := NewProxyState("test-vm", agentPort, hostPort, "cid", "172.18.0.2", 80, "tcp")
	proxy.HostIP = "127.0.0.1"
	if err := store.SaveProxy(proxy); err != nil {
		t.Fatal(err)
	}

	mgr := NewPortProxyManager(store, "")
	defer mgr.Close()
	ctx, cancel := context.WithCancel(context.Background())
	if err := mgr.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()

	conn, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := conn.Read(buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("got %q", string(buf))
	}
}

func TestPortProxyManagerReportsDuplicateHostPort(t *testing.T) {
	agentPort, cleanup := startTestAgent(t)
	defer cleanup()

	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hostPort := freePort(t)
	p1 := NewProxyState("vm-a", agentPort, hostPort, "cid-a", "172.18.0.2", 80, "tcp")
	p1.HostIP = "127.0.0.1"
	p2 := NewProxyState("vm-b", agentPort, hostPort, "cid-b", "172.18.0.3", 80, "tcp")
	p2.HostIP = "127.0.0.1"
	if err := store.SaveProxy(p1); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveProxy(p2); err != nil {
		t.Fatal(err)
	}

	mgr := NewPortProxyManager(store, "")
	defer mgr.Close()
	if err := mgr.Reconcile(context.Background()); err == nil {
		t.Fatal("expected duplicate host port error")
	}
}

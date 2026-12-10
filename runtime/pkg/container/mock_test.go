package container

import (
	"context"
	"net"
	"testing"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"google.golang.org/grpc"
)

// mockAgentServer 用于测试的 mock Agent 服务
type mockAgentServer struct {
	agentv1.UnimplementedAgentServiceServer
	containers map[string]string // id -> status
}

func (s *mockAgentServer) Ping(ctx context.Context, req *agentv1.PingRequest) (*agentv1.PingResponse, error) {
	return &agentv1.PingResponse{Message: "pong"}, nil
}

func (s *mockAgentServer) CreateContainer(ctx context.Context, req *agentv1.CreateContainerRequest) (*agentv1.CreateContainerResponse, error) {
	s.containers[req.Config.Id] = "running"
	return &agentv1.CreateContainerResponse{ContainerId: req.Config.Id}, nil
}

func (s *mockAgentServer) StopContainer(ctx context.Context, req *agentv1.StopContainerRequest) (*agentv1.StopContainerResponse, error) {
	if _, ok := s.containers[req.ContainerId]; !ok {
		return &agentv1.StopContainerResponse{Success: false, Error: "not found"}, nil
	}
	s.containers[req.ContainerId] = "stopped"
	return &agentv1.StopContainerResponse{Success: true}, nil
}

func (s *mockAgentServer) DeleteContainer(ctx context.Context, req *agentv1.DeleteContainerRequest) (*agentv1.DeleteContainerResponse, error) {
	delete(s.containers, req.ContainerId)
	return &agentv1.DeleteContainerResponse{Success: true}, nil
}

func (s *mockAgentServer) ExecCommand(ctx context.Context, req *agentv1.ExecCommandRequest) (*agentv1.ExecCommandResponse, error) {
	return &agentv1.ExecCommandResponse{ExitCode: 0, Stdout: "mock output\n"}, nil
}

// startMockAgent 启动 mock agent 并返回端口
func startMockAgent(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := lis.Addr().(*net.TCPAddr).Port

	srv := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(srv, &mockAgentServer{containers: make(map[string]string)})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return port
}

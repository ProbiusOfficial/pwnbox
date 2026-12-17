package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	agentv1 "pwnbox/runtime/api/agent/v1"
)

type fakePingClient struct {
	agentv1.AgentServiceClient
	pings   int
	failErr error
}

func (f *fakePingClient) Ping(ctx context.Context, in *agentv1.PingRequest, opts ...grpc.CallOption) (*agentv1.PingResponse, error) {
	f.pings++
	if f.failErr != nil {
		return nil, f.failErr
	}
	return &agentv1.PingResponse{Message: "pong"}, nil
}

func TestWaitForAgentPingSoftModeWaitsUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &fakePingClient{failErr: fmt.Errorf("connection refused")}
	attempts := 0
	start := time.Now()
	err := waitForAgentPingWithCallback(ctx, client, 0, "test", nil, func(attempt int, elapsed time.Duration, pingErr error) {
		attempts = attempt
		if elapsed < 0 || pingErr == nil {
			t.Fatalf("bad callback args: elapsed=%v pingErr=%v", elapsed, pingErr)
		}
		// 第一次失败后用户点「停止初始化」：应返回 ctx 取消，而不是 timeout 错误
		cancel()
	})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("soft wait err = %v, want context canceled", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("soft wait did not abort on cancel promptly: %v", time.Since(start))
	}
}

func TestWaitForAgentPingHardTimeoutStillUsedForCLI(t *testing.T) {
	client := &fakePingClient{failErr: fmt.Errorf("connection refused")}
	err := waitForAgentPing(context.Background(), client, time.Nanosecond, "hard", nil)
	if err == nil || !strings.Contains(err.Error(), "timeout waiting for gRPC Ping") {
		t.Fatalf("hard wait err = %v, want timeout", err)
	}
}

func TestWaitForAgentPingExitedVM(t *testing.T) {
	exited := make(chan struct{})
	close(exited)
	client := &fakePingClient{failErr: fmt.Errorf("connection refused")}
	err := waitForAgentPingWithCallback(context.Background(), client, 0, "test", exited, nil)
	if err == nil || !strings.Contains(err.Error(), "VM exited") {
		t.Fatalf("exited wait err = %v, want VM exited", err)
	}
}

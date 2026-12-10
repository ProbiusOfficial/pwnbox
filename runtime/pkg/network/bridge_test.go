package network

import (
	"context"
	"fmt"
	"net"
	"testing"
)

func TestBridgeDriver_CreateNetwork(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	net, err := d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	if err != nil {
		t.Fatalf("failed to create network: %v", err)
	}

	if net.Name != "test-net" {
		t.Errorf("expected name test-net, got %s", net.Name)
	}

	if net.Gateway != "172.18.0.1" {
		t.Errorf("expected gateway 172.18.0.1, got %s", net.Gateway)
	}
}

func TestBridgeDriver_CreateNetworkRejectsUnsafeName(t *testing.T) {
	d := NewBridgeDriver()
	_, err := d.CreateNetwork(context.Background(), "bad;name", "172.18.0.0/16")
	if err == nil {
		t.Fatal("expected unsafe network name to fail")
	}
}

func TestBridgeDriver_CreateDuplicate(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")

	_, err := d.CreateNetwork(ctx, "test-net", "172.19.0.0/16")
	if err == nil {
		t.Error("expected error for duplicate network")
	}
}

func TestBridgeDriver_DeleteNetwork(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")

	err := d.DeleteNetwork(ctx, "test-net")
	if err != nil {
		t.Fatalf("failed to delete: %v", err)
	}

	_, err = d.GetNetwork("test-net")
	if err == nil {
		t.Error("network should be deleted")
	}
}

func TestBridgeDriver_DeleteWithEndpoints(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	d.ConnectContainer(ctx, "test-net", "container-1")

	err := d.DeleteNetwork(ctx, "test-net")
	if err == nil {
		t.Error("expected error when deleting network with endpoints")
	}
}

func TestBridgeDriver_ConnectContainer(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")

	ep, err := d.ConnectContainer(ctx, "test-net", "container-1")
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}

	if ep.IP.String() != "172.18.0.2" {
		t.Errorf("expected IP 172.18.0.2, got %s", ep.IP)
	}

	if ep.ContainerID != "container-1" {
		t.Errorf("expected container-1, got %s", ep.ContainerID)
	}

	if ep.MAC == "" {
		t.Error("MAC should not be empty")
	}
}

func TestBridgeDriver_ConnectDuplicate(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	d.ConnectContainer(ctx, "test-net", "container-1")

	_, err := d.ConnectContainer(ctx, "test-net", "container-1")
	if err == nil {
		t.Error("expected error for duplicate connection")
	}
}

func TestBridgeDriver_DisconnectContainer(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	d.ConnectContainer(ctx, "test-net", "container-1")

	err := d.DisconnectContainer(ctx, "test-net", "container-1")
	if err != nil {
		t.Fatalf("failed to disconnect: %v", err)
	}
}

func TestBridgeDriver_MultipleContainers(t *testing.T) {
	d := NewBridgeDriver()
	ctx := context.Background()

	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")

	ep1, _ := d.ConnectContainer(ctx, "test-net", "c1")
	ep2, _ := d.ConnectContainer(ctx, "test-net", "c2")
	ep3, _ := d.ConnectContainer(ctx, "test-net", "c3")

	// 验证 IP 不同
	ips := map[string]bool{
		ep1.IP.String(): true,
		ep2.IP.String(): true,
		ep3.IP.String(): true,
	}

	if len(ips) != 3 {
		t.Error("each container should have a unique IP")
	}
}

func TestManager_CreateAndListNetworks(t *testing.T) {
	mgr := NewManager()
	ctx := context.Background()

	err := mgr.CreateNetwork(ctx, "net1", "172.18.0.0/16")
	if err != nil {
		t.Fatalf("failed to create: %v", err)
	}

	err = mgr.CreateNetwork(ctx, "net2", "172.19.0.0/16")
	if err != nil {
		t.Fatalf("failed to create: %v", err)
	}

	list := mgr.ListNetworks(ctx)
	if len(list) != 2 {
		t.Errorf("expected 2 networks, got %d", len(list))
	}
}

func TestManager_GetNetwork(t *testing.T) {
	mgr := NewManager()
	ctx := context.Background()

	mgr.CreateNetwork(ctx, "test-net", "172.18.0.0/16")

	info, err := mgr.GetNetwork(ctx, "test-net")
	if err != nil {
		t.Fatalf("failed to get: %v", err)
	}

	if info.Driver != "bridge" {
		t.Errorf("expected driver bridge, got %s", info.Driver)
	}
}

func TestManager_DefaultSubnet(t *testing.T) {
	mgr := NewManager()
	ctx := context.Background()

	err := mgr.CreateNetwork(ctx, "test-net", "")
	if err != nil {
		t.Fatalf("failed to create with default subnet: %v", err)
	}

	info, _ := mgr.GetNetwork(ctx, "test-net")
	if info.Subnet != "172.18.0.0/16" {
		t.Errorf("expected default subnet 172.18.0.0/16, got %s", info.Subnet)
	}
}

func TestGenerateMAC(t *testing.T) {
	tests := []struct {
		ip       string
		expected string
	}{
		{"172.17.0.2", "02:42:ac:11:00:02"},
		{"10.0.0.1", "02:42:0a:00:00:01"},
	}

	for _, tt := range tests {
		ip := net.ParseIP(tt.ip)
		mac := generateMAC(ip)
		if mac != tt.expected {
			t.Errorf("for IP %s: expected MAC %s, got %s", tt.ip, tt.expected, mac)
		}
	}
}

func TestBridgeDriver_CommandsExecuted(t *testing.T) {
	executor := &NoopExecutor{}
	d := NewBridgeDriverWithExecutor(executor)
	ctx := context.Background()

	// 创建网络应该执行 5 条命令
	d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	if len(executor.Executed) != 1 {
		t.Fatalf("expected 1 batch, got %d", len(executor.Executed))
	}
	if len(executor.Executed[0]) != 5 {
		t.Errorf("expected 5 commands for create, got %d", len(executor.Executed[0]))
	}

	// 连接容器应该执行 3 条命令（创建 veth pair + master + up，IP/路由由 guest-agent 配置）
	d.ConnectContainer(ctx, "test-net", "container-1")
	if len(executor.Executed) != 2 {
		t.Fatalf("expected 2 batches, got %d", len(executor.Executed))
	}
	if len(executor.Executed[1]) != 3 {
		t.Errorf("expected 3 commands for connect, got %d", len(executor.Executed[1]))
	}

	// 断开容器应该执行 1 条命令
	d.DisconnectContainer(ctx, "test-net", "container-1")
	if len(executor.Executed[2]) != 1 {
		t.Errorf("expected 1 command for disconnect, got %d", len(executor.Executed[2]))
	}

	// 删除网络应该执行 3 条命令
	d.DeleteNetwork(ctx, "test-net")
	if len(executor.Executed[3]) != 3 {
		t.Errorf("expected 3 commands for delete, got %d", len(executor.Executed[3]))
	}
}

func TestBridgeDriver_ExecutorError(t *testing.T) {
	executor := &failingExecutor{}
	d := NewBridgeDriverWithExecutor(executor)
	ctx := context.Background()

	_, err := d.CreateNetwork(ctx, "test-net", "172.18.0.0/16")
	if err == nil {
		t.Error("expected error when executor fails")
	}
}

type failingExecutor struct{}

func (e *failingExecutor) Execute(ctx context.Context, commands []string) error {
	return fmt.Errorf("execution failed")
}

package main

import (
	"context"
	"testing"
)

func TestNetworkConfigurator_CreateBridge_InvalidSubnet(t *testing.T) {
	nc := NewNetworkConfigurator()
	ctx := context.Background()

	err := nc.CreateBridge(ctx, "br-test", "invalid", "172.18.0.1")
	if err == nil {
		t.Error("expected error for invalid subnet")
	}
}

func TestNetworkConfigurator_RunCommands_EmptyList(t *testing.T) {
	ctx := context.Background()
	// 空命令列表应该成功
	err := runCommands(ctx, []commandSpec{})
	if err != nil {
		t.Errorf("empty commands should succeed: %v", err)
	}
}

func TestNetworkConfigurator_RunCommands_SimpleCommand(t *testing.T) {
	ctx := context.Background()
	// echo 在所有平台都能执行
	err := runCommands(ctx, []commandSpec{{name: "echo", args: []string{"test"}}})
	if err != nil {
		t.Errorf("echo should succeed: %v", err)
	}
}

func TestNetworkConfigurator_RunCommands_FailingCommand(t *testing.T) {
	ctx := context.Background()
	err := runCommands(ctx, []commandSpec{{name: "false"}})
	if err == nil {
		t.Error("expected error for failing command")
	}
}

func TestNetworkConfigurator_RunCommands_StopsOnFirstFailure(t *testing.T) {
	ctx := context.Background()
	// 第一个命令失败，第二个不应该执行
	err := runCommands(ctx, []commandSpec{{name: "false"}, {name: "echo", args: []string{"should-not-run"}}})
	if err == nil {
		t.Error("expected error on first failure")
	}
}

func TestNetworkConfigurator_RejectsUnsafeInterfaceName(t *testing.T) {
	nc := NewNetworkConfigurator()
	err := nc.DisconnectContainer(context.Background(), "veth0;reboot")
	if err == nil {
		t.Error("expected error for unsafe interface name")
	}
}

func TestNetworkConfigurator_RejectsUnsafeIP(t *testing.T) {
	nc := NewNetworkConfigurator()
	err := nc.BlockInternetAccess(context.Background(), "10.0.0.2;reboot")
	if err == nil {
		t.Error("expected error for unsafe ip")
	}
}

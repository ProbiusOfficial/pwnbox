package network

import (
	"net"
	"testing"
)

func TestNewIPAM(t *testing.T) {
	ipam, err := NewIPAM("172.17.0.0/16")
	if err != nil {
		t.Fatalf("failed to create IPAM: %v", err)
	}

	gw := ipam.Gateway()
	if gw.String() != "172.17.0.1" {
		t.Errorf("expected gateway 172.17.0.1, got %s", gw)
	}
}

func TestNewIPAM_InvalidCIDR(t *testing.T) {
	_, err := NewIPAM("invalid")
	if err == nil {
		t.Error("expected error for invalid CIDR")
	}
}

func TestIPAM_Allocate(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	// 分配第一个 IP（网关是 .1，所以第一个分配的应该是 .2）
	ip, err := ipam.Allocate()
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}

	if ip.String() != "172.17.0.2" {
		t.Errorf("expected 172.17.0.2, got %s", ip)
	}

	// 分配第二个
	ip2, err := ipam.Allocate()
	if err != nil {
		t.Fatalf("failed to allocate: %v", err)
	}

	if ip2.String() != "172.17.0.3" {
		t.Errorf("expected 172.17.0.3, got %s", ip2)
	}
}

func TestIPAM_AllocateSpecific(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	ip := net.ParseIP("172.17.0.100")
	err := ipam.AllocateSpecific(ip)
	if err != nil {
		t.Fatalf("failed to allocate specific: %v", err)
	}

	// 再次分配同一个 IP 应该失败
	err = ipam.AllocateSpecific(ip)
	if err == nil {
		t.Error("expected error for duplicate allocation")
	}
}

func TestIPAM_AllocateSpecific_OutOfSubnet(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	ip := net.ParseIP("10.0.0.1")
	err := ipam.AllocateSpecific(ip)
	if err == nil {
		t.Error("expected error for out-of-subnet IP")
	}
}

func TestIPAM_AllocateSpecific_BroadcastRejected(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	err := ipam.AllocateSpecific(net.ParseIP("172.17.0.255"))
	if err == nil {
		t.Fatal("expected error for broadcast address")
	}
}

func TestIPAM_Release(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	// 分配
	ip, _ := ipam.Allocate()

	// 释放
	err := ipam.Release(ip)
	if err != nil {
		t.Fatalf("failed to release: %v", err)
	}

	// 验证已释放
	if ipam.IsAllocated(ip) {
		t.Error("IP should not be allocated after release")
	}
}

func TestIPAM_ReleaseGateway(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	err := ipam.Release(ipam.Gateway())
	if err == nil {
		t.Error("expected error when releasing gateway")
	}
}

func TestIPAM_ReleaseUnallocated(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	ip := net.ParseIP("172.17.0.50")
	err := ipam.Release(ip)
	if err == nil {
		t.Error("expected error when releasing unallocated IP")
	}
}

func TestIPAM_AllocatedCount(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	// 初始只有网关
	if ipam.AllocatedCount() != 1 {
		t.Errorf("expected 1 (gateway), got %d", ipam.AllocatedCount())
	}

	ipam.Allocate()
	if ipam.AllocatedCount() != 2 {
		t.Errorf("expected 2, got %d", ipam.AllocatedCount())
	}
}

func TestIPAM_IsAllocated(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	ip, _ := ipam.Allocate()

	if !ipam.IsAllocated(ip) {
		t.Error("IP should be allocated")
	}

	unallocated := net.ParseIP("172.17.0.200")
	if ipam.IsAllocated(unallocated) {
		t.Error("IP should not be allocated")
	}
}

func TestIPAM_ExhaustSubnet(t *testing.T) {
	// 使用一个很小的子网 /30 (只有 4 个地址: .0 网络, .1 网关, .2 可用, .3 广播)
	ipam, _ := NewIPAM("172.17.0.0/30")

	ip, err := ipam.Allocate()
	if err != nil {
		t.Fatalf("first allocate failed: %v", err)
	}
	if ip.String() != "172.17.0.2" {
		t.Fatalf("first allocated IP = %s, want 172.17.0.2", ip)
	}

	_, err = ipam.Allocate()
	if err == nil {
		t.Error("expected error when subnet exhausted")
	}
}

func TestNewIPAM_NoUsableHosts(t *testing.T) {
	if _, err := NewIPAM("172.17.0.0/31"); err == nil {
		t.Fatal("expected /31 to be rejected")
	}
}

func TestIPAM_AllocateAndReleaseCycle(t *testing.T) {
	ipam, _ := NewIPAM("172.17.0.0/24")

	// 分配
	ip, _ := ipam.Allocate()

	// 释放
	ipam.Release(ip)

	// 重新分配（应该得到同一个 IP）
	ip2, _ := ipam.Allocate()

	if ip.String() != ip2.String() {
		t.Errorf("expected same IP after release, got %s and %s", ip, ip2)
	}
}

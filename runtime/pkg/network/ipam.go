package network

import (
	"fmt"
	"net"
	"sync"
)

// IPAM IP 地址管理器
type IPAM struct {
	subnet    *net.IPNet
	gateway   net.IP
	broadcast net.IP
	allocated map[string]bool // IP -> 是否已分配
	mu        sync.Mutex
}

// NewIPAM 创建 IPAM
func NewIPAM(cidr string) (*IPAM, error) {
	ip, subnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("invalid CIDR: %w", err)
	}

	// 网关使用子网的第一个可用 IP
	networkIP := ip.Mask(subnet.Mask)
	gateway := nextIP(networkIP)
	broadcast := broadcastIP(subnet)
	if !subnet.Contains(gateway) || gateway.Equal(broadcast) {
		return nil, fmt.Errorf("CIDR %s has no usable host addresses", cidr)
	}

	return &IPAM{
		subnet:    subnet,
		gateway:   gateway,
		broadcast: broadcast,
		allocated: map[string]bool{gateway.String(): true},
	}, nil
}

// Allocate 分配一个 IP 地址
func (i *IPAM) Allocate() (net.IP, error) {
	i.mu.Lock()
	defer i.mu.Unlock()

	// 遍历子网中的所有 IP，找到第一个未分配的
	ip := cloneIP(i.subnet.IP)

	for ip = nextIP(ip); i.subnet.Contains(ip); ip = nextIP(ip) {
		if !i.isUsableHost(ip) {
			continue
		}
		if !i.allocated[ip.String()] {
			i.allocated[ip.String()] = true
			return cloneIP(ip), nil
		}
	}

	return nil, fmt.Errorf("no available IP addresses in subnet %s", i.subnet.String())
}

// AllocateSpecific 分配指定的 IP 地址
func (i *IPAM) AllocateSpecific(ip net.IP) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if !i.subnet.Contains(ip) {
		return fmt.Errorf("IP %s is not in subnet %s", ip, i.subnet.String())
	}
	if !i.isUsableHost(ip) {
		return fmt.Errorf("IP %s is not a usable host address in subnet %s", ip, i.subnet.String())
	}

	if i.allocated[ip.String()] {
		return fmt.Errorf("IP %s is already allocated", ip)
	}

	i.allocated[ip.String()] = true
	return nil
}

// Release 释放 IP 地址
func (i *IPAM) Release(ip net.IP) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	key := ip.String()

	if !i.allocated[key] {
		return fmt.Errorf("IP %s is not allocated", ip)
	}

	if ip.Equal(i.gateway) {
		return fmt.Errorf("cannot release gateway IP %s", ip)
	}

	delete(i.allocated, key)
	return nil
}

// Gateway 返回网关 IP
func (i *IPAM) Gateway() net.IP {
	return cloneIP(i.gateway)
}

// Subnet 返回子网
func (i *IPAM) Subnet() *net.IPNet {
	return i.subnet
}

// AllocatedCount 返回已分配的 IP 数量
func (i *IPAM) AllocatedCount() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return len(i.allocated)
}

// IsAllocated 检查 IP 是否已分配
func (i *IPAM) IsAllocated(ip net.IP) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.allocated[ip.String()]
}

// nextIP 返回下一个 IP 地址
func nextIP(ip net.IP) net.IP {
	next := cloneIP(ip)
	for j := len(next) - 1; j >= 0; j-- {
		next[j]++
		if next[j] > 0 {
			break
		}
	}
	return next
}

func (i *IPAM) isUsableHost(ip net.IP) bool {
	return i.subnet.Contains(ip) && !ip.Equal(i.subnet.IP) && !ip.Equal(i.broadcast)
}

func broadcastIP(subnet *net.IPNet) net.IP {
	ip := cloneIP(subnet.IP)
	for n := range ip {
		ip[n] |= ^subnet.Mask[n]
	}
	return ip
}

// cloneIP 克隆 IP 地址
func cloneIP(ip net.IP) net.IP {
	dup := make(net.IP, len(ip))
	copy(dup, ip)
	return dup
}

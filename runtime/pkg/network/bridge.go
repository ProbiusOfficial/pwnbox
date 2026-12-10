package network

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"regexp"
	"strings"
)

var networkNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// ValidateName rejects network names that cannot be safely used as Linux
// identifiers or command arguments inside the guest.
func ValidateName(name string) error {
	if !networkNamePattern.MatchString(name) {
		return fmt.Errorf("invalid network name %q: use 1-63 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	return nil
}

// BridgeInterfaceName returns the guest bridge interface name (max 15 chars for Linux).
func BridgeInterfaceName(netName string) string {
	bridgeName := fmt.Sprintf("br-%s", netName)
	if len(bridgeName) > 15 {
		bridgeName = bridgeName[:15]
	}
	return bridgeName
}

// RestoredEndpoint is persisted container networking state used to rebuild the in-memory bridge driver.
type RestoredEndpoint struct {
	ContainerID string
	IP          string
	VethHost    string
}

// CommandExecutor 命令执行器接口
// 真实环境通过 gRPC 在 Guest VM 内执行，测试时使用 mock
type CommandExecutor interface {
	Execute(ctx context.Context, commands []string) error
}

// NoopExecutor 空操作执行器（用于纯逻辑测试或 Host 端模拟）
type NoopExecutor struct {
	Executed [][]string // 记录执行过的命令，便于测试验证
}

func (e *NoopExecutor) Execute(ctx context.Context, commands []string) error {
	e.Executed = append(e.Executed, commands)
	return nil
}

// BridgeNetwork 虚拟网桥网络
type BridgeNetwork struct {
	Name       string
	BridgeName string
	Subnet     string
	Gateway    string
	ipam       *IPAM
	endpoints  map[string]*Endpoint // containerID -> endpoint
}

// Endpoint 网络端点（容器的网络连接）
type Endpoint struct {
	ContainerID string
	IP          net.IP
	MAC         string
	VethHost    string // Host 端 veth 名称
	VethGuest   string // Guest 端 veth 名称
}

// BridgeDriver Bridge 网络驱动
type BridgeDriver struct {
	networks map[string]*BridgeNetwork
	executor CommandExecutor
}

// NewBridgeDriver 创建 Bridge 驱动
func NewBridgeDriver() *BridgeDriver {
	return &BridgeDriver{
		networks: make(map[string]*BridgeNetwork),
		executor: &NoopExecutor{},
	}
}

// NewBridgeDriverWithExecutor 使用指定执行器创建 Bridge 驱动
func NewBridgeDriverWithExecutor(executor CommandExecutor) *BridgeDriver {
	return &BridgeDriver{
		networks: make(map[string]*BridgeNetwork),
		executor: executor,
	}
}

// CreateNetwork 创建 Bridge 网络
func (d *BridgeDriver) CreateNetwork(ctx context.Context, name, subnet string) (*BridgeNetwork, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if _, exists := d.networks[name]; exists {
		return nil, fmt.Errorf("network %s already exists", name)
	}

	ipam, err := NewIPAM(subnet)
	if err != nil {
		return nil, fmt.Errorf("failed to create IPAM: %w", err)
	}

	bridgeName := BridgeInterfaceName(name)

	network := &BridgeNetwork{
		Name:       name,
		BridgeName: bridgeName,
		Subnet:     subnet,
		Gateway:    ipam.Gateway().String(),
		ipam:       ipam,
		endpoints:  make(map[string]*Endpoint),
	}

	// 解析子网掩码
	mask := "24"
	if parts := strings.Split(subnet, "/"); len(parts) == 2 {
		mask = parts[1]
	}

	// 在 Guest VM 内创建网桥
	commands := []string{
		fmt.Sprintf("ip link add %s type bridge", bridgeName),
		fmt.Sprintf("ip addr add %s/%s dev %s", network.Gateway, mask, bridgeName),
		fmt.Sprintf("ip link set %s up", bridgeName),
		"echo 1 > /proc/sys/net/ipv4/ip_forward",
		fmt.Sprintf("iptables -t nat -A POSTROUTING -s %s -j MASQUERADE", subnet),
	}

	if err := d.executor.Execute(ctx, commands); err != nil {
		return nil, fmt.Errorf("failed to create bridge: %w", err)
	}

	d.networks[name] = network
	return network, nil
}

// DeleteNetwork 删除 Bridge 网络
func (d *BridgeDriver) DeleteNetwork(ctx context.Context, name string) error {
	network, exists := d.networks[name]
	if !exists {
		return fmt.Errorf("network %s not found", name)
	}

	if len(network.endpoints) > 0 {
		return fmt.Errorf("network %s has active endpoints, disconnect containers first", name)
	}

	// 在 Guest VM 内删除网桥
	commands := []string{
		fmt.Sprintf("iptables -t nat -D POSTROUTING -s %s -j MASQUERADE || true", network.Subnet),
		fmt.Sprintf("ip link set %s down || true", network.BridgeName),
		fmt.Sprintf("ip link del %s || true", network.BridgeName),
	}

	if err := d.executor.Execute(ctx, commands); err != nil {
		return fmt.Errorf("failed to delete bridge: %w", err)
	}

	delete(d.networks, name)
	return nil
}

// GetNetwork 获取网络
func (d *BridgeDriver) GetNetwork(name string) (*BridgeNetwork, error) {
	network, exists := d.networks[name]
	if !exists {
		return nil, fmt.Errorf("network %s not found", name)
	}
	return network, nil
}

// RestoreNetwork rebuilds in-memory bridge state from disk (no shell commands; bridge must already exist in the guest).
func (d *BridgeDriver) RestoreNetwork(name, subnet string, eps []RestoredEndpoint) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if _, exists := d.networks[name]; exists {
		return nil
	}
	ipam, err := NewIPAM(subnet)
	if err != nil {
		return fmt.Errorf("restore IPAM: %w", err)
	}
	bridgeName := BridgeInterfaceName(name)
	network := &BridgeNetwork{
		Name:       name,
		BridgeName: bridgeName,
		Subnet:     subnet,
		Gateway:    ipam.Gateway().String(),
		ipam:       ipam,
		endpoints:  make(map[string]*Endpoint),
	}
	for _, e := range eps {
		ip := net.ParseIP(e.IP)
		if ip == nil {
			continue
		}
		if err := ipam.AllocateSpecific(ip); err != nil {
			log.Printf("network restore: skip IP %s: %v", e.IP, err)
			continue
		}
		network.endpoints[e.ContainerID] = &Endpoint{
			ContainerID: e.ContainerID,
			IP:          ip,
			VethHost:    e.VethHost,
			VethGuest:   "eth0",
			MAC:         generateMAC(ip),
		}
	}
	d.networks[name] = network
	return nil
}

// ListNetworks 列出所有网络
func (d *BridgeDriver) ListNetworks() []*BridgeNetwork {
	networks := make([]*BridgeNetwork, 0, len(d.networks))
	for _, n := range d.networks {
		networks = append(networks, n)
	}
	return networks
}

// ConnectContainer 连接容器到网络
func (d *BridgeDriver) ConnectContainer(ctx context.Context, networkName, containerID string) (*Endpoint, error) {
	network, exists := d.networks[networkName]
	if !exists {
		return nil, fmt.Errorf("network %s not found", networkName)
	}

	if _, exists := network.endpoints[containerID]; exists {
		return nil, fmt.Errorf("container %s already connected to network %s", containerID, networkName)
	}

	// 分配 IP
	ip, err := network.ipam.Allocate()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate IP: %w", err)
	}

	if strings.TrimSpace(containerID) == "" {
		network.ipam.Release(ip)
		return nil, fmt.Errorf("container ID is required")
	}

	vethHost := vethName(containerID)
	vethGuest := vethHost + "p"

	// 生成 MAC 地址
	mac := generateMAC(ip)

	endpoint := &Endpoint{
		ContainerID: containerID,
		IP:          ip,
		MAC:         mac,
		VethHost:    vethHost,
		VethGuest:   vethGuest,
	}

	// 在 Guest VM 内创建 veth pair（IP/路由配置由 guest-agent 在容器网络命名空间内完成）
	commands := []string{
		fmt.Sprintf("ip link add %s type veth peer name %s", vethHost, vethGuest),
		fmt.Sprintf("ip link set %s master %s", vethHost, network.BridgeName),
		fmt.Sprintf("ip link set %s up", vethHost),
	}

	if err := d.executor.Execute(ctx, commands); err != nil {
		network.ipam.Release(ip)
		return nil, fmt.Errorf("failed to configure veth: %w", err)
	}

	network.endpoints[containerID] = endpoint
	return endpoint, nil
}

// DisconnectContainer 断开容器与网络的连接
func (d *BridgeDriver) DisconnectContainer(ctx context.Context, networkName, containerID string) error {
	network, exists := d.networks[networkName]
	if !exists {
		return fmt.Errorf("network %s not found", networkName)
	}

	endpoint, exists := network.endpoints[containerID]
	if !exists {
		return fmt.Errorf("container %s not connected to network %s", containerID, networkName)
	}

	// 在 Guest VM 内删除 veth pair
	commands := []string{
		fmt.Sprintf("ip link del %s", endpoint.VethHost),
	}

	if err := d.executor.Execute(ctx, commands); err != nil {
		return fmt.Errorf("failed to delete veth: %w", err)
	}

	// 释放 IP。只有在 veth 删除成功后才回收，避免删除失败时地址被重复分配。
	if err := network.ipam.Release(endpoint.IP); err != nil {
		return fmt.Errorf("failed to release IP: %w", err)
	}

	delete(network.endpoints, containerID)
	return nil
}

// generateMAC 根据 IP 生成 MAC 地址
func generateMAC(ip net.IP) string {
	ip4 := ip.To4()
	if ip4 == nil {
		return "02:42:00:00:00:00"
	}
	return fmt.Sprintf("02:42:%02x:%02x:%02x:%02x", ip4[0], ip4[1], ip4[2], ip4[3])
}

func vethName(containerID string) string {
	sum := sha256.Sum256([]byte(containerID))
	return "veth" + hex.EncodeToString(sum[:])[:8]
}

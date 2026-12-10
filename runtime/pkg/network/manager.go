package network

import (
	"context"
	"fmt"
	"sync"
)

// NetworkInfo 网络信息
type NetworkInfo struct {
	Name    string
	Driver  string
	Subnet  string
	Gateway string
}

// Manager 网络管理器
type Manager struct {
	bridge *BridgeDriver
	mu     sync.RWMutex
}

// NewManager 创建网络管理器
func NewManager() *Manager {
	return &Manager{
		bridge: NewBridgeDriver(),
	}
}

// NewManagerWithExecutor creates a manager whose bridge driver runs commands via the given executor (e.g. guest gRPC).
func NewManagerWithExecutor(ex CommandExecutor) *Manager {
	return &Manager{
		bridge: NewBridgeDriverWithExecutor(ex),
	}
}

// RestoreBridge rebuilds in-memory bridge state (see BridgeDriver.RestoreNetwork).
func (m *Manager) RestoreBridge(name, subnet string, eps []RestoredEndpoint) error {
	return m.bridge.RestoreNetwork(name, subnet, eps)
}

// CreateNetwork 创建网络
func (m *Manager) CreateNetwork(ctx context.Context, name, subnet string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if subnet == "" {
		subnet = "172.18.0.0/16"
	}

	_, err := m.bridge.CreateNetwork(ctx, name, subnet)
	if err != nil {
		return fmt.Errorf("failed to create network: %w", err)
	}

	return nil
}

// DeleteNetwork 删除网络
func (m *Manager) DeleteNetwork(ctx context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bridge.DeleteNetwork(ctx, name)
}

// ListNetworks 列出所有网络
func (m *Manager) ListNetworks(ctx context.Context) []*NetworkInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	networks := m.bridge.ListNetworks()
	infos := make([]*NetworkInfo, 0, len(networks))

	for _, n := range networks {
		infos = append(infos, &NetworkInfo{
			Name:    n.Name,
			Driver:  "bridge",
			Subnet:  n.Subnet,
			Gateway: n.Gateway,
		})
	}

	return infos
}

// ConnectContainer 连接容器到网络
func (m *Manager) ConnectContainer(ctx context.Context, networkName, containerID string) (*Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bridge.ConnectContainer(ctx, networkName, containerID)
}

// DisconnectContainer 断开容器与网络的连接
func (m *Manager) DisconnectContainer(ctx context.Context, networkName, containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.bridge.DisconnectContainer(ctx, networkName, containerID)
}

// GetNetwork 获取网络信息
func (m *Manager) GetNetwork(ctx context.Context, name string) (*NetworkInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	n, err := m.bridge.GetNetwork(name)
	if err != nil {
		return nil, err
	}

	return &NetworkInfo{
		Name:    n.Name,
		Driver:  "bridge",
		Subnet:  n.Subnet,
		Gateway: n.Gateway,
	}, nil
}

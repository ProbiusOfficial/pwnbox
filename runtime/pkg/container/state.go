package container

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	gbconfig "pwnbox/runtime/pkg/config"
)

var stateKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// StateStore 容器状态持久化存储
type StateStore struct {
	root string
	mu   sync.RWMutex
}

// PersistedState 持久化的容器状态
type PersistedState struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Image           string    `json:"image"`
	Command         []string  `json:"command,omitempty"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
	Network         string    `json:"network,omitempty"`
	IP              string    `json:"ip,omitempty"`
	NetworkVethHost string    `json:"network_veth_host,omitempty"`
	VMName          string    `json:"vm_name,omitempty"`
	AgentPort       int       `json:"agent_port,omitempty"`
	AgentToken      string    `json:"agent_token,omitempty"`
	Arch            string    `json:"arch,omitempty"`
	RestartPolicy   string    `json:"restart_policy,omitempty"` // "no", "on-failure", "always"
	PortPublish     []string  `json:"port_publish,omitempty"`   // e.g. "8080:80"
	Internet        bool      `json:"internet,omitempty"`
}

// NewStateStore 创建状态存储
func NewStateStore(root string) (*StateStore, error) {
	if root == "" {
		root = filepath.Join(gbconfig.BaseDir(), "state")
	}

	dirs := []string{
		root,
		filepath.Join(root, "containers"),
		filepath.Join(root, "networks"),
		filepath.Join(root, "proxies"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0700); err != nil {
			return nil, err
		}
		_ = os.Chmod(d, 0700)
	}

	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &StateStore{root: absRoot}, nil
}

func validateStateKey(kind, key string) error {
	if !stateKeyPattern.MatchString(key) || key == "." || key == ".." {
		return fmt.Errorf("invalid %s %q", kind, key)
	}
	return nil
}

func (s *StateStore) statePath(kind, key string) (string, error) {
	if err := validateStateKey(kind, key); err != nil {
		return "", err
	}
	dir := filepath.Join(s.root, kind)
	p := filepath.Join(dir, key+".json")
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if abs != absDir && !strings.HasPrefix(abs, absDir+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid %s path %q", kind, key)
	}
	return abs, nil
}

func writePrivateFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

// SaveContainer 保存容器状态
func (s *StateStore) SaveContainer(state *PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.statePath("containers", state.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	return writePrivateFile(path, data)
}

// GetContainer 获取容器状态
func (s *StateStore) GetContainer(id string) (*PersistedState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// 先尝试精确匹配
	path, keyErr := s.statePath("containers", id)
	if keyErr == nil {
		data, err := os.ReadFile(path)
		if err == nil {
			var state PersistedState
			if err := json.Unmarshal(data, &state); err != nil {
				return nil, err
			}
			return &state, nil
		}
	} else if len(id) < 2 {
		return nil, keyErr
	}

	// 尝试前缀匹配（短 ID）
	if !stateKeyPattern.MatchString(id) || len(id) < 2 {
		return nil, fmt.Errorf("container %s not found", id)
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "containers"))
	if err != nil {
		return nil, fmt.Errorf("container %s not found", id)
	}

	var matches []*PersistedState
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		nameNoExt := strings.TrimSuffix(name, ".json")
		if len(id) >= 2 && len(nameNoExt) >= len(id) && nameNoExt[:len(id)] == id && nameNoExt != id {
			data, err := os.ReadFile(filepath.Join(s.root, "containers", name))
			if err != nil {
				continue
			}
			var state PersistedState
			if err := json.Unmarshal(data, &state); err != nil {
				continue
			}
			matches = append(matches, &state)
		}
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("container %s is ambiguous (%d matches)", id, len(matches))
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	return nil, fmt.Errorf("container %s not found", id)
}

// ListContainers 列出所有容器
func (s *StateStore) ListContainers() ([]*PersistedState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir := filepath.Join(s.root, "containers")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}

	var states []*PersistedState
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var state PersistedState
		if err := json.Unmarshal(data, &state); err != nil {
			continue
		}
		states = append(states, &state)
	}

	return states, nil
}

// DeleteContainer 删除容器状态
func (s *StateStore) DeleteContainer(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.statePath("containers", id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// NetworkState 网络持久化状态
type NetworkState struct {
	Name    string `json:"name"`
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway"`
	Driver  string `json:"driver"`
	VMName  string `json:"vm_name,omitempty"`
}

// SaveNetwork 保存网络状态
func (s *StateStore) SaveNetwork(state *NetworkState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.statePath("networks", state.Name)
	if err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	return writePrivateFile(path, data)
}

// GetNetwork 获取网络状态
func (s *StateStore) GetNetwork(name string) (*NetworkState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	path, err := s.statePath("networks", name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("network %s not found", name)
	}

	var state NetworkState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// ListNetworks 列出所有网络
func (s *StateStore) ListNetworks() ([]*NetworkState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir := filepath.Join(s.root, "networks")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}

	var states []*NetworkState
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var state NetworkState
		if err := json.Unmarshal(data, &state); err != nil {
			continue
		}
		states = append(states, &state)
	}

	return states, nil
}

// DeleteNetwork 删除网络状态
func (s *StateStore) DeleteNetwork(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.statePath("networks", name)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ProxyState persists one host-side port proxy mapping.
type ProxyState struct {
	ID            string    `json:"id"`
	VMName        string    `json:"vm_name"`
	AgentPort     int       `json:"agent_port"`
	AgentToken    string    `json:"agent_token,omitempty"`
	HostIP        string    `json:"host_ip,omitempty"`
	HostPort      int       `json:"host_port"`
	ContainerID   string    `json:"container_id"`
	ContainerIP   string    `json:"container_ip"`
	ContainerPort int       `json:"container_port"`
	Proto         string    `json:"proto,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func proxyStateID(vmName string, hostPort int, proto string) string {
	if proto == "" {
		proto = "tcp"
	}
	return fmt.Sprintf("%s-%s-%d", vmName, proto, hostPort)
}

// NewProxyState creates a persisted proxy mapping with the canonical ID.
func NewProxyState(vmName string, agentPort, hostPort int, containerID, containerIP string, containerPort int, proto string) *ProxyState {
	if proto == "" {
		proto = "tcp"
	}
	return &ProxyState{
		ID:            proxyStateID(vmName, hostPort, proto),
		VMName:        vmName,
		AgentPort:     agentPort,
		HostIP:        "127.0.0.1",
		HostPort:      hostPort,
		ContainerID:   containerID,
		ContainerIP:   containerIP,
		ContainerPort: containerPort,
		Proto:         proto,
		CreatedAt:     time.Now(),
	}
}

// SaveProxy saves a host-side proxy mapping.
func (s *StateStore) SaveProxy(state *ProxyState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if state.ID == "" {
		state.ID = proxyStateID(state.VMName, state.HostPort, state.Proto)
	}
	path, err := s.statePath("proxies", state.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writePrivateFile(path, data)
}

// ListProxies lists all persisted proxy mappings.
func (s *StateStore) ListProxies() ([]*ProxyState, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	dir := filepath.Join(s.root, "proxies")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	var states []*ProxyState
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var state ProxyState
		if err := json.Unmarshal(data, &state); err != nil {
			continue
		}
		states = append(states, &state)
	}
	return states, nil
}

// DeleteProxy deletes a proxy mapping by ID.
func (s *StateStore) DeleteProxy(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	path, err := s.statePath("proxies", id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// DeleteProxiesForContainer deletes all proxy mappings for a container.
func (s *StateStore) DeleteProxiesForContainer(containerID string) error {
	proxies, err := s.ListProxies()
	if err != nil {
		return err
	}
	for _, p := range proxies {
		if p.ContainerID == containerID {
			if err := s.DeleteProxy(p.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

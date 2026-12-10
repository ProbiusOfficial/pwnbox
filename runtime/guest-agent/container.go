package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

// ContainerBackend 容器后端接口
type ContainerBackend interface {
	CreateContainer(ctx context.Context, config *agentv1.ContainerConfig) error
	StartTask(ctx context.Context, id string, config *agentv1.ContainerConfig) error
	StopContainer(ctx context.Context, id string, config *agentv1.ContainerConfig, timeout int32) error
	DeleteContainer(ctx context.Context, id string, config *agentv1.ContainerConfig) error
	ListContainers(ctx context.Context) ([]string, error)
	ExecInContainer(ctx context.Context, containerID string, command []string, env map[string]string, workingDir string) (string, string, int, error)
	// HydrateContainers 从后端加载已存在的容器（含 task 状态与配置），用于 guest-agent 重启后恢复内存状态
	HydrateContainers(ctx context.Context) ([]*ContainerInfo, error)
	// GetContainerIP 尝试从运行中的容器网络命名空间发现当前 IPv4；失败时返回空字符串
	GetContainerIP(ctx context.Context, id string, config *agentv1.ContainerConfig) string
}

// ContainerManager 容器管理器（必须有 containerd 后端）
type ContainerManager struct {
	containers        map[string]*ContainerInfo
	backend           ContainerBackend
	mu                sync.RWMutex
	restartListenerMu sync.Mutex
	restartListenerOn bool
}

// ContainerInfo 容器信息
type ContainerInfo struct {
	ID                string
	Name              string
	Image             string
	Status            string
	Config            *agentv1.ContainerConfig
	CreatedAt         time.Time
	StartedAt         time.Time
	userStop          bool   // 用户主动 Stop，忽略 TaskExit 触发的自动重启
	restartInProgress bool   // 自动重启路径中，忽略嵌套 TaskExit
	exitStatus        uint32 // task 上次退出码，hydration 时用于判断 on-failure
}

// NewContainerManager 创建容器管理器
// 检测 containerd，不可用时返回 error
func NewContainerManager() (*ContainerManager, error) {
	socketPath := "/run/containerd/containerd.sock"
	if envSocket := os.Getenv("CONTAINERD_SOCKET"); envSocket != "" {
		socketPath = envSocket
	}

	if _, err := os.Stat(socketPath); err != nil {
		return nil, fmt.Errorf("containerd socket not found at %s — containerd is required", socketPath)
	}

	log.Printf("containerd detected at %s", socketPath)
	m := &ContainerManager{
		containers: make(map[string]*ContainerInfo),
		backend:    NewContainerdBackend(socketPath),
	}
	if err := m.Hydrate(context.Background()); err != nil {
		return nil, fmt.Errorf("hydrate containers failed: %w", err)
	}
	return m, nil
}

// NewContainerManagerWithBackend 使用指定后端创建容器管理器（用于测试）
func NewContainerManagerWithBackend(backend ContainerBackend) *ContainerManager {
	return &ContainerManager{
		containers: make(map[string]*ContainerInfo),
		backend:    backend,
	}
}

// Hydrate 从后端加载已存在的容器到内存，并重新执行 restart policy
func (m *ContainerManager) Hydrate(ctx context.Context) error {
	infos, err := m.backend.HydrateContainers(ctx)
	if err != nil {
		return err
	}

	m.mu.Lock()
	newIDs := make(map[string]bool, len(infos))
	for _, info := range infos {
		if _, exists := m.containers[info.ID]; exists {
			continue
		}
		m.containers[info.ID] = info
		newIDs[info.ID] = true
	}
	hasRestartPolicy := false
	for _, info := range infos {
		if info.Config != nil && (info.Config.RestartPolicy == "always" || info.Config.RestartPolicy == "on-failure") {
			hasRestartPolicy = true
			break
		}
	}
	m.mu.Unlock()

	// 有重启策略的容器需要订阅 /tasks/exit，确保运行中的容器退出后也能被处理
	if _, ok := m.backend.(*ContainerdBackend); ok && hasRestartPolicy {
		m.ensureTaskExitRestartListener()
	}

	// 仅对新加载的容器根据策略重启，避免覆盖已有内存状态
	for _, info := range infos {
		if !newIDs[info.ID] {
			continue
		}
		if info.Status == "running" || info.Config == nil {
			continue
		}
		policy := info.Config.RestartPolicy
		if policy == "always" {
			log.Printf("Hydrate: restart container %s (policy=always)", info.ID)
			if err := m.Start(ctx, info.ID); err != nil {
				log.Printf("Hydrate: failed to restart container %s: %v", info.ID, err)
			}
		} else if policy == "on-failure" && info.Status == "exited" && info.exitStatus != 0 {
			log.Printf("Hydrate: restart container %s (policy=on-failure exit=%d)", info.ID, info.exitStatus)
			if err := m.Start(ctx, info.ID); err != nil {
				log.Printf("Hydrate: failed to restart container %s: %v", info.ID, err)
			}
		}
	}
	return nil
}

// Create 创建容器（仅创建，不启动）
func (m *ContainerManager) Create(ctx context.Context, config *agentv1.ContainerConfig) (string, error) {
	m.mu.Lock()
	if _, exists := m.containers[config.Id]; exists {
		m.mu.Unlock()
		return "", fmt.Errorf("container %s already exists", config.Id)
	}
	container := &ContainerInfo{
		ID:        config.Id,
		Name:      config.Name,
		Image:     config.Image,
		Status:    "creating",
		Config:    config,
		CreatedAt: time.Now(),
	}
	m.containers[config.Id] = container
	m.mu.Unlock()

	log.Printf("Create: backend.CreateContainer id=%s image=%s", config.Id, config.Image)

	if err := m.backend.CreateContainer(ctx, config); err != nil {
		m.mu.Lock()
		delete(m.containers, config.Id)
		m.mu.Unlock()
		return "", fmt.Errorf("create container failed: %w", err)
	}

	m.mu.Lock()
	container.Status = "created"
	m.mu.Unlock()
	return config.Id, nil
}

// CreateAndStart 创建并启动容器（run 命令使用）
func (m *ContainerManager) CreateAndStart(ctx context.Context, config *agentv1.ContainerConfig) (string, error) {
	id, err := m.Create(ctx, config)
	if err != nil {
		return "", err
	}
	if err := m.Start(ctx, id); err != nil {
		return "", err
	}
	return id, nil
}

// Start 启动容器（启动 task）
func (m *ContainerManager) Start(ctx context.Context, containerID string) error {
	m.mu.Lock()
	container, exists := m.containers[containerID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("container %s not found", containerID)
	}
	if container.Status == "running" {
		m.mu.Unlock()
		return nil
	}
	if container.Status == "starting" || container.Status == "stopping" || container.Status == "deleting" {
		status := container.Status
		m.mu.Unlock()
		return fmt.Errorf("container %s is %s", containerID, status)
	}
	container.Status = "starting"
	cfg := container.Config
	m.mu.Unlock()

	if err := m.backend.StartTask(ctx, containerID, cfg); err != nil {
		m.mu.Lock()
		if c := m.containers[containerID]; c != nil && c.Status == "starting" {
			c.Status = "created"
		}
		m.mu.Unlock()
		return fmt.Errorf("start task failed: %w", err)
	}

	m.mu.Lock()
	container = m.containers[containerID]
	if container == nil {
		m.mu.Unlock()
		return fmt.Errorf("container %s not found after start", containerID)
	}
	container.Status = "running"
	container.StartedAt = time.Now()
	cfg = container.Config
	m.mu.Unlock()

	// 重启策略：containerd 用 /tasks/exit 事件；mock 等非 containerd 后端仍轮询
	if cfg != nil {
		policy := cfg.RestartPolicy
		if policy == "always" || policy == "on-failure" {
			if _, ok := m.backend.(*ContainerdBackend); ok {
				m.ensureTaskExitRestartListener()
			} else {
				go m.restartWatcher(cfg)
			}
		}
	}

	return nil
}

// Stop 停止容器
func (m *ContainerManager) Stop(ctx context.Context, containerID string, timeout int32) error {
	m.mu.Lock()
	container, exists := m.containers[containerID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("container %s not found", containerID)
	}

	if container.Status != "running" {
		m.mu.Unlock()
		return fmt.Errorf("container %s is not running", containerID)
	}

	container.userStop = true
	container.Status = "stopping"
	cfg := container.Config
	m.mu.Unlock()

	if err := m.backend.StopContainer(ctx, containerID, cfg, timeout); err != nil {
		m.mu.Lock()
		if c := m.containers[containerID]; c != nil {
			c.userStop = false
			if c.Status == "stopping" {
				c.Status = "running"
			}
		}
		m.mu.Unlock()
		return fmt.Errorf("stop container failed: %w", err)
	}

	m.mu.Lock()
	if c := m.containers[containerID]; c != nil {
		c.Status = "stopped"
		c.userStop = false
	}
	m.mu.Unlock()
	return nil
}

// Delete 删除容器
func (m *ContainerManager) Delete(ctx context.Context, containerID string) error {
	m.mu.Lock()
	container, exists := m.containers[containerID]
	if !exists {
		m.mu.Unlock()
		return fmt.Errorf("container %s not found", containerID)
	}

	if container.Status == "running" {
		m.mu.Unlock()
		return fmt.Errorf("cannot delete running container %s", containerID)
	}
	if container.Status == "deleting" {
		m.mu.Unlock()
		return fmt.Errorf("container %s is deleting", containerID)
	}
	prevStatus := container.Status
	container.Status = "deleting"
	cfg := container.Config
	m.mu.Unlock()

	if err := m.backend.DeleteContainer(ctx, containerID, cfg); err != nil {
		m.mu.Lock()
		if c := m.containers[containerID]; c != nil && c.Status == "deleting" {
			c.Status = prevStatus
		}
		m.mu.Unlock()
		return fmt.Errorf("delete container failed: %w", err)
	}

	m.mu.Lock()
	delete(m.containers, containerID)
	m.mu.Unlock()
	return nil
}

// containerIP 返回应报告给 host 的容器 IPv4：优先从运行中的容器实时发现，
// 失败或停止时回退到持久化配置中的 network_ip。
func (m *ContainerManager) containerIP(ctx context.Context, c *ContainerInfo) string {
	ip := ""
	if c.Config != nil {
		ip = strings.TrimSpace(c.Config.NetworkIp)
	}
	if c.Status != "running" {
		return ip
	}
	if live := m.backend.GetContainerIP(ctx, c.ID, c.Config); live != "" {
		return live
	}
	return ip
}

// List 列出所有容器
func (m *ContainerManager) List(ctx context.Context) ([]*agentv1.Container, error) {
	m.mu.RLock()
	infos := make([]*ContainerInfo, 0, len(m.containers))
	for _, c := range m.containers {
		infos = append(infos, c)
	}
	m.mu.RUnlock()

	containers := make([]*agentv1.Container, 0, len(infos))
	for _, c := range infos {
		containers = append(containers, &agentv1.Container{
			Id:        c.ID,
			Name:      c.Name,
			Image:     c.Image,
			Status:    c.Status,
			CreatedAt: c.CreatedAt.Unix(),
			StartedAt: c.StartedAt.Unix(),
			Ip:        m.containerIP(ctx, c),
		})
	}

	return containers, nil
}

// assertInteractiveRunnable ensures interactive exec is allowed: prefer in-memory state, fall back to containerd
// (in-memory registry can be missing entries even when the task is running).
func (m *ContainerManager) assertInteractiveRunnable(ctx context.Context, id string) error {
	m.mu.RLock()
	c, ok := m.containers[id]
	m.mu.RUnlock()
	if ok && c.Status == "running" {
		return nil
	}
	if cd, isCD := m.backend.(*ContainerdBackend); isCD {
		if err := cd.VerifyRunningTask(ctx, id); err != nil {
			return err
		}
		m.mu.Lock()
		if existing, found := m.containers[id]; found {
			existing.Status = "running"
		} else {
			name := id
			if len(id) > 12 {
				name = id[:12]
			}
			m.containers[id] = &ContainerInfo{
				ID:     id,
				Name:   name,
				Status: "running",
				Config: &agentv1.ContainerConfig{Id: id},
			}
		}
		m.mu.Unlock()
		return nil
	}
	if !ok {
		return fmt.Errorf("container %s not found", id)
	}
	if c.Status != "running" {
		return fmt.Errorf("container %s is not running", id)
	}
	return nil
}

// Get 获取容器信息
func (m *ContainerManager) Get(ctx context.Context, containerID string) (*agentv1.Container, error) {
	m.mu.RLock()
	container, exists := m.containers[containerID]
	m.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("container %s not found", containerID)
	}

	return &agentv1.Container{
		Id:        container.ID,
		Name:      container.Name,
		Image:     container.Image,
		Status:    container.Status,
		CreatedAt: container.CreatedAt.Unix(),
		StartedAt: container.StartedAt.Unix(),
		Ip:        m.containerIP(ctx, container),
	}, nil
}

// Exec 在容器中执行命令（通过 containerd）
func (m *ContainerManager) Exec(ctx context.Context, containerID string, command []string, env map[string]string, workingDir string) (*agentv1.ExecCommandResponse, error) {
	m.mu.RLock()
	container, exists := m.containers[containerID]
	m.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("container %s not found", containerID)
	}

	if container.Status != "running" {
		return nil, fmt.Errorf("container %s is not running", containerID)
	}

	stdout, stderr, exitCode, err := m.backend.ExecInContainer(ctx, containerID, command, env, workingDir)
	if err != nil {
		return nil, fmt.Errorf("exec in container failed: %w", err)
	}

	return &agentv1.ExecCommandResponse{
		ExitCode: int32(exitCode),
		Stdout:   stdout,
		Stderr:   stderr,
	}, nil
}

// Count 返回容器数量
func (m *ContainerManager) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.containers)
}

// restartWatcher 监控容器状态，根据重启策略自动重启（轮询；可后续改为 containerd 事件订阅）。
func (m *ContainerManager) restartWatcher(config *agentv1.ContainerConfig) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		m.mu.RLock()
		container, exists := m.containers[config.Id]
		if !exists {
			m.mu.RUnlock()
			return // 容器已删除
		}
		status := container.Status
		policy := config.RestartPolicy
		m.mu.RUnlock()

		if status == "stopped" || status == "exited" {
			if policy == "always" || (policy == "on-failure" && status == "exited") {
				log.Printf("[restart] restarting container %s (policy=%s)", config.Id, policy)
				ctx := context.Background()
				// 删除旧 task 和容器
				m.backend.StopContainer(ctx, config.Id, config, 10)
				m.backend.DeleteContainer(ctx, config.Id, config)
				// 重新创建
				if err := m.backend.CreateContainer(ctx, config); err != nil {
					log.Printf("[restart] failed to restart container %s: %v", config.Id, err)
					return
				}
				m.mu.Lock()
				if c, ok := m.containers[config.Id]; ok {
					c.Status = "running"
					c.StartedAt = time.Now()
				}
				m.mu.Unlock()
				log.Printf("[restart] container %s restarted", config.Id)
			}
		}
	}
}

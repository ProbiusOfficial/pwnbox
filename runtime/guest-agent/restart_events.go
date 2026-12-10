package main

import (
	"context"
	"log"
	"time"

	apievents "github.com/containerd/containerd/api/events"
	ctrdevents "github.com/containerd/containerd/events"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/typeurl/v2"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

// ensureTaskExitRestartListener starts a subscriber for topic /tasks/exit if not already running.
func (m *ContainerManager) ensureTaskExitRestartListener() {
	m.restartListenerMu.Lock()
	if m.restartListenerOn {
		m.restartListenerMu.Unlock()
		return
	}
	m.restartListenerOn = true
	m.restartListenerMu.Unlock()

	go m.runTaskExitLoopWithReconnect()
}

func (m *ContainerManager) runTaskExitLoopWithReconnect() {
	backoff := time.Second
	for {
		b, ok := m.backend.(*ContainerdBackend)
		if !ok {
			break
		}
		ctx := context.Background()
		client, err := b.connect(ctx)
		if err != nil {
			log.Printf("[restart-events] containerd connect: %v, retrying in %v", err, backoff)
			time.Sleep(backoff)
			if backoff < 30*time.Second {
				backoff = backoff * 2
			}
			continue
		}
		ctx = namespaces.WithNamespace(ctx, containerdNS)
		ch, errs := client.Subscribe(ctx, `topic=="/tasks/exit"`)
		m.runTaskExitLoop(ch, errs)
		log.Printf("[restart-events] subscription ended, reconnecting in %v", backoff)
		time.Sleep(backoff)
		if backoff < 30*time.Second {
			backoff = backoff * 2
		}
	}
	m.restartListenerMu.Lock()
	m.restartListenerOn = false
	m.restartListenerMu.Unlock()
}

func (m *ContainerManager) runTaskExitLoop(ch <-chan *ctrdevents.Envelope, errs <-chan error) {
	for {
		select {
		case env, ok := <-ch:
			if !ok {
				return
			}
			if env != nil {
				m.handleTaskExitEnvelope(env)
			}
		case err, ok := <-errs:
			if !ok {
				return
			}
			if err != nil {
				log.Printf("[restart-events] subscribe ended: %v", err)
			}
			return
		}
	}
}

func (m *ContainerManager) handleTaskExitEnvelope(env *ctrdevents.Envelope) {
	v, err := typeurl.UnmarshalAny(env.Event)
	if err != nil {
		return
	}
	te, ok := v.(*apievents.TaskExit)
	if !ok || te == nil {
		return
	}
	// Exec 子进程的 TaskExit：ID 与 ContainerID 不同，忽略。
	if te.GetID() != te.GetContainerID() || te.GetContainerID() == "" {
		return
	}
	id := te.GetContainerID()

	m.mu.Lock()
	c, exists := m.containers[id]
	if !exists || c == nil || c.Config == nil {
		m.mu.Unlock()
		return
	}
	if c.userStop || c.restartInProgress {
		m.mu.Unlock()
		return
	}
	if c.Status != "running" {
		m.mu.Unlock()
		return
	}
	cfg := c.Config
	policy := cfg.RestartPolicy
	exitCode := te.GetExitStatus()
	m.mu.Unlock()

	if policy != "always" && policy != "on-failure" {
		return
	}
	if policy == "on-failure" && exitCode == 0 {
		m.markExited(id)
		return
	}

	log.Printf("[restart-events] TaskExit id=%s exit=%d policy=%s → restart", shortID(id), exitCode, policy)
	m.performPolicyRestart(context.Background(), cfg, exitCode)
}

func (m *ContainerManager) markExited(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.containers[id]; ok {
		c.Status = "exited"
	}
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// performPolicyRestart recreates task+container like the former restartWatcher.
func (m *ContainerManager) performPolicyRestart(ctx context.Context, config *agentv1.ContainerConfig, exitCode uint32) {
	_ = exitCode

	m.mu.Lock()
	if c := m.containers[config.Id]; c != nil {
		c.restartInProgress = true
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if c := m.containers[config.Id]; c != nil {
			c.restartInProgress = false
		}
		m.mu.Unlock()
	}()

	if err := m.backend.StopContainer(ctx, config.Id, config, 10); err != nil {
		log.Printf("[restart-events] StopContainer %s: %v", config.Id, err)
	}
	if err := m.backend.DeleteContainer(ctx, config.Id, config); err != nil {
		log.Printf("[restart-events] DeleteContainer %s: %v", config.Id, err)
	}
	if err := m.backend.CreateContainer(ctx, config); err != nil {
		log.Printf("[restart-events] CreateContainer %s: %v", config.Id, err)
		return
	}
	if err := m.backend.StartTask(ctx, config.Id, config); err != nil {
		log.Printf("[restart-events] StartTask %s: %v", config.Id, err)
		return
	}
	m.mu.Lock()
	if c, ok := m.containers[config.Id]; ok {
		c.Status = "running"
		c.StartedAt = time.Now()
	}
	m.mu.Unlock()
	log.Printf("[restart-events] container %s restarted", shortID(config.Id))
}

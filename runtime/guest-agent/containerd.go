package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/containerd"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/containers"
	"github.com/containerd/containerd/errdefs"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/leases"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/containerd/remotes/docker"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/protobuf/encoding/protojson"
	agentv1 "pwnbox/runtime/api/agent/v1"
)

const (
	// localRegistryAddr is a placeholder ref host; HTTP is served by hostImagesRegistryTransport (9p).
	localRegistryAddr = "local.host"
	// hostRegistryGateway is the guest-visible address for the host in QEMU user networking (slirp).
	hostRegistryGateway = "10.0.2.2"
	containerdNS        = "default"
	// guest-agent 通过 containerd 标签持久化容器配置，供 hydration 恢复
	labelManaged = "gamebox.cyclens/managed"
	labelConfig  = "gamebox.cyclens/config"
)

// ContainerdBackend uses the containerd Go client (no ctr subprocess for core ops).
type ContainerdBackend struct {
	socketPath string

	mu     sync.Mutex
	client *containerd.Client
	// pullMu 串行化镜像导入：便于在每次导入前清理上次中断遗留的租约/快照，避免并发导入互相清理。
	pullMu sync.Mutex
}

// NewContainerdBackend creates a containerd backend.
func NewContainerdBackend(socketPath string) *ContainerdBackend {
	if socketPath == "" {
		socketPath = "/run/containerd/containerd.sock"
	}
	return &ContainerdBackend{socketPath: socketPath}
}

// SocketPath returns the containerd socket path (used by interactive exec wiring).
func (b *ContainerdBackend) SocketPath() string { return b.socketPath }

func (b *ContainerdBackend) connect(ctx context.Context) (*containerd.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != nil {
		// Health check: if containerd restarted, the cached client is stale.
		if _, err := b.client.Version(ctx); err == nil {
			return b.client, nil
		}
		_ = b.client.Close()
		b.client = nil
	}
	c, err := containerd.New(b.socketPath,
		containerd.WithDefaultNamespace(containerdNS),
		containerd.WithTimeout(2*time.Second),
	)
	if err != nil {
		return nil, err
	}
	b.client = c
	return b.client, nil
}

func withNS(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, containerdNS)
}

// imageExists reports whether the image reference is present in the image store.
func (b *ContainerdBackend) imageExists(ctx context.Context, image string) bool {
	client, err := b.connect(ctx)
	if err != nil {
		return false
	}
	ctx = withNS(ctx)
	_, err = client.GetImage(ctx, image)
	return err == nil
}

// cleanupOrphanLeases 删除中断的镜像导入遗留的 containerd lease，并触发同步 GC。
// containerd 客户端 Pull 会在成功后删除自己的 lease；进程被强杀时 lease 会保留，
// 其引用的未完成 ingest / snapshot / content 会被 GC 视为根而一直占用磁盘。
func cleanupOrphanLeases(ctx context.Context, client *containerd.Client) (int, error) {
	ls := client.LeasesService()
	list, err := ls.List(ctx)
	if err != nil {
		return 0, err
	}
	if len(list) == 0 {
		return 0, nil
	}
	removed := 0
	for _, l := range list {
		if err := ls.Delete(ctx, l); err != nil && !errdefs.IsNotFound(err) {
			return removed, err
		}
		removed++
	}
	// 删除 lease 本身只是解除引用；创建一个临时 lease 再同步删除以触发一次 GC。
	tmp, err := ls.Create(ctx, leases.WithRandomID(), leases.WithExpiration(time.Hour))
	if err == nil {
		_ = ls.Delete(ctx, tmp, leases.SynchronousDelete)
	}
	return removed, nil
}

// PullImage pulls from the 9p-mounted host image store when available; otherwise falls back to
// the host's HTTP registry (10.0.2.2:$HOST_REGISTRY_PORT via slirp).
func (b *ContainerdBackend) PullImage(ctx context.Context, ref string) error {
	// 同一次虚拟机生命周期内的重试也串行化，避免前一次中断残留与并发导入冲突。
	b.pullMu.Lock()
	defer b.pullMu.Unlock()

	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	if removed, err := cleanupOrphanLeases(ctx, client); err != nil {
		log.Printf("[image] 清理上次导入遗留的租约失败：%v", err)
	} else if removed > 0 {
		log.Printf("[image] 已清理上次未完成导入遗留的 %d 个租约并执行 GC", removed)
	}

	localRef := toLocalRegistryRef(ref)
	hostRef := toHostRegistryRef(ref)
	fullRef := normalizeImageRef(ref)
	startedAt := time.Now()
	stats := newImageTransferStats()

	// 镜像导入/解包在 TCG 下可能持续数分钟；每 10s 输出一次心跳，避免长静默让人误以为卡死。
	heartbeatStop := make(chan struct{})
	heartbeatExited := make(chan struct{})
	go func() {
		defer close(heartbeatExited)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatStop:
				return
			case <-ticker.C:
				blobs, total := stats.snapshot()
				log.Printf("[image] 镜像 %s 仍在导入中（已耗时 %.1fs，已读取 %d 个层/blob，合计 %s）",
					ref, time.Since(startedAt).Seconds(), blobs, formatTransferSize(total))
			}
		}
	}()
	defer func() {
		close(heartbeatStop)
		<-heartbeatExited
	}()

	log.Printf("[image] 开始导入镜像 %s → 虚拟机磁盘（目标引用 %s）", ref, fullRef)

	var img containerd.Image

	if fi, statErr := os.Stat(hostImagesMount); statErr == nil && fi.IsDir() {
		log.Printf("[image] 使用 9p 共享镜像目录 %s 读取镜像层", hostImagesMount)
		resolver := docker.NewResolver(docker.ResolverOptions{
			PlainHTTP: true,
			Client: &http.Client{
				Transport: hostImagesRegistryTransport{stats: stats},
			},
		})
		var pullErr error
		img, pullErr = client.Pull(ctx, localRef,
			containerd.WithPullUnpack,
			containerd.WithResolver(resolver),
		)
		if pullErr == nil {
			blobs, total := stats.snapshot()
			log.Printf("[image] 9p 镜像导入完成：%s（读取 %d 个层/blob，合计 %s，含解包总耗时 %.1fs）",
				localRef, blobs, formatTransferSize(total), time.Since(startedAt).Seconds())
		} else {
			log.Printf("[image] 9p 导入失败，回退到宿主 registry：%v", pullErr)
		}
	} else {
		log.Printf("[image] 未挂载 9p 共享镜像目录 %s，改用宿主 registry", hostImagesMount)
	}

	if img == nil {
		if hostRegistryPort() == 0 {
			return fmt.Errorf("image %s unavailable via 9p host image store and HOST_REGISTRY_PORT is not set", ref)
		}
		log.Printf("[image] 开始从宿主 registry 拉取镜像：%s", hostRef)
		resolver := docker.NewResolver(docker.ResolverOptions{PlainHTTP: true})
		img, err = client.Pull(ctx, hostRef,
			containerd.WithPullUnpack,
			containerd.WithResolver(resolver),
		)
		if err != nil {
			return fmt.Errorf("pull from host registry failed: %w", err)
		}
		log.Printf("[image] 宿主 registry 镜像拉取完成：%s（含解包总耗时 %.1fs）", hostRef, time.Since(startedAt).Seconds())
	}

	if fullRef != localRef && fullRef != hostRef && fullRef != img.Name() {
		if _, err := client.GetImage(ctx, fullRef); err == nil {
			return nil
		}
		_, err = client.ImageService().Create(ctx, images.Image{
			Name:   fullRef,
			Target: img.Target(),
		})
		if err != nil && !errdefs.IsAlreadyExists(err) {
			return fmt.Errorf("tag image %s: %w", fullRef, err)
		}
	}

	return nil
}

// toLocalRegistryRef maps an image ref to a local placeholder registry ref for containerd pull.
func toLocalRegistryRef(ref string) string {
	name := ref
	tag := "latest"
	if i := strings.LastIndex(ref, ":"); i > 0 && !strings.Contains(ref[i:], "/") {
		name = ref[:i]
		tag = ref[i+1:]
	}
	name = strings.TrimPrefix(name, "docker.io/")
	if !strings.Contains(name, "/") {
		name = "library/" + name
	}
	return fmt.Sprintf("%s/%s:%s", localRegistryAddr, name, tag)
}

// toHostRegistryRef maps an image ref to the in-VM slirp URL for the host registry.
func toHostRegistryRef(ref string) string {
	name := ref
	tag := "latest"
	if i := strings.LastIndex(ref, ":"); i > 0 && !strings.Contains(ref[i:], "/") {
		name = ref[:i]
		tag = ref[i+1:]
	}
	name = strings.TrimPrefix(name, "docker.io/")
	if !strings.Contains(name, "/") {
		name = "library/" + name
	}
	return fmt.Sprintf("%s:%d/%s:%s", hostRegistryGateway, hostRegistryPort(), name, tag)
}

// hostRegistryPort 返回 host registry 端口（VM 启动时经 cmdline 注入）；未注入或非法时返回 0。
func hostRegistryPort() int {
	p, err := strconv.Atoi(strings.TrimSpace(os.Getenv("HOST_REGISTRY_PORT")))
	if err != nil || p <= 0 || p > 65535 {
		return 0
	}
	return p
}

// normalizeImageRef expands short names to docker.io/...
func normalizeImageRef(image string) string {
	if strings.Contains(image, "/") && strings.Contains(image, ".") {
		if !strings.Contains(image, ":") {
			image += ":latest"
		}
		return image
	}
	name := image
	tag := "latest"
	if i := strings.LastIndex(image, ":"); i > 0 {
		name = image[:i]
		tag = image[i+1:]
	}
	if !strings.Contains(name, "/") {
		name = "docker.io/library/" + name
	} else {
		name = "docker.io/" + name
	}
	return name + ":" + tag
}

func useHostNetwork(mode string) bool {
	m := strings.TrimSpace(strings.ToLower(mode))
	return m == "" || m == "host"
}

// withExtraMaskedPaths 在默认 masked paths 基础上追加（oci.WithMaskedPaths 是整体替换，不能用）
func withExtraMaskedPaths(paths ...string) oci.SpecOpts {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		if s.Linux != nil {
			s.Linux.MaskedPaths = append(s.Linux.MaskedPaths, paths...)
		}
		return nil
	}
}

// CreateContainer creates an OCI container (no task).
func (b *ContainerdBackend) CreateContainer(ctx context.Context, config *agentv1.ContainerConfig) error {
	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	fullRef := normalizeImageRef(config.Image)
	createStartedAt := time.Now()
	log.Printf("[container] 创建容器 %s（镜像 %s）", config.Id, fullRef)

	if b.imageExists(ctx, fullRef) {
		log.Printf("[image] 虚拟机内已有镜像 %s，跳过导入", fullRef)
	} else {
		log.Printf("[image] 虚拟机内未找到镜像 %s，开始导入到虚拟机磁盘…", fullRef)
		if err := b.PullImage(ctx, fullRef); err != nil {
			return fmt.Errorf("auto-pull image failed: %w", err)
		}
		log.Printf("[image] 镜像 %s 已导入虚拟机", fullRef)
	}

	img, err := client.GetImage(ctx, fullRef)
	if err != nil {
		return fmt.Errorf("get image %s: %w", fullRef, err)
	}

	var specOpts []oci.SpecOpts
	specOpts = append(specOpts, oci.WithoutRunMount)
	if len(config.Command) > 0 {
		specOpts = append(specOpts, oci.WithImageConfigArgs(img, config.Command))
	} else {
		specOpts = append(specOpts, oci.WithImageConfig(img))
	}
	if len(config.Env) > 0 {
		var env []string
		for k, v := range config.Env {
			env = append(env, k+"="+v)
		}
		specOpts = append(specOpts, oci.WithEnv(env))
	}
	if config.WorkingDir != "" {
		specOpts = append(specOpts, oci.WithProcessCwd(config.WorkingDir))
	}
	if useHostNetwork(config.NetworkMode) {
		specOpts = append(specOpts, oci.WithHostNamespace(specs.NetworkNamespace))
	}
	// 绑定挂载 /etc/resolv.conf 以确保容器内 DNS 可用
	if _, err := os.Stat("/etc/resolv.conf"); os.IsNotExist(err) {
		_ = os.WriteFile("/etc/resolv.conf", []byte("nameserver 10.0.2.3\n"), 0644)
	}
	specOpts = append(specOpts, oci.WithMounts([]specs.Mount{
		{
			Destination: "/etc/resolv.conf",
			Type:        "bind",
			Source:      "/etc/resolv.conf",
			Options:     []string{"rbind", "ro"},
		},
	}))
	if config.Privileged {
		specOpts = append(specOpts, oci.WithPrivileged)
	}
	// guest agent token 经 fw_cfg 传入；屏蔽后容器（含 privileged，其 WithPrivileged 会清空默认 masked paths）
	// 无法读取 token 直接调本机 agent
	specOpts = append(specOpts, withExtraMaskedPaths("/sys/firmware/qemu_fw_cfg"))
	if r := config.Resources; r != nil {
		if r.Memory > 0 {
			specOpts = append(specOpts, oci.WithMemoryLimit(uint64(r.Memory)))
		}
		if r.Cpus > 0 {
			period := uint64(100000)
			quota := int64(float64(period) * r.Cpus)
			specOpts = append(specOpts, oci.WithCPUCFS(quota, period))
		}
	}

	// 将完整配置持久化到 containerd 标签，供 guest-agent 重启后 hydration 恢复
	labels := map[string]string{
		labelManaged: "true",
		labelConfig:  protojson.MarshalOptions{}.Format(config),
	}

	log.Printf("[container] 准备容器可写层与 OCI 配置：id=%s image=%s", config.Id, fullRef)
	_, err = client.NewContainer(ctx, config.Id,
		containerd.WithNewSnapshot(config.Id, img),
		containerd.WithNewSpec(specOpts...),
		containerd.WithContainerLabels(labels),
	)
	if err != nil {
		return fmt.Errorf("containerd create: %w", err)
	}
	log.Printf("[container] 容器 %s 创建完成（镜像导入+快照+配置，耗时 %.1fs）", config.Id, time.Since(createStartedAt).Seconds())
	return nil
}

// StartTask starts the container task and tails logs to /var/log/containers.
func (b *ContainerdBackend) StartTask(ctx context.Context, id string, cfg *agentv1.ContainerConfig) (retErr error) {
	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	logDir := "/var/log/containers"
	_ = os.MkdirAll(logDir, 0755)
	logFile := filepath.Join(logDir, id+".log")
	log.Printf("[container] 启动容器任务 id=%s…", id)

	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		return fmt.Errorf("load container: %w", err)
	}

	// Clean up stale task from a previous run that wasn't properly shut down.
	if oldTask, err := ctr.Task(ctx, nil); err == nil {
		_ = oldTask.Kill(ctx, syscall.SIGKILL)
		_, _ = oldTask.Delete(ctx, containerd.WithProcessKill)
		log.Printf("cleaned up stale task for %s", id)
	}

	task, err := ctr.NewTask(ctx, cio.LogFile(logFile))
	if err != nil {
		return fmt.Errorf("new task: %w", err)
	}
	taskStarted := false
	defer func() {
		if retErr == nil {
			return
		}
		log.Printf("StartTask failed for %s, cleaning up task/network: %v", id, retErr)
		if taskStarted {
			_ = task.Kill(ctx, syscall.SIGKILL)
		}
		if _, err := task.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
			log.Printf("task cleanup after start failure %s: %v", id, err)
		}
		cleanupInternetRules(ctx, cfg)
		if err := disconnectBridgeVeth(cfg); err != nil {
			log.Printf("veth cleanup after start failure %s: %v", id, err)
		}
	}()

	// 网络配置必须在 task.Start 之前执行——NewTask 已创建网络命名空间，
	// 但进程尚未启动，PID 稳定存在
	if cfg != nil && strings.TrimSpace(cfg.NetworkBridgeIf) != "" {
		pid := int(task.Pid())
		nc := NewNetworkConfigurator()
		if err := nc.AttachVethToContainer(ctx, cfg.NetworkVethHost, "eth0",
			cfg.NetworkIp, cfg.NetworkGateway, cfg.NetworkPrefix, pid); err != nil {
			return fmt.Errorf("bridge attach: %w", err)
		}
		log.Printf("bridge attached id=%s pid=%d veth=%s", id, pid, cfg.NetworkVethHost)

		// 网络访问控制
		containerIP := strings.TrimSpace(cfg.NetworkIp)
		if containerIP != "" {
			if err := nc.BlockAgentAccess(ctx, containerIP, agentListenPort()); err != nil {
				return fmt.Errorf("block agent access: %w", err)
			}
			if !cfg.AllowInternet {
				bridgeCIDR, err := containerBridgeCIDR(cfg.NetworkIp, cfg.NetworkPrefix)
				if err != nil {
					return fmt.Errorf("bridge cidr: %w", err)
				}
				if err := nc.BlockInternetAccess(ctx, containerIP, bridgeCIDR); err != nil {
					return fmt.Errorf("block internet: %w", err)
				}
			}
		}
	}

	if err := task.Start(ctx); err != nil {
		return fmt.Errorf("task start: %w", err)
	}
	taskStarted = true
	log.Printf("[container] 容器进程已创建 id=%s pid=%d，等待进入 RUNNING…", id, task.Pid())

	for i := 0; i < 50; i++ {
		st, err := task.Status(ctx)
		if err == nil && strings.EqualFold(string(st.Status), string(containerd.Running)) {
			log.Printf("[container] 容器 %s 运行中（pid=%d）", id, task.Pid())
			break
		}
		time.Sleep(100 * time.Millisecond)
		if i == 49 {
			log.Printf("warning: task %s may not be RUNNING yet", id)
		}
	}

	return nil
}

// StopContainer sends SIGTERM, waits up to timeout seconds, then force deletes the task.
func (b *ContainerdBackend) StopContainer(ctx context.Context, id string, cfg *agentv1.ContainerConfig, timeout int32) error {
	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return disconnectBridgeVeth(cfg)
		}
		return fmt.Errorf("load container: %w", err)
	}

	task, err := ctr.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return disconnectBridgeVeth(cfg)
		}
		return fmt.Errorf("task: %w", err)
	}

	exitCh, waitErr := task.Wait(ctx)
	if waitErr != nil {
		log.Printf("task wait before stop %s: %v", id, waitErr)
	}
	if err := task.Kill(ctx, syscall.SIGTERM); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("task kill: %w", err)
	}
	if timeout <= 0 {
		timeout = 10
	}
	if waitErr == nil {
		timer := time.NewTimer(time.Duration(timeout) * time.Second)
		select {
		case <-exitCh:
		case <-timer.C:
			_ = task.Kill(ctx, syscall.SIGKILL)
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	} else {
		_ = task.Kill(ctx, syscall.SIGKILL)
	}
	if _, err := task.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
		log.Printf("task delete on stop %s: %v", id, err)
	}
	cleanupInternetRules(ctx, cfg)
	return disconnectBridgeVeth(cfg)
}

// DeleteContainer removes task (if any) then the container.
func (b *ContainerdBackend) DeleteContainer(ctx context.Context, id string, cfg *agentv1.ContainerConfig) error {
	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return disconnectBridgeVeth(cfg)
		}
		return fmt.Errorf("load container: %w", err)
	}

	if task, err := ctr.Task(ctx, nil); err == nil {
		_ = task.Kill(ctx, syscall.SIGKILL)
		if _, err := task.Delete(ctx, containerd.WithProcessKill); err != nil && !errdefs.IsNotFound(err) {
			log.Printf("task delete %s: %v", id, err)
		}
	}
	cleanupInternetRules(ctx, cfg)
	if err := disconnectBridgeVeth(cfg); err != nil {
		return err
	}

	if err := ctr.Delete(ctx, containerd.WithSnapshotCleanup); err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("container delete: %w", err)
	}
	return nil
}

func disconnectBridgeVeth(cfg *agentv1.ContainerConfig) error {
	if cfg == nil || strings.TrimSpace(cfg.NetworkVethHost) == "" {
		return nil
	}
	nc := NewNetworkConfigurator()
	ctx := context.Background()
	if err := nc.DisconnectContainer(ctx, cfg.NetworkVethHost); err != nil {
		log.Printf("veth disconnect %s: %v", cfg.NetworkVethHost, err)
	}
	return nil
}

// cleanupInternetRules 清理容器的网络访问控制规则
func cleanupInternetRules(ctx context.Context, cfg *agentv1.ContainerConfig) {
	if cfg == nil || strings.TrimSpace(cfg.NetworkBridgeIf) == "" {
		return
	}
	containerIP := strings.TrimSpace(cfg.NetworkIp)
	if containerIP == "" {
		return
	}
	nc := NewNetworkConfigurator()
	_ = nc.UnblockAgentAccess(ctx, containerIP, agentListenPort())
	if !cfg.AllowInternet {
		if bridgeCIDR, err := containerBridgeCIDR(cfg.NetworkIp, cfg.NetworkPrefix); err == nil {
			_ = nc.UnblockInternetAccess(ctx, containerIP, bridgeCIDR)
		} else {
			_ = nc.UnblockInternetAccess(ctx, containerIP)
		}
	}
}

func containerBridgeCIDR(ipValue, prefixValue string) (string, error) {
	ip := net.ParseIP(strings.TrimSpace(ipValue))
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("invalid IPv4 address: %q", ipValue)
	}
	prefix, err := strconv.Atoi(strings.TrimSpace(prefixValue))
	if err != nil || prefix < 0 || prefix > 32 {
		return "", fmt.Errorf("invalid IPv4 prefix: %q", prefixValue)
	}
	mask := net.CIDRMask(prefix, 32)
	network := ip.Mask(mask)
	return (&net.IPNet{IP: network, Mask: mask}).String(), nil
}

// WaitTaskExit blocks until the container's main task exits and returns its exit code.
func (b *ContainerdBackend) WaitTaskExit(ctx context.Context, id string) (uint32, error) {
	client, err := b.connect(ctx)
	if err != nil {
		return 0, fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)
	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		return 0, fmt.Errorf("load container: %w", err)
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("task: %w", err)
	}
	exitCh, err := task.Wait(ctx)
	if err != nil {
		return 0, fmt.Errorf("task wait: %w", err)
	}
	select {
	case st := <-exitCh:
		code, _, err := st.Result()
		if err != nil {
			return 0, err
		}
		return code, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// VerifyRunningTask checks that id exists in containerd and its task is running (source of truth for exec).
func (b *ContainerdBackend) VerifyRunningTask(ctx context.Context, id string) error {
	client, err := b.connect(ctx)
	if err != nil {
		return fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)
	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return fmt.Errorf("container %s not found", id)
		}
		return fmt.Errorf("load container: %w", err)
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return fmt.Errorf("container %s is not running", id)
		}
		return fmt.Errorf("task: %w", err)
	}
	st, err := task.Status(ctx)
	if err != nil {
		return fmt.Errorf("task status: %w", err)
	}
	if !strings.EqualFold(string(st.Status), string(containerd.Running)) {
		return fmt.Errorf("container %s is not running", id)
	}
	return nil
}

// ListContainers lists container IDs.
func (b *ContainerdBackend) ListContainers(ctx context.Context) ([]string, error) {
	client, err := b.connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	list, err := client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	ids := make([]string, 0, len(list))
	for _, c := range list {
		ids = append(ids, c.ID())
	}
	return ids, nil
}

// HydrateContainers 枚举 containerd 中由 guest-agent 管理的容器，恢复配置与 task 状态。
func (b *ContainerdBackend) HydrateContainers(ctx context.Context) ([]*ContainerInfo, error) {
	client, err := b.connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	list, err := client.Containers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	var out []*ContainerInfo
	for _, c := range list {
		info, err := c.Info(ctx)
		if err != nil {
			log.Printf("hydrate: container info %s: %v", c.ID(), err)
			continue
		}
		if info.Labels[labelManaged] != "true" {
			continue
		}

		cfg := &agentv1.ContainerConfig{}
		if data := info.Labels[labelConfig]; data != "" {
			if err := protojson.Unmarshal([]byte(data), cfg); err != nil {
				log.Printf("hydrate: unmarshal config %s: %v", c.ID(), err)
				cfg.Id = c.ID()
			}
		} else {
			cfg.Id = c.ID()
		}
		if cfg.Id == "" {
			cfg.Id = c.ID()
		}

		ci := &ContainerInfo{
			ID:        c.ID(),
			Name:      cfg.Name,
			Image:     cfg.Image,
			Status:    "created",
			Config:    cfg,
			CreatedAt: info.CreatedAt,
		}
		if task, err := c.Task(ctx, nil); err == nil {
			st, err := task.Status(ctx)
			if err == nil {
				switch st.Status {
				case containerd.Running:
					ci.Status = "running"
					ci.StartedAt = time.Now()
				case containerd.Stopped:
					ci.Status = "exited"
					ci.exitStatus = st.ExitStatus
				default:
					ci.Status = "created"
				}
			}
		}
		out = append(out, ci)
	}
	return out, nil
}

// GetContainerIP 从运行中容器的网络命名空间读取 eth0 IPv4；失败返回空字符串。
func (b *ContainerdBackend) GetContainerIP(ctx context.Context, id string, cfg *agentv1.ContainerConfig) string {
	client, err := b.connect(ctx)
	if err != nil {
		return ""
	}
	ctx = withNS(ctx)

	ctr, err := client.LoadContainer(ctx, id)
	if err != nil {
		return ""
	}
	task, err := ctr.Task(ctx, nil)
	if err != nil {
		return ""
	}
	st, err := task.Status(ctx)
	if err != nil || !strings.EqualFold(string(st.Status), string(containerd.Running)) {
		return ""
	}

	pidStr := strconv.Itoa(int(task.Pid()))
	out, err := exec.CommandContext(ctx, "nsenter", "-t", pidStr, "-n", "ip", "-o", "-4", "addr", "show", "dev", "eth0").CombinedOutput()
	if err != nil {
		return ""
	}
	matches := eth0IPRe.FindStringSubmatch(string(out))
	if len(matches) < 2 {
		return ""
	}
	return strings.TrimSpace(matches[1])
}

var eth0IPRe = regexp.MustCompile(`inet\s+([0-9.]+)/`)

// ExecInContainer runs a one-shot exec in the container task.
func (b *ContainerdBackend) ExecInContainer(ctx context.Context, containerID string, command []string, env map[string]string, workingDir string) (string, string, int, error) {
	stdout, stderr, code, err := b.execInContainerIO(ctx, containerID, command, false, nil, nil, nil, env, workingDir)
	return stdout, stderr, code, err
}

// mergeExecEnv 在容器镜像 env 基础上覆盖/追加 exec 指定的 KEY=VALUE。
func mergeExecEnv(base []string, override map[string]string) []string {
	out := append([]string(nil), base...)
	for k, v := range override {
		kv := k + "=" + v
		replaced := false
		for i, e := range out {
			if strings.HasPrefix(e, k+"=") {
				out[i] = kv
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, kv)
		}
	}
	return out
}

// execEnvDefaults 是 exec 的最小环境兜底。镜像通常只声明 PATH，
// 缺 HOME 会让 gdb 读不到 ~/.gdbinit，缺 TERM 会让交互程序退化成 dumb。
var execEnvDefaults = map[string]string{
	"HOME":  "/root",
	"SHELL": "/bin/bash",
	"TERM":  "xterm-256color",
	"USER":  "root",
	"LANG":  "C.UTF-8",
}

// withExecDefaults 在继承来的容器 env 上补齐缺失的默认项，不覆盖已有值。
func withExecDefaults(base []string) []string {
	out := append([]string(nil), base...)
	for k, v := range execEnvDefaults {
		found := false
		for _, e := range out {
			if strings.HasPrefix(e, k+"=") {
				found = true
				break
			}
		}
		if !found {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func (b *ContainerdBackend) execInContainerIO(ctx context.Context, containerID string, command []string, tty bool, stdin io.Reader, stdout, stderr io.Writer, env map[string]string, workingDir string) (outStr, errStr string, exitCode int, err error) {
	client, err := b.connect(ctx)
	if err != nil {
		return "", "", -1, fmt.Errorf("containerd client: %w", err)
	}
	ctx = withNS(ctx)

	container, err := client.LoadContainer(ctx, containerID)
	if err != nil {
		return "", "", -1, fmt.Errorf("load container: %w", err)
	}

	task, err := container.Task(ctx, nil)
	if err != nil {
		return "", "", -1, fmt.Errorf("task: %w", err)
	}

	randBytes := make([]byte, 4)
	_, _ = rand.Read(randBytes)
	execID := fmt.Sprintf("exec-%x", randBytes)

	cwd := workingDir
	if cwd == "" {
		cwd = "/"
	}
	pspec := &specs.Process{
		Args:     command,
		Terminal: tty,
		Cwd:      cwd,
	}
	// 始终继承容器 spec 的 env。exec 进程不会自动拿到镜像/容器环境：
	// pspec.Env 为 nil 时 runc 用空环境启动，HOME/PATH/SHELL 全丢，
	// 表现为 gdb 不读 ~/.gdbinit（pwndbg 不加载）、python3 找不到 pwn。
	var base []string
	if spec, specErr := container.Spec(ctx); specErr == nil && spec != nil && spec.Process != nil {
		base = spec.Process.Env
	}
	pspec.Env = mergeExecEnv(withExecDefaults(base), env)

	var stdoutBuf, stderrBuf bytes.Buffer
	var outW, errW io.Writer
	if stdout != nil {
		outW = stdout
	} else {
		outW = &stdoutBuf
	}
	if stderr != nil {
		errW = stderr
	} else {
		errW = &stderrBuf
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}

	opts := []cio.Opt{cio.WithStreams(stdin, outW, errW)}
	if tty {
		opts = append(opts, cio.WithTerminal)
	}
	ioCreator := cio.NewCreator(opts...)

	process, err := task.Exec(ctx, execID, pspec, ioCreator)
	if err != nil {
		return "", "", -1, fmt.Errorf("exec: %w", err)
	}

	statusC, err := process.Wait(ctx)
	if err != nil {
		_, _ = process.Delete(context.Background())
		return "", "", -1, fmt.Errorf("exec wait: %w", err)
	}

	if err := process.Start(ctx); err != nil {
		_, _ = process.Delete(context.Background())
		return "", "", -1, fmt.Errorf("exec start: %w", err)
	}

	// 客户端断开（gRPC 流取消）时必须杀掉并删除 exec，否则 shim 会一直持有
	// pty/管道，反复重连会把 shim 的 fd 耗尽，最终报 pipe2: too many open files。
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = process.Kill(context.Background(), syscall.SIGKILL)
		case <-done:
		}
	}()

	status := <-statusC
	close(done)
	// 无论正常退出还是被取消，都回收 exec（Delete 会关闭 shim 侧的 stdio/pty）。
	_, _ = process.Delete(context.Background())

	codeU, _, errSt := status.Result()
	exitCode = int(codeU)
	if errSt != nil {
		return stdoutBuf.String(), stderrBuf.String(), exitCode, errSt
	}
	return stdoutBuf.String(), stderrBuf.String(), exitCode, nil
}

// ContainerInteractiveExec bridges stdin/stdout/stderr for ExecInteractive RPC.
func (b *ContainerdBackend) ContainerInteractiveExec(ctx context.Context, containerID string, command []string, tty bool, stdin io.Reader, stdout, stderr io.Writer) (int32, error) {
	_, _, code, err := b.execInContainerIO(ctx, containerID, command, tty, stdin, stdout, stderr, nil, "")
	return int32(code), err
}

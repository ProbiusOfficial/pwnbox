package image

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"pwnbox/runtime/pkg/image/oci"
)

// Manager 镜像管理器
type Manager struct {
	store    *Store
	registry *Registry
	auths    []RegistryAuth
	mu       sync.RWMutex
}

// NewManager 创建镜像管理器（真实拉取，可选配置镜像源）
func NewManager(storeRoot string, opts ...RegistryOption) (*Manager, error) {
	store, err := NewStore(storeRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create store: %w", err)
	}

	return &Manager{
		store:    store,
		registry: NewRegistry(opts...),
		auths:    loadDefaultAuths(),
	}, nil
}

// NewManagerForTest 创建测试用镜像管理器（mock 拉取）
func NewManagerForTest(storeRoot string) (*Manager, error) {
	store, err := NewStore(storeRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create store: %w", err)
	}

	return &Manager{
		store:    store,
		registry: NewRegistry(WithMock()),
	}, nil
}

func loadDefaultAuths() []RegistryAuth {
	auths, err := LoadRegistryAuths("")
	if err != nil {
		return nil
	}
	return auths
}

func (m *Manager) WithTransientAuth(auth *RegistryAuth) *Manager {
	if auth == nil {
		return m
	}
	auths := append([]RegistryAuth{}, m.auths...)
	replaced := false
	normalized := auth.Normalized()
	for i := range auths {
		if auths[i].Normalized().Registry == normalized.Registry {
			auths[i] = normalized
			replaced = true
			break
		}
	}
	if !replaced {
		auths = append(auths, normalized)
	}
	m.auths = auths
	return m
}

// Pull 拉取镜像。tag 已存在时比对远端 manifest config digest 与本地 ImageInfo.Digest：
// 相同则跳过（幂等），不同则覆盖重拉，保证同 tag 迭代的镜像能刷新。
func (m *Manager) Pull(ctx context.Context, ref string) error {
	parsed, err := ParseImageReference(ref)
	if err != nil {
		return fmt.Errorf("failed to parse image ref: %w", err)
	}
	name, tag := parsed.StoreName, parsed.Tag

	manifest, err := m.registry.PullReference(ctx, parsed, m.store, m.auths)
	if err != nil {
		return fmt.Errorf("failed to pull image: %w", err)
	}

	configData, err := m.store.GetBlob(ctx, manifest.Config.Digest)
	if err != nil {
		return fmt.Errorf("read config blob after pull: %w", err)
	}

	var layerDigests []string
	var totalSize int64
	totalSize += manifest.Config.Size
	for _, layer := range manifest.Layers {
		layerDigests = append(layerDigests, layer.Digest.String())
		totalSize += layer.Size
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, err := m.store.GetImageInfo(ctx, name, tag); err == nil && existing.Digest == manifest.Config.Digest.String() {
		return nil
	}

	if err := m.store.SaveManifest(ctx, name, tag, manifest); err != nil {
		return fmt.Errorf("failed to save manifest: %w", err)
	}

	createdAt := parseCreatedAt(configData)
	arch := parseArch(configData)
	info := &ImageInfo{
		Name:      name,
		Tag:       tag,
		Digest:    manifest.Config.Digest.String(),
		Size:      totalSize,
		CreatedAt: createdAt,
		Layers:    layerDigests,
		Arch:      arch,
	}

	if err := m.store.SaveImageInfo(ctx, info); err != nil {
		return fmt.Errorf("failed to save image info: %w", err)
	}

	return nil
}

// List 列出所有镜像
func (m *Manager) List(ctx context.Context) ([]*ImageInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.store.ListImages(ctx)
}

// Get 获取镜像信息
func (m *Manager) Get(ctx context.Context, ref string) (*ImageInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	name, tag, err := parseImageRef(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse image ref: %w", err)
	}

	info, err := m.store.GetImageInfo(ctx, name, tag)
	if err != nil {
		return nil, err
	}

	// 补充缺失的 arch 信息（兼容旧数据）
	if info.Arch == "" && info.Digest != "" {
		dgst, parseErr := oci.Parse(info.Digest)
		if parseErr == nil {
			if configData, blobErr := m.store.GetBlob(ctx, dgst); blobErr == nil {
				if arch := parseArch(configData); arch != "" {
					info.Arch = arch
					m.store.SaveImageInfo(ctx, info)
				}
			}
		}
	}

	return info, nil
}

// Delete 删除镜像
func (m *Manager) Delete(ctx context.Context, ref string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	name, tag, err := parseImageRef(ref)
	if err != nil {
		return fmt.Errorf("failed to parse image ref: %w", err)
	}

	// 检查镜像是否存在
	if _, err := m.store.GetImageInfo(ctx, name, tag); err != nil {
		return fmt.Errorf("image %s:%s not found", name, tag)
	}

	return m.store.DeleteImage(ctx, name, tag)
}

// CollectGarbage 见 Store.CollectGarbage；持 m.mu 与 Pull/Load 的写入串行化。
func (m *Manager) CollectGarbage(ctx context.Context, keepRefs map[string]bool, minAge time.Duration) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.store.CollectGarbage(ctx, keepRefs, minAge)
}

// GetManifest 获取镜像 manifest
func (m *Manager) GetManifest(ctx context.Context, ref string) (*oci.Manifest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	name, tag, err := parseImageRef(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse image ref: %w", err)
	}

	return m.store.GetManifest(ctx, name, tag)
}

// GetLayers 获取镜像层
func (m *Manager) GetLayers(ctx context.Context, ref string) ([][]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	name, tag, err := parseImageRef(ref)
	if err != nil {
		return nil, fmt.Errorf("failed to parse image ref: %w", err)
	}

	info, err := m.store.GetImageInfo(ctx, name, tag)
	if err != nil {
		return nil, fmt.Errorf("failed to get image info: %w", err)
	}

	var layers [][]byte
	for _, layerDigest := range info.Layers {
		dgst, err := oci.Parse(layerDigest)
		if err != nil {
			return nil, fmt.Errorf("failed to parse layer digest %s: %w", layerDigest, err)
		}
		layer, err := m.store.GetBlob(ctx, dgst)
		if err != nil {
			return nil, fmt.Errorf("failed to get layer: %w", err)
		}
		layers = append(layers, layer)
	}

	return layers, nil
}

// parseArch 从 OCI image config JSON 中解析架构
func parseArch(configData []byte) string {
	var config struct {
		Architecture string `json:"architecture"`
	}
	if err := json.Unmarshal(configData, &config); err != nil {
		return ""
	}
	return config.Architecture
}

// ImageConfig 镜像运行配置
type ImageConfig struct {
	Entrypoint []string
	Cmd        []string
	Env        []string
	WorkingDir string
}

// GetImageConfig 从镜像 config blob 解析运行配置
func (m *Manager) GetImageConfig(ctx context.Context, ref string) (*ImageConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	name, tag, err := parseImageRef(ref)
	if err != nil {
		return nil, err
	}

	info, err := m.store.GetImageInfo(ctx, name, tag)
	if err != nil {
		return nil, err
	}

	dgst, err := oci.Parse(info.Digest)
	if err != nil {
		return nil, err
	}

	configData, err := m.store.GetBlob(ctx, dgst)
	if err != nil {
		return nil, err
	}

	var ociConfig struct {
		Config struct {
			Entrypoint []string `json:"Entrypoint"`
			Cmd        []string `json:"Cmd"`
			Env        []string `json:"Env"`
			WorkingDir string   `json:"WorkingDir"`
		} `json:"config"`
	}
	if err := json.Unmarshal(configData, &ociConfig); err != nil {
		return nil, err
	}

	return &ImageConfig{
		Entrypoint: ociConfig.Config.Entrypoint,
		Cmd:        ociConfig.Config.Cmd,
		Env:        ociConfig.Config.Env,
		WorkingDir: ociConfig.Config.WorkingDir,
	}, nil
}

// parseCreatedAt 从 OCI image config JSON 中解析 created 时间
func parseCreatedAt(configData []byte) int64 {
	var config struct {
		Created string `json:"created"`
	}
	if err := json.Unmarshal(configData, &config); err != nil || config.Created == "" {
		return time.Now().Unix()
	}
	t, err := time.Parse(time.RFC3339Nano, config.Created)
	if err != nil {
		t, err = time.Parse(time.RFC3339, config.Created)
		if err != nil {
			return time.Now().Unix()
		}
	}
	return t.Unix()
}

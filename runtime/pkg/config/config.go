package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Config 全局配置
type Config struct {
	DefaultKernel   string                 `json:"default_kernel"`
	DefaultMemory   int64                  `json:"default_memory"`
	DefaultCPUs     int                    `json:"default_cpus"`
	AgentBasePort   int                    `json:"agent_base_port"`
	RegistryMirrors []RegistryMirrorConfig `json:"registry_mirrors,omitempty"`
	KernelMirrors   []string               `json:"kernel_mirrors,omitempty"`
	VMs             map[string]*VMDef      `json:"vms"`
}

// RegistryMirrorConfig 镜像仓库加速器配置
type RegistryMirrorConfig struct {
	Name    string `json:"name"`
	Host    string `json:"host"`
	AuthURL string `json:"auth_url,omitempty"`
	NeedUA  bool   `json:"need_docker_ua,omitempty"`
}

// VMDef VM 定义
type VMDef struct {
	Kernel   string `json:"kernel"`
	Memory   int64  `json:"memory"`
	CPUs     int    `json:"cpus"`
	Port     int    `json:"port"`
	DiskSize string `json:"disk_size,omitempty"` // qcow2 磁盘大小，如 "8G"、"16G"，默认 "8G"
	Arch     string `json:"arch,omitempty"`      // "amd64" or "arm64", default: PWNBOX_GUEST_ARCH or host arch
}

// VMPreset 预设的 VM 资源规格
type VMPreset struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory"`
}

// VMPresets 返回所有可用预设，按资源从小到大排列。
func VMPresets() []VMPreset {
	return []VMPreset{
		{Name: "1c512m", Label: "1C / 512MB", CPUs: 1, Memory: 512},
		{Name: "2c1g", Label: "2C / 1GB", CPUs: 2, Memory: 1024},
		{Name: "2c2g", Label: "2C / 2GB", CPUs: 2, Memory: 2048},
		{Name: "2c4g", Label: "2C / 4GB", CPUs: 2, Memory: 4096},
		{Name: "4c4g", Label: "4C / 4GB", CPUs: 4, Memory: 4096},
		{Name: "4c8g", Label: "4C / 8GB", CPUs: 4, Memory: 8192},
		{Name: "8c8g", Label: "8C / 8GB", CPUs: 8, Memory: 8192},
		{Name: "8c16g", Label: "8C / 16GB", CPUs: 8, Memory: 16384},
	}
}

// HostResources 返回主机的 CPU 核数和总内存（MB）。
func HostResources() (cpus int, memoryMB int64) {
	cpus = runtime.NumCPU()
	memoryMB = detectTotalMemoryMB()
	return
}

// MaxVMResources 返回 VM 可使用的最大资源（为主机保留一定余量）。
func MaxVMResources() (cpus int, memoryMB int64) {
	hostCPUs, hostMem := HostResources()
	cpus = hostCPUs - 1
	if cpus < 1 {
		cpus = 1
	}
	memoryMB = hostMem - 1024
	if memoryMB < 512 {
		memoryMB = 512
	}
	return
}

// AutoPreset 根据主机资源自动选择合适的预设。
func AutoPreset() VMPreset {
	maxCPUs, maxMem := MaxVMResources()
	presets := VMPresets()
	best := presets[0]
	for _, p := range presets {
		if p.CPUs <= maxCPUs && p.Memory <= maxMem {
			best = p
		}
	}
	return best
}

// ApplicablePresets 返回不超过主机资源上限的预设列表。
func ApplicablePresets() []VMPreset {
	maxCPUs, maxMem := MaxVMResources()
	var result []VMPreset
	for _, p := range VMPresets() {
		if p.CPUs <= maxCPUs && p.Memory <= maxMem {
			result = append(result, p)
		}
	}
	if len(result) == 0 {
		return VMPresets()[:1]
	}
	return result
}

// OfflineMode reports whether runtime network downloads are disabled.
func OfflineMode() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PWNBOX_OFFLINE"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// BaseDir 返回基础目录 ~/.helloctf/
func BaseDir() string {
	if value := strings.TrimSpace(os.Getenv("PWNBOX_HOME")); value != "" {
		if filepath.IsAbs(value) {
			return filepath.Clean(value)
		}
		if abs, err := filepath.Abs(value); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(value)
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		if configDir, cfgErr := os.UserConfigDir(); cfgErr == nil && strings.TrimSpace(configDir) != "" {
			return filepath.Join(configDir, "helloctf")
		}
		return filepath.Join(os.TempDir(), "helloctf")
	}
	return filepath.Join(home, ".helloctf")
}

// ConfigPath 返回配置文件路径
func ConfigPath() string {
	return filepath.Join(BaseDir(), "config.json")
}

// VMDir 返回 VM 状态目录
func VMDir() string {
	return filepath.Join(BaseDir(), "vms")
}

// DefaultConfig 返回默认配置
func DefaultConfig() *Config {
	preset := AutoPreset()
	return &Config{
		DefaultKernel: "6.12-lts",
		DefaultMemory: preset.Memory,
		DefaultCPUs:   preset.CPUs,
		AgentBasePort: 19090,
		// 不设置 RegistryMirrors 和 KernelMirrors，使用硬编码默认值
		VMs: map[string]*VMDef{
			"default": {
				Kernel: "6.12-lts",
				Memory: preset.Memory,
				CPUs:   preset.CPUs,
				Port:   19090,
			},
		},
	}
}

// Load 加载配置
func Load() (*Config, error) {
	data, err := os.ReadFile(ConfigPath())
	if err != nil {
		if os.IsNotExist(err) {
			return DefaultConfig(), nil
		}
		return nil, err
	}

	cfg := DefaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	normalize(cfg)
	return cfg, nil
}

func normalize(cfg *Config) {
	defaults := DefaultConfig()
	if cfg.DefaultKernel == "" {
		cfg.DefaultKernel = defaults.DefaultKernel
	}
	if cfg.DefaultMemory == 0 {
		cfg.DefaultMemory = defaults.DefaultMemory
	}
	if cfg.DefaultCPUs == 0 {
		cfg.DefaultCPUs = defaults.DefaultCPUs
	}
	if cfg.AgentBasePort == 0 {
		cfg.AgentBasePort = defaults.AgentBasePort
	}
	if cfg.VMs == nil {
		cfg.VMs = map[string]*VMDef{}
	}
	if _, ok := cfg.VMs["default"]; !ok {
		cfg.VMs["default"] = defaults.VMs["default"]
	}
	for name, vm := range cfg.VMs {
		if vm == nil {
			cfg.VMs[name] = &VMDef{
				Kernel: cfg.DefaultKernel,
				Memory: cfg.DefaultMemory,
				CPUs:   cfg.DefaultCPUs,
				Port:   cfg.NextPort(),
			}
			continue
		}
		if vm.Kernel == "" {
			vm.Kernel = cfg.DefaultKernel
		}
		if vm.Memory == 0 {
			vm.Memory = cfg.DefaultMemory
		}
		if vm.CPUs == 0 {
			vm.CPUs = cfg.DefaultCPUs
		}
		if vm.Port == 0 {
			vm.Port = cfg.NextPort()
		}
	}
}

// Save 保存配置
func Save(cfg *Config) error {
	dir := BaseDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(ConfigPath(), data, 0644)
}

// Init 初始化配置（如果不存在）
func Init() (*Config, error) {
	if _, err := os.Stat(ConfigPath()); err == nil {
		return Load()
	}

	cfg := DefaultConfig()
	if err := Save(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// GetVMDef 获取 VM 定义
func (c *Config) GetVMDef(name string) *VMDef {
	if vm, ok := c.VMs[name]; ok {
		return vm
	}
	return &VMDef{
		Kernel: c.DefaultKernel,
		Memory: c.DefaultMemory,
		CPUs:   c.DefaultCPUs,
		Port:   c.NextPort(),
	}
}

// NextPort 返回下一个可用 VM agent 端口。
func (c *Config) NextPort() int {
	maxPort := c.AgentBasePort
	for _, vm := range c.VMs {
		if vm == nil {
			continue
		}
		if vm.Port >= maxPort {
			maxPort = vm.Port + 1
		}
	}
	return maxPort
}

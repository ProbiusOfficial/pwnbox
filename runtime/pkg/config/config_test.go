package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.DefaultKernel != "6.12-lts" {
		t.Errorf("expected 6.12-lts, got %s", cfg.DefaultKernel)
	}
	preset := AutoPreset()
	if cfg.DefaultMemory != preset.Memory {
		t.Errorf("expected %d, got %d", preset.Memory, cfg.DefaultMemory)
	}
	if cfg.AgentBasePort != 19090 {
		t.Errorf("expected 19090, got %d", cfg.AgentBasePort)
	}
	if _, ok := cfg.VMs["default"]; !ok {
		t.Error("default VM should exist")
	}
}

func TestBaseDirGameboxHomeIsAbsolute(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_HOME", "relative-pwnbox-home")
	want := filepath.Join(cwd, "relative-pwnbox-home")
	if got := BaseDir(); got != want {
		t.Fatalf("BaseDir = %q, want %q", got, want)
	}
}

func TestGetVMDef_Existing(t *testing.T) {
	cfg := DefaultConfig()
	vm := cfg.GetVMDef("default")
	if vm.Kernel != "6.12-lts" {
		t.Errorf("expected 6.12-lts, got %s", vm.Kernel)
	}
	if vm.Port != 19090 {
		t.Errorf("expected 19090, got %d", vm.Port)
	}
}

func TestGetVMDef_NonExistent(t *testing.T) {
	cfg := DefaultConfig()
	vm := cfg.GetVMDef("nonexistent")
	if vm.Kernel != cfg.DefaultKernel {
		t.Errorf("expected default kernel %s, got %s", cfg.DefaultKernel, vm.Kernel)
	}
	if vm.Memory != cfg.DefaultMemory {
		t.Errorf("expected default memory %d, got %d", cfg.DefaultMemory, vm.Memory)
	}
}

func TestNextPort(t *testing.T) {
	cfg := DefaultConfig()
	port := cfg.NextPort()
	// default VM 占 19090，下一个 VM 端口应为 19091；Host registry 启动时动态选择端口。
	if port != 19091 {
		t.Errorf("expected 19091, got %d", port)
	}
}

func TestNextPort_MultipleVMs(t *testing.T) {
	cfg := DefaultConfig()
	cfg.VMs["second"] = &VMDef{Port: 19095}
	port := cfg.NextPort()
	if port != 19096 {
		t.Errorf("expected 19096, got %d", port)
	}
}

func TestVMDef_Arch(t *testing.T) {
	cfg := DefaultConfig()
	cfg.VMs["arm"] = &VMDef{Kernel: "6.6-lts", Arch: "arm64", Port: 19093}
	cfg.VMs["amd"] = &VMDef{Kernel: "6.6-lts", Arch: "amd64", Port: 19094}

	if cfg.GetVMDef("arm").Arch != "arm64" {
		t.Error("arm VM should be arm64")
	}
	if cfg.GetVMDef("amd").Arch != "amd64" {
		t.Error("amd VM should be amd64")
	}
}

func TestLoadNormalizesNilMapsAndDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	if err := os.MkdirAll(filepath.Dir(ConfigPath()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ConfigPath(), []byte(`{
		"default_kernel": "",
		"default_memory": 0,
		"default_cpus": 0,
		"agent_base_port": 0,
		"vms": null
	}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VMs == nil {
		t.Fatal("VMs is nil")
	}
	if cfg.DefaultKernel != "6.12-lts" || cfg.DefaultMemory == 0 || cfg.DefaultCPUs == 0 || cfg.AgentBasePort != 19090 {
		t.Fatalf("defaults not normalized: %#v", cfg)
	}
	if vm := cfg.GetVMDef("default"); vm == nil || vm.Port != 19090 {
		t.Fatalf("default VM not normalized: %#v", vm)
	}
}

func TestOfflineMode(t *testing.T) {
	for _, value := range []string{"1", "true", "YES", "on"} {
		t.Setenv("PWNBOX_OFFLINE", value)
		if !OfflineMode() {
			t.Fatalf("OfflineMode(%q) = false", value)
		}
	}
	for _, value := range []string{"", "0", "false", "off"} {
		t.Setenv("PWNBOX_OFFLINE", value)
		if OfflineMode() {
			t.Fatalf("OfflineMode(%q) = true", value)
		}
	}
}

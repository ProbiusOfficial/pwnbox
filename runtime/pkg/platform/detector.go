package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"pwnbox/runtime/pkg/paths"
	sysprocess "pwnbox/runtime/pkg/sys/process"
	"pwnbox/runtime/pkg/vm/qemusetup"
)

// Detector 平台依赖检测器
type Detector struct{}

func NewDetector() *Detector { return &Detector{} }

// CheckResult 检测结果
type CheckResult struct {
	Name        string
	Status      string // "ok", "warning", "missing"
	Detail      string
	InstallHint string
}

// PlatformInfo 平台信息
type PlatformInfo struct {
	OS        string
	Arch      string
	GuestArch string
}

func (d *Detector) GetPlatformInfo() PlatformInfo {
	guestArch, _ := paths.ResolveGuestArch()
	return PlatformInfo{OS: runtime.GOOS, Arch: runtime.GOARCH, GuestArch: guestArch}
}

// GetQEMUBinary 获取当前 guest 对应的 QEMU 二进制名。
func (d *Detector) GetQEMUBinary() string {
	arch, err := paths.ResolveGuestArch()
	if err != nil {
		return ""
	}
	return paths.QEMUBinaryName(arch, runtime.GOARCH)
}

// CheckAll 执行全部依赖检测
func (d *Detector) CheckAll(ctx context.Context) []CheckResult {
	var results []CheckResult
	results = append(results, d.checkQEMU(ctx))
	results = append(results, d.checkAccelerator(ctx))
	results = append(results, d.checkKernel())
	return results
}

var (
	checkAllMu     sync.Mutex
	checkAllAt     time.Time
	checkAllGuest  string
	checkAllCached []CheckResult
)

// CheckAllCached 返回带 TTL 的依赖检测结果。/v1/health 会被前端高频轮询，而 WHPX 探测每次都要起
// 一个短命 QEMU 探针（1.2s 以上），不缓存会让每次健康检查都变成秒级，前端看起来就是「卡」。
func (d *Detector) CheckAllCached(ctx context.Context, ttl time.Duration) []CheckResult {
	guestArch, _ := paths.ResolveGuestArch()
	checkAllMu.Lock()
	if checkAllGuest == guestArch && !checkAllAt.IsZero() && time.Since(checkAllAt) < ttl {
		out := append([]CheckResult(nil), checkAllCached...)
		checkAllMu.Unlock()
		return out
	}
	checkAllMu.Unlock()

	res := d.CheckAll(ctx)
	checkAllMu.Lock()
	checkAllCached = append([]CheckResult(nil), res...)
	checkAllGuest = guestArch
	checkAllAt = time.Now()
	checkAllMu.Unlock()
	return res
}

// --- QEMU 检测 ---

func (d *Detector) checkQEMU(ctx context.Context) CheckResult {
	guestArch, err := paths.ResolveGuestArch()
	if err != nil {
		return CheckResult{Name: "QEMU", Status: "missing", Detail: err.Error(), InstallHint: "set PWNBOX_GUEST_ARCH to amd64 or arm64"}
	}
	binary := d.GetQEMUBinary()
	if binary == "" {
		return CheckResult{Name: "QEMU", Status: "missing", Detail: fmt.Sprintf("unsupported guest architecture %s", guestArch)}
	}
	path, err := qemusetup.ResolveQEMUPath(guestArch)
	if err != nil {
		return CheckResult{
			Name:        "QEMU",
			Status:      "missing",
			Detail:      fmt.Sprintf("%s not found", binary),
			InstallHint: d.qemuInstallHint(),
		}
	}

	// 获取版本
	cmd := exec.CommandContext(ctx, path, "--version")
	sysprocess.SetHidden(cmd)
	out, err := cmd.Output()
	if err != nil {
		return CheckResult{Name: "QEMU", Status: "warning", Detail: fmt.Sprintf("found at %s but cannot get version", path)}
	}

	version := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	return CheckResult{Name: "QEMU", Status: "ok", Detail: fmt.Sprintf("%s (%s)", version, path)}
}

func (d *Detector) qemuInstallHint() string {
	switch runtime.GOOS {
	case "darwin":
		return "brew install qemu"
	case "linux":
		return "sudo apt-get install qemu-system-x86 # Debian/Ubuntu\nsudo dnf install qemu-system-x86-core # Fedora\nsudo pacman -S qemu-full # Arch"
	case "windows":
		return "choco install qemu\n# or download from https://qemu.weilnetz.de/w64/"
	}
	return "install QEMU from https://www.qemu.org/download/"
}

// --- 加速器检测 ---

func (d *Detector) checkAccelerator(ctx context.Context) CheckResult {
	guestArch, err := paths.ResolveGuestArch()
	if err != nil {
		return CheckResult{Name: "Accelerator", Status: "warning", Detail: err.Error()}
	}
	hostArch, err := paths.ParseArch(runtime.GOARCH)
	if err != nil {
		return CheckResult{Name: "Accelerator", Status: "warning", Detail: err.Error()}
	}
	if guestArch != hostArch {
		return CheckResult{Name: "Accelerator", Status: "warning", Detail: fmt.Sprintf("cross-arch guest %s on host %s, using TCG", guestArch, hostArch)}
	}
	accel, detail := d.detectAcceleratorReal(ctx)
	switch accel {
	case "kvm", "hvf", "whpx":
		return CheckResult{Name: "Accelerator", Status: "ok", Detail: fmt.Sprintf("%s — %s", strings.ToUpper(accel), detail)}
	case "tcg":
		return CheckResult{Name: "Accelerator", Status: "warning", Detail: "no hardware acceleration, using TCG (slow)", InstallHint: d.accelInstallHint()}
	default:
		return CheckResult{Name: "Accelerator", Status: "warning", Detail: detail}
	}
}

func (d *Detector) detectAcceleratorReal(ctx context.Context) (string, string) {
	switch runtime.GOOS {
	case "linux":
		return d.detectKVM()
	case "darwin":
		return d.detectHVF(ctx)
	case "windows":
		return d.detectWHPX(ctx)
	}
	return "tcg", "unsupported platform"
}

func (d *Detector) detectKVM() (string, string) {
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return "tcg", "/dev/kvm not found"
	}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return "tcg", fmt.Sprintf("/dev/kvm not accessible: %v", err)
	}
	f.Close()
	return "kvm", "hardware virtualization available"
}

func (d *Detector) detectHVF(ctx context.Context) (string, string) {
	cmd := exec.CommandContext(ctx, "sysctl", "-n", "kern.hv_support")
	sysprocess.SetHidden(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "tcg", "cannot check Hypervisor.framework"
	}
	if strings.TrimSpace(string(out)) == "1" {
		return "hvf", "Hypervisor.framework available"
	}
	return "tcg", "Hypervisor.framework not supported"
}

func (d *Detector) detectWHPX(ctx context.Context) (string, string) {
	guestArch, err := paths.ResolveGuestArch()
	if err != nil {
		return "tcg", fmt.Sprintf("cannot resolve guest architecture for WHPX probe: %v", err)
	}
	qemuBin, err := qemusetup.ResolveQEMUPath(guestArch)
	if err != nil {
		return "tcg", fmt.Sprintf("cannot resolve QEMU for WHPX probe: %v", err)
	}

	// 不依赖 Get-WindowsOptionalFeature：非提权环境会误报。
	// 直接用 QEMU 起一个短命 -accel whpx 探针，1.2s 内不退出即认为可用。
	machine := "q35"
	if guestArch == paths.ArchARM64 {
		machine = "virt"
	}
	args := []string{
		"-accel", "whpx",
		"-machine", machine,
		"-display", "none",
		"-S",
	}
	args = append(args, qemusetup.BIOSDirArgs(qemuBin)...)
	cmd := exec.CommandContext(ctx, qemuBin, args...)
	sysprocess.SetHidden(cmd)
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		return "tcg", fmt.Sprintf("WHPX probe start failed: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return "tcg", fmt.Sprintf("WHPX probe exited: %v", err)
	case <-time.After(1200 * time.Millisecond):
		_ = cmd.Process.Kill()
		return "whpx", "Windows Hypervisor Platform probe passed"
	}
}

func (d *Detector) accelInstallHint() string {
	switch runtime.GOOS {
	case "linux":
		return "sudo modprobe kvm_intel # or kvm_amd\nsudo usermod -aG kvm $USER"
	case "windows":
		return "Enable Hyper-V: Settings > Apps > Optional Features > More Windows Features > Hyper-V"
	}
	return ""
}

// --- 内核检测 ---

func (d *Detector) checkKernel() CheckResult {
	arch, err := paths.ResolveGuestArch()
	if err != nil {
		return CheckResult{Name: "Kernel", Status: "warning", Detail: err.Error(), InstallHint: "set PWNBOX_GUEST_ARCH to amd64 or arm64"}
	}
	resolver := paths.New()
	kernelRes, initrdRes := resolver.BootAssetsForArch(arch)
	if !kernelRes.Found || !initrdRes.Found {
		return CheckResult{
			Name:        "Kernel",
			Status:      "warning",
			Detail:      fmt.Sprintf("no matching %s kernel/initramfs pair found in %s", arch, resolver.Home),
			InstallHint: "run prebuild-assets to install matching boot assets",
		}
	}
	return CheckResult{Name: "Kernel", Status: "ok", Detail: fmt.Sprintf("downloaded (%s, %s)", filepath.Base(kernelRes.Path), filepath.Base(initrdRes.Path))}
}

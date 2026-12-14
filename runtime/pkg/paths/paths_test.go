package paths

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 回归：组件安装器把 QEMU 释放到 <PWNBOX_HOME>/qemu/bin，
// 解析器必须优先命中这一层，否则桌面端便携版永远报「找不到 QEMU」。
func TestQEMUDirsPrefersHomeBin(t *testing.T) {
	home := t.TempDir()
	exeDir := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_HOME", home)

	r := NewIn(home, exeDir)
	dirs := r.QEMUDirs()
	if len(dirs) == 0 || filepath.Clean(dirs[0]) != filepath.Clean(filepath.Join(home, "qemu", "bin")) {
		t.Fatalf("首个候选应为 home/qemu/bin，实际 %v", dirs)
	}
}

func TestQEMUDirsAddsMacFullPayloadAfterExistingExeCandidates(t *testing.T) {
	t.Setenv("PWNBOX_QEMU_DIR", "")
	home := t.TempDir()
	exeDir := filepath.Join(t.TempDir(), "Pwnbox.app", "Contents", "MacOS")
	r := &Resolver{Home: home, ExeDir: exeDir, GOOS: "darwin", GOARCH: "arm64"}

	got := r.QEMUDirs()
	want := []string{
		filepath.Join(home, "qemu", "bin"),
		filepath.Join(home, "qemu", "darwin_arm64", "bin"),
		filepath.Join(home, "qemu"),
		filepath.Join(exeDir, "qemu", "bin"),
		filepath.Join(exeDir, "qemu", "darwin_arm64", "bin"),
		filepath.Join(filepath.Dir(exeDir), "Resources", "payload", "qemu", "bin"),
	}
	requirePathSliceEqual(t, got, want)
}

func TestQEMUDirsFullPayloadCandidateIsDarwinOnly(t *testing.T) {
	t.Setenv("PWNBOX_QEMU_DIR", "")
	home := t.TempDir()
	exeDir := filepath.Join(t.TempDir(), "Pwnbox.app", "Contents", "MacOS")
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			r := &Resolver{Home: home, ExeDir: exeDir, GOOS: goos, GOARCH: "arm64"}
			got := r.QEMUDirs()
			want := []string{
				filepath.Join(home, "qemu", "bin"),
				filepath.Join(home, "qemu", goos+"_arm64", "bin"),
				filepath.Join(home, "qemu"),
				filepath.Join(exeDir, "qemu", "bin"),
				filepath.Join(exeDir, "qemu", goos+"_arm64", "bin"),
			}
			requirePathSliceEqual(t, got, want)
		})
	}
}

func TestDarwinFullPayloadQEMUResolution(t *testing.T) {
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	bundle := filepath.Join(t.TempDir(), "Pwnbox.app")
	exeDir := filepath.Join(bundle, "Contents", "MacOS")
	payloadDir := filepath.Join(bundle, "Contents", "Resources", "payload", "qemu")
	qemuDir := filepath.Join(payloadDir, "bin")
	qemuPath := filepath.Join(qemuDir, "qemu-system-aarch64")
	qemuImgPath := filepath.Join(qemuDir, "qemu-img")
	biosPath := filepath.Join(payloadDir, "share", "qemu", "edk2-aarch64-code.fd")
	writeTestFile(t, qemuPath, 0o755)
	writeTestFile(t, qemuImgPath, 0o755)
	writeTestFile(t, biosPath, 0o644)

	r := &Resolver{Home: t.TempDir(), ExeDir: exeDir, GOOS: "darwin", GOARCH: "arm64"}
	if got := r.sourceOf(qemuDir); got != SourceExe {
		t.Fatalf("full payload QEMU 来源应为 exe，实际 %s", got)
	}

	// Windows 文件系统不保留 Unix execute mode；在 Windows runner 上验证候选
	// 路径和来源，在 Unix runner 上再验证可执行文件解析。
	if runtime.GOOS != "windows" {
		qemu := r.QEMUBinary("arm64")
		if !qemu.Found || filepath.Clean(qemu.Path) != filepath.Clean(qemuPath) || qemu.Source != SourceExe {
			t.Fatalf("full payload QEMU 解析错误: %+v，want %s (exe)", qemu, qemuPath)
		}

		qemuImg, source := r.FindExecutable(r.QEMUDirs(), "qemu-img")
		if filepath.Clean(qemuImg) != filepath.Clean(qemuImgPath) || source != SourceExe {
			t.Fatalf("full payload qemu-img 解析错误: path=%s source=%s，want %s (exe)", qemuImg, source, qemuImgPath)
		}
	}

	bios := r.QEMUBios()
	wantBiosDir := filepath.Dir(biosPath)
	if !bios.Found || filepath.Clean(bios.Path) != filepath.Clean(wantBiosDir) || bios.Source != SourceExe {
		t.Fatalf("full payload BIOS 解析错误: %+v，want %s (exe)", bios, wantBiosDir)
	}
}

func requirePathSliceEqual(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("候选数量 = %d，want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if filepath.Clean(got[i]) != filepath.Clean(want[i]) {
			t.Fatalf("候选[%d] = %q，want %q；完整列表 %v", i, got[i], want[i], got)
		}
	}
}

func TestQEMUBinaryFindsPortableLayout(t *testing.T) {
	home := t.TempDir()
	exeDir := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	bin := filepath.Join(home, "qemu", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "qemu-system-x86_64")
	if err := os.WriteFile(exe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}

	r := NewIn(home, exeDir)
	res := r.QEMUBinary("amd64")
	if !res.Found {
		t.Skip("当前平台的可执行名与该测试不同（如 arm64 主机）")
	}
	if res.Source != SourceHome {
		t.Fatalf("来源应为 home，实际 %s（%s）", res.Source, res.Path)
	}
	if len(res.Searched) == 0 {
		t.Fatal("应带回搜索顺序，供 doctor 解释命中原因")
	}
}

// 版本文件驱动内核/initramfs 解析，且文件名变更时通配兜底。
func TestKernelResolutionIsTagDriven(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("6.18-lts"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "kernels", "vmlinuz-6.18-lts"), []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	arch := runtimeArch()
	if err := os.WriteFile(filepath.Join(home, "initramfs", "initramfs-6.18-lts-"+arch+".img"), []byte("i"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewIn(home, "")
	if tag := r.KernelTag(); tag != "6.18-lts" {
		t.Fatalf("KernelTag = %q", tag)
	}
	if res := r.Kernel(); !res.Found {
		t.Fatalf("内核未命中: %v", res.Searched)
	}
	if res := r.Initramfs(); !res.Found {
		t.Fatalf("initramfs 未命中: %v", res.Searched)
	}
}

func runtimeArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	default:
		return "amd64"
	}
}

func writeTestFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("stub"), mode); err != nil {
		t.Fatal(err)
	}
}

func TestQEMUBinaryNameNormalizesAliases(t *testing.T) {
	cases := []struct {
		target, host string
		want         string
	}{
		{"amd64", "arm64", "qemu-system-x86_64"},
		{"x86_64", "arm64", "qemu-system-x86_64"},
		{"x64", "arm64", "qemu-system-x86_64"},
		{"linux/amd64", "arm64", "qemu-system-x86_64"},
		{" AMD64 ", "arm64", "qemu-system-x86_64"},
		{"arm64", "amd64", "qemu-system-aarch64"},
		{"aarch64", "amd64", "qemu-system-aarch64"},
		{"", "arm64", "qemu-system-aarch64"},
		{"", "aarch64", "qemu-system-aarch64"},
		{"", "amd64", "qemu-system-x86_64"},
	}
	for _, tc := range cases {
		if got := QEMUBinaryName(tc.target, tc.host); got != tc.want {
			t.Errorf("QEMUBinaryName(%q, %q) = %q, want %q", tc.target, tc.host, got, tc.want)
		}
	}
}

func TestQEMUBinaryHonorsGuestArchOnARM64Host(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	name := "qemu-system-x86_64"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	want := filepath.Join(home, "qemu", "bin", name)
	writeTestFile(t, want, 0o755)

	r := &Resolver{Home: home, ExeDir: t.TempDir(), GOOS: runtime.GOOS, GOARCH: "arm64"}
	for _, arch := range []string{"amd64", "x86_64", "linux/amd64"} {
		res := r.QEMUBinary(arch)
		if !res.Found || res.Path != want || res.Source != SourceHome {
			t.Fatalf("QEMUBinary(%q) = %+v, want %s (home)", arch, res, want)
		}
	}
}

func TestQEMUBinaryRequiresExecutableBitOnUnix(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	name := "qemu-system-x86_64"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe := filepath.Join(home, "qemu", "bin", name)
	writeTestFile(t, exe, 0o644)

	r := NewIn(home, t.TempDir())
	res := r.QEMUBinary("amd64")
	if runtime.GOOS == "windows" {
		if !res.Found {
			t.Fatal("Windows 不检查 Unix 可执行位，应命中 .exe")
		}
		return
	}
	if res.Path == exe || res.Source == SourceHome {
		t.Fatalf("0644 不可执行文件不应判为命中: %+v", res)
	}
	if isExecutableFile("darwin", exe) {
		t.Fatal("darwin 下 0644 文件不应通过可执行检查")
	}
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if res := r.QEMUBinary("amd64"); !res.Found || res.Path != exe {
		t.Fatalf("chmod 0755 后应命中: %+v", res)
	}
}

func TestSystemQEMUDirsWindowsSkipsEmptyEnv(t *testing.T) {
	t.Setenv("ProgramFiles", "")
	t.Setenv("ProgramFiles(x86)", "")
	t.Setenv("LocalAppData", "")
	r := &Resolver{GOOS: "windows", GOARCH: "amd64"}
	if dirs := r.systemQEMUDirs(); len(dirs) != 0 {
		t.Fatalf("环境变量为空时不应产生相对路径候选: %v", dirs)
	}

	pf := filepath.Join(t.TempDir(), "PF")
	t.Setenv("ProgramFiles", pf)
	dirs := r.systemQEMUDirs()
	if len(dirs) != 1 || dirs[0] != filepath.Join(pf, "qemu") {
		t.Fatalf("systemQEMUDirs = %v, want only ProgramFiles/qemu", dirs)
	}
}

func TestKernelAndInitramfsForGuestArch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	writeTestFile(t, filepath.Join(home, "kernels", "current"), 0o644)
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("6.18-lts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.18-lts-amd64"), 0o644)
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.18-lts-arm64"), 0o644)
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.18-lts.info"), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-6.18-lts-amd64.img"), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-6.18-lts-arm64.img"), 0o644)
	qemuName := "qemu-system-x86_64"
	if runtime.GOOS == "windows" {
		qemuName += ".exe"
	}
	writeTestFile(t, filepath.Join(home, "qemu", "bin", qemuName), 0o755)
	writeTestFile(t, filepath.Join(home, "qemu", "share", "qemu", "bios-256k.bin"), 0o644)

	r := &Resolver{Home: home, GOOS: runtime.GOOS, GOARCH: "arm64"}
	if got := r.KernelForArch("amd64"); !got.Found || filepath.Base(got.Path) != "vmlinuz-6.18-lts-amd64" {
		t.Fatalf("KernelForArch(amd64) = %+v", got)
	}
	if got := r.KernelForArch("x86_64"); !got.Found || filepath.Base(got.Path) != "vmlinuz-6.18-lts-amd64" {
		t.Fatalf("KernelForArch(x86_64) = %+v", got)
	}
	if got := r.KernelForArch("arm64"); !got.Found || filepath.Base(got.Path) != "vmlinuz-6.18-lts-arm64" {
		t.Fatalf("KernelForArch(arm64) = %+v", got)
	}
	if got := r.InitramfsForArch("amd64"); !got.Found || filepath.Base(got.Path) != "initramfs-6.18-lts-amd64.img" {
		t.Fatalf("InitramfsForArch(amd64) = %+v", got)
	}
	if got := r.InitramfsForArch("arm64"); !got.Found || filepath.Base(got.Path) != "initramfs-6.18-lts-arm64.img" {
		t.Fatalf("InitramfsForArch(arm64) = %+v", got)
	}

	all := r.AllForArch("amd64")
	if len(all) != 4 {
		t.Fatalf("AllForArch len = %d, want 4", len(all))
	}
	for _, res := range all {
		if !res.Found {
			t.Fatalf("AllForArch(amd64) 组件未命中: %+v", res)
		}
		if res.Kind == "initramfs" && !strings.HasSuffix(res.Path, "-amd64.img") {
			t.Fatalf("Apple Silicon 跑 amd64 客户机时 initramfs 不应取宿主 arm64: %s", res.Path)
		}
	}
}

func TestKernelAndInitramfsFallbackSkipsInfoDirsAndOtherArch(t *testing.T) {
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "kernels", "current"), 0o644)
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("6.18-lts"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.12-lts.info"), 0o644)
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.12-lts-arm64"), 0o644)
	if err := os.MkdirAll(filepath.Join(home, "kernels", "vmlinuz-6.11-lts"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.12-lts-amd64"), 0o644)

	if err := os.MkdirAll(filepath.Join(home, "initramfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "initramfs", "a-directory.img"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-6.12-lts-arm64.img"), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-6.12-lts-amd64.img"), 0o644)

	r := NewIn(home, "")
	if got := r.KernelForArch("amd64"); !got.Found || filepath.Base(got.Path) != "vmlinuz-6.12-lts-amd64" {
		t.Fatalf("内核兜底不应命中 .info、目录或其它架构: %+v", got)
	}
	if got := r.InitramfsForArch("amd64"); !got.Found || filepath.Base(got.Path) != "initramfs-6.12-lts-amd64.img" {
		t.Fatalf("initramfs 兜底不应命中目录或其它架构: %+v", got)
	}
	if got := r.InitramfsForArch("riscv64"); got.Found {
		t.Fatalf("指定 riscv64 时不应回退到 amd64/arm64 initramfs: %+v", got)
	}
}

func TestKernelTagReadsResolverHomeConfig(t *testing.T) {
	globalHome := t.TempDir()
	localHome := t.TempDir()
	writeTestFile(t, filepath.Join(globalHome, "config.json"), 0o644)
	if err := os.WriteFile(filepath.Join(globalHome, "config.json"), []byte(`{"default_kernel":"9.9-global"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localHome, "config.json"), []byte(`{"default_kernel":"6.6-lts"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_HOME", globalHome)

	r := NewIn(localHome, "")
	if got := r.KernelTag(); got != "6.6-lts" {
		t.Fatalf("KernelTag = %q, want 6.6-lts（不应读取全局 PWNBOX_HOME 配置）", got)
	}
}

func TestQEMUBiosAcceptsARM64UEFI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	writeTestFile(t, filepath.Join(home, "qemu", "share", "qemu", "edk2-aarch64-code.fd"), 0o644)

	r := NewIn(home, "")
	res := r.QEMUBiosForArch(ArchARM64)
	if !res.Found || filepath.Base(res.Path) != "qemu" {
		t.Fatalf("仅含 edk2-aarch64-code.fd 的固件目录应命中 arm64 guest: %+v", res)
	}
}

func TestUnknownArchitectureFailsClosed(t *testing.T) {
	if _, err := ParseArch("mips"); err == nil {
		t.Fatal("ParseArch(mips) should fail")
	}
	if got := QEMUBinaryName("mips", "arm64"); got != "" {
		t.Fatalf("QEMUBinaryName(mips) = %q, want empty", got)
	}
	if got := QEMUBinaryName("", "riscv64"); got != "" {
		t.Fatalf("QEMUBinaryName with unknown host = %q, want empty", got)
	}
}

func TestBootAssetsFallbackKeepsVersionsPaired(t *testing.T) {
	home := t.TempDir()
	arch := runtimeArch()
	writeTestFile(t, filepath.Join(home, "kernels", "current"), 0o644)
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("new-kernel"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-new-kernel-"+arch), 0o644)
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-old-kernel-"+arch), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-old-kernel-"+arch+".img"), 0o644)

	kernelRes, initrdRes := NewIn(home, "").BootAssetsForArch(arch)
	if !kernelRes.Found || !initrdRes.Found {
		t.Fatalf("matching fallback pair not found: kernel=%+v initrd=%+v", kernelRes, initrdRes)
	}
	if !strings.Contains(kernelRes.Path, "old-kernel") || !strings.Contains(initrdRes.Path, "old-kernel") {
		t.Fatalf("boot assets mixed versions: kernel=%q initrd=%q", kernelRes.Path, initrdRes.Path)
	}
}

func TestLegacyBootAssetsAreNotUsedCrossArchitecture(t *testing.T) {
	home := t.TempDir()
	hostArch := runtimeArch()
	otherArch := "amd64"
	if hostArch == "amd64" {
		otherArch = "arm64"
	}
	writeTestFile(t, filepath.Join(home, "kernels", "current"), 0o644)
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-legacy"), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-legacy.img"), 0o644)

	r := &Resolver{Home: home, GOOS: runtime.GOOS, GOARCH: hostArch}
	if kernelRes, initrdRes := r.BootAssetsForArch(otherArch); kernelRes.Found || initrdRes.Found {
		t.Fatalf("cross-arch lookup used legacy assets: kernel=%+v initrd=%+v", kernelRes, initrdRes)
	}
	if kernelRes, initrdRes := r.BootAssetsForArch(hostArch); !kernelRes.Found || !initrdRes.Found {
		t.Fatalf("host lookup did not use legacy assets: kernel=%+v initrd=%+v", kernelRes, initrdRes)
	}
}

func TestResolveGuestArchEnvironmentAndFallback(t *testing.T) {
	t.Setenv(GuestArchEnv, "")
	got, err := ResolveGuestArch()
	if err != nil {
		t.Fatal(err)
	}
	host, err := ParseArch(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	if got != host {
		t.Fatalf("unset guest arch = %q, want host %q", got, host)
	}

	t.Setenv(GuestArchEnv, " linux/amd64 ")
	got, err = ResolveGuestArch()
	if err != nil || got != ArchAMD64 {
		t.Fatalf("PWNBOX_GUEST_ARCH alias = %q, %v; want amd64", got, err)
	}
	got, err = ResolveGuestArch("arm64")
	if err != nil || got != ArchARM64 {
		t.Fatalf("explicit guest arch = %q, %v; want arm64", got, err)
	}

	t.Setenv(GuestArchEnv, "mips")
	if _, err := ResolveGuestArch(); err == nil || !strings.Contains(err.Error(), GuestArchEnv) {
		t.Fatalf("invalid PWNBOX_GUEST_ARCH error = %v", err)
	}
}

func TestDarwinARM64ResolverUsesAMD64GuestAssets(t *testing.T) {
	t.Setenv(GuestArchEnv, ArchAMD64)
	t.Setenv("PWNBOX_QEMU_DIR", "")
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "qemu", "bin", "qemu-system-x86_64"), 0o755)
	writeTestFile(t, filepath.Join(home, "qemu", "share", "qemu", "bios-256k.bin"), 0o644)
	writeTestFile(t, filepath.Join(home, "kernels", "current"), 0o644)
	if err := os.WriteFile(filepath.Join(home, "kernels", "current"), []byte("6.18-lts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "kernels", "vmlinuz-6.18-lts-amd64"), 0o644)
	writeTestFile(t, filepath.Join(home, "initramfs", "initramfs-6.18-lts-amd64.img"), 0o644)

	r := &Resolver{Home: home, ExeDir: t.TempDir(), GOOS: "darwin", GOARCH: "arm64"}
	resolved := r.All()
	if len(resolved) != 4 {
		t.Fatalf("All() returned %d resolutions", len(resolved))
	}
	for _, resolution := range resolved {
		if !resolution.Found {
			t.Fatalf("darwin/arm64 amd64 guest resolution missed: %+v", resolution)
		}
		if resolution.Kind == "qemu" && !strings.HasSuffix(resolution.Path, "qemu-system-x86_64") {
			t.Fatalf("QEMU resolution = %q, want qemu-system-x86_64", resolution.Path)
		}
		if (resolution.Kind == "kernel" || resolution.Kind == "initramfs") && !strings.Contains(filepath.Base(resolution.Path), "amd64") {
			t.Fatalf("%s resolution = %q, want amd64 asset", resolution.Kind, resolution.Path)
		}
	}
}

func TestQEMUBiosForArchRejectsOtherGuestFirmware(t *testing.T) {
	t.Setenv(GuestArchEnv, ArchAMD64)
	t.Setenv("PWNBOX_QEMU_BIOS", "")
	home := t.TempDir()
	writeTestFile(t, filepath.Join(home, "qemu", "share", "qemu", "edk2-aarch64-code.fd"), 0o644)
	r := &Resolver{Home: home, GOOS: "darwin", GOARCH: "arm64"}
	homeFirmware := filepath.Join(home, "qemu", "share", "qemu")
	if got := r.QEMUBios(); got.Found && filepath.Clean(got.Path) == filepath.Clean(homeFirmware) {
		t.Fatalf("amd64 guest accepted home directory containing only arm64 firmware: %+v", got)
	}
	if got := r.QEMUBiosForArch(ArchARM64); !got.Found || filepath.Clean(got.Path) != filepath.Clean(homeFirmware) {
		t.Fatalf("arm64 guest did not accept home UEFI firmware: %+v", got)
	}
}

// Package paths 是 runtime 侧唯一的路径解析真源。
//
// 可执行文件、QEMU、内核与 initramfs 的位置此前分散在 qemusetup、vm、doctor、app 各处，
// 每新增一个自定义路径都要同步多处，遗漏一处即导致界面状态与命令行实际结果不一致。
// 此处将契约收敛为单一优先级链，每次解析均返回「命中来源 + 完整搜索顺序」，
// 供 `runtime doctor --json` 与桌面端环境自检直接展示，无需再推测。
//
// 优先级：环境变量覆盖 > <PWNBOX_HOME>/<组件> > 可执行文件推导的便携目录 > 系统标准路径
package paths

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	gbconfig "pwnbox/runtime/pkg/config"
)

// Source 说明一条路径是被谁定的，用来解释「为什么命中了这里」。
type Source string

const (
	SourceEnv    Source = "env"    // 环境变量显式覆盖
	SourceHome   Source = "home"   // <PWNBOX_HOME>/<组件>
	SourceExe    Source = "exe"    // 由 runtime 可执行文件位置推导的便携目录
	SourceSystem Source = "system" // 系统标准安装位置（ProgramFiles / PATH / brew ...）

	ArchAMD64 = "amd64"
	ArchARM64 = "arm64"

	GuestArchEnv = "PWNBOX_GUEST_ARCH"
)

// Resolution 是一次解析的结果。
type Resolution struct {
	Kind     string   `json:"kind"`
	Path     string   `json:"path"`
	Source   Source   `json:"source"`
	Found    bool     `json:"found"`
	Searched []string `json:"searched"`
}

// Resolver 固化了一份解析上下文，避免每个调用点各自去猜 BaseDir / exe 目录。
type Resolver struct {
	Home   string
	ExeDir string
	GOOS   string
	GOARCH string
}

// New 用当前进程环境构造解析器。
func New() *Resolver {
	r := &Resolver{
		Home:   gbconfig.BaseDir(),
		GOOS:   runtime.GOOS,
		GOARCH: runtime.GOARCH,
	}
	if exe, err := os.Executable(); err == nil {
		r.ExeDir = filepath.Dir(exe)
	}
	return r
}

// NewIn 显式指定 home / exeDir，测试用。
func NewIn(home, exeDir string) *Resolver {
	return &Resolver{Home: home, ExeDir: exeDir, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

// homeSub 返回 <home>/rel，home 为空时返回空串（表示该层不存在）。
func (r *Resolver) homeSub(rel ...string) string {
	if strings.TrimSpace(r.Home) == "" {
		return ""
	}
	return filepath.Join(append([]string{r.Home}, rel...)...)
}

func (r *Resolver) exeSub(rel ...string) string {
	if strings.TrimSpace(r.ExeDir) == "" {
		return ""
	}
	return filepath.Join(append([]string{r.ExeDir}, rel...)...)
}

func (r *Resolver) macFullPayloadQEMUDir() string {
	if r.GOOS != "darwin" {
		return ""
	}
	return r.exeSub("..", "Resources", "payload", "qemu", "bin")
}

// QEMUDirs 返回 QEMU 可执行文件的候选目录（有序、去重）。
// 顺序与历史行为保持一致：显式覆盖 → home/qemu/bin → home/qemu/<goos>_<goarch>/bin → home/qemu
// → exeDir/qemu/bin → exeDir/qemu/<goos>_<goarch>/bin；darwin 随后追加 full payload 布局。
func (r *Resolver) QEMUDirs() []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	add := func(dir string) {
		dir = strings.TrimSpace(os.ExpandEnv(dir))
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	add(os.Getenv("PWNBOX_QEMU_DIR"))
	add(r.homeSub("qemu", "bin"))
	add(r.homeSub("qemu", r.GOOS+"_"+r.GOARCH, "bin"))
	add(r.homeSub("qemu"))
	add(r.exeSub("qemu", "bin"))
	add(r.exeSub("qemu", r.GOOS+"_"+r.GOARCH, "bin"))
	add(r.macFullPayloadQEMUDir())
	return out
}

// systemQEMUDirs 是「系统装了 QEMU」时可能出现的位置。
func (r *Resolver) systemQEMUDirs() []string {
	switch r.GOOS {
	case "windows":
		var dirs []string
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
			if v := strings.TrimSpace(base); v != "" {
				dirs = append(dirs, filepath.Join(v, "qemu"))
			}
		}
		if v := strings.TrimSpace(os.Getenv("LocalAppData")); v != "" {
			dirs = append(dirs, filepath.Join(v, "Programs", "qemu"))
		}
		return dirs
	case "darwin":
		return []string{"/opt/homebrew/bin", "/usr/local/bin", "/opt/local/bin"}
	default:
		dirs := []string{"/usr/local/bin", "/usr/bin", "/bin", "/snap/bin", "/home/linuxbrew/.linuxbrew/bin"}
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			dirs = append(dirs, filepath.Join(home, ".local", "bin"))
		}
		return dirs
	}
}

func isRegularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

func isExecutableFile(goos, path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	// Windows 文件系统不向 Go FileMode 暴露 Unix 执行位；在 Windows 上模拟
	// Darwin/Linux 路径解析时只能验证 regular file，真实目标构建仍会按目标平台检查。
	if goos == "windows" || runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0o111 != 0
}

// HasFirmware 判断目录是否含任一受支持的 QEMU 固件。
func HasFirmware(dir string) bool {
	return HasFirmwareForArch(dir, "")
}

// HasFirmwareForArch checks the firmware required by the selected guest.
func HasFirmwareForArch(dir, arch string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	target, err := ParseArch(arch)
	if err != nil {
		return false
	}
	if target == ArchARM64 {
		return isRegularFile(filepath.Join(dir, "edk2-aarch64-code.fd"))
	}
	if target == ArchAMD64 {
		return isRegularFile(filepath.Join(dir, "bios-256k.bin"))
	}
	return isRegularFile(filepath.Join(dir, "bios-256k.bin")) ||
		isRegularFile(filepath.Join(dir, "edk2-aarch64-code.fd"))
}

// QEMUBinary 解析 qemu-system-<arch> 的完整路径。
func (r *Resolver) QEMUBinary(arch string) Resolution {
	res := Resolution{Kind: "qemu", Searched: []string{}}
	target, err := r.resolveGuestArch(arch)
	if err != nil {
		return res
	}
	bin := QEMUBinaryName(target, r.GOARCH)
	if bin == "" {
		return res
	}
	names := []string{bin}
	if r.GOOS == "windows" {
		names = append(names, bin+".exe")
	}
	dirs := append(r.QEMUDirs(), r.systemQEMUDirs()...)
	for _, dir := range dirs {
		for _, name := range names {
			p := filepath.Join(dir, name)
			res.Searched = append(res.Searched, p)
			if isExecutableFile(r.GOOS, p) {
				res.Path, res.Found = p, true
				res.Source = r.sourceOf(dir)
				return res
			}
		}
	}
	return res
}

// sourceOf 反推某个目录属于哪一层，仅用于展示。
func (r *Resolver) sourceOf(dir string) Source {
	clean := filepath.Clean(dir)
	for _, d := range r.QEMUDirs() {
		if filepath.Clean(d) == clean {
			if env := strings.TrimSpace(os.Getenv("PWNBOX_QEMU_DIR")); env != "" &&
				filepath.Clean(os.ExpandEnv(env)) == clean {
				return SourceEnv
			}
			if fullPayloadDir := r.macFullPayloadQEMUDir(); fullPayloadDir != "" &&
				filepath.Clean(fullPayloadDir) == clean {
				return SourceExe
			}
			if strings.HasPrefix(clean, filepath.Clean(r.Home+string(os.PathSeparator))) {
				return SourceHome
			}
			if r.ExeDir != "" && strings.HasPrefix(clean, filepath.Clean(r.ExeDir+string(os.PathSeparator))) {
				return SourceExe
			}
			return SourceHome
		}
	}
	return SourceSystem
}

type pathCandidate struct {
	path   string
	source Source
}

// QEMUBios 解析 QEMU 固件目录（BIOS）。
//
// 两种布局的固件位置不同，弄错就会让 doctor 误报「缺固件」：
//   - 便携布局：候选目录是 qemu/bin，固件在 bin/../share/qemu；
//   - 系统安装：候选目录就是安装根（如 ProgramFiles 下的 qemu），固件在 <root>/share。
func (r *Resolver) QEMUBios() Resolution {
	return r.QEMUBiosForArch("")
}

func (r *Resolver) QEMUBiosForArch(arch string) Resolution {
	res := Resolution{Kind: "qemu-bios", Searched: []string{}}
	target, err := r.resolveGuestArch(arch)
	if err != nil {
		return res
	}
	cands := []pathCandidate{}
	if v := strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")); v != "" {
		cands = append(cands, pathCandidate{filepath.Clean(os.ExpandEnv(v)), SourceEnv})
	}
	for _, dir := range r.QEMUDirs() {
		source := r.sourceOf(dir)
		cands = append(cands,
			pathCandidate{filepath.Join(dir, "..", "share", "qemu"), source},
			pathCandidate{filepath.Join(dir, "..", "share"), source},
			pathCandidate{filepath.Join(dir, "share"), source},
		)
	}
	for _, root := range r.systemQEMUDirs() {
		cands = append(cands,
			pathCandidate{filepath.Join(root, "share"), SourceSystem},
			pathCandidate{filepath.Join(root, "share", "qemu"), SourceSystem},
			pathCandidate{filepath.Join(root, "..", "share", "qemu"), SourceSystem},
		)
	}
	if r.GOOS == "linux" {
		cands = append(cands, pathCandidate{"/usr/share/qemu", SourceSystem})
	}
	seen := map[string]struct{}{}
	for _, c := range cands {
		clean := filepath.Clean(c.path)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		res.Searched = append(res.Searched, clean)
		if st, err := os.Stat(clean); err != nil || !st.IsDir() {
			continue
		}
		// 空目录或仅含其它 guest 架构固件的目录不算命中。
		if HasFirmwareForArch(clean, target) {
			res.Path, res.Found, res.Source = clean, true, c.source
			return res
		}
	}
	return res
}

// FindExecutable 在给定的目录链里找一个可执行文件（Windows 自动补 .exe）。
func (r *Resolver) FindExecutable(dirs []string, names ...string) (path string, source Source) {
	expanded := make([]string, 0, len(names)*2)
	for _, n := range names {
		expanded = append(expanded, n)
		if r.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(n), ".exe") {
			expanded = append(expanded, n+".exe")
		}
	}
	for _, dir := range dirs {
		for _, name := range expanded {
			p := filepath.Join(dir, name)
			if isExecutableFile(r.GOOS, p) {
				return p, r.sourceOf(dir)
			}
		}
	}
	return "", SourceSystem
}

// KernelTag 读取 <home>/kernels/current；缺失时回退 <home>/config.json 的 default_kernel。
// 这样内核升版本只改一个文件，不再需要改代码里写死的 "6.12-lts"。
func (r *Resolver) KernelTag() string {
	if p := r.homeSub("kernels", "current"); p != "" {
		if data, err := os.ReadFile(p); err == nil {
			if tag := strings.TrimSpace(string(data)); tag != "" {
				return tag
			}
		}
	}
	if p := r.homeSub("config.json"); p != "" {
		if data, err := os.ReadFile(p); err == nil {
			var cfg struct {
				DefaultKernel string `json:"default_kernel"`
			}
			if json.Unmarshal(data, &cfg) == nil && strings.TrimSpace(cfg.DefaultKernel) != "" {
				return strings.TrimSpace(cfg.DefaultKernel)
			}
		}
	}
	return strings.TrimSpace(gbconfig.DefaultConfig().DefaultKernel)
}

func (r *Resolver) legacyAssetAllowed(arch string) bool {
	host, err := resolveArchForHost("", r.GOARCH)
	return err == nil && host == arch
}

func (r *Resolver) kernelForTag(tag, arch string) Resolution {
	res := Resolution{Kind: "kernel", Searched: []string{}}
	if tag == "" {
		return res
	}
	names := []string{"vmlinuz-" + tag + "-" + arch}
	if r.legacyAssetAllowed(arch) {
		names = append(names, "vmlinuz-"+tag)
	}
	for _, name := range names {
		path := r.homeSub("kernels", name)
		if path == "" {
			continue
		}
		res.Searched = append(res.Searched, path)
		if isRegularFile(path) {
			res.Path, res.Source, res.Found = path, SourceHome, true
			return res
		}
	}
	return res
}

func (r *Resolver) initramfsForTag(tag, arch string) Resolution {
	res := Resolution{Kind: "initramfs", Searched: []string{}}
	if tag == "" {
		return res
	}
	names := []string{"initramfs-" + tag + "-" + arch + ".img"}
	if r.legacyAssetAllowed(arch) {
		names = append(names, "initramfs-"+tag+".img")
	}
	for _, name := range names {
		path := r.homeSub("initramfs", name)
		if path == "" {
			continue
		}
		res.Searched = append(res.Searched, path)
		if isRegularFile(path) {
			res.Path, res.Source, res.Found = path, SourceHome, true
			return res
		}
	}
	return res
}

func kernelTagFromName(name, arch string, legacyAllowed bool) (string, bool) {
	base := filepath.Base(name)
	if !strings.HasPrefix(base, "vmlinuz-") || strings.HasSuffix(base, ".info") {
		return "", false
	}
	rest := strings.TrimPrefix(base, "vmlinuz-")
	for _, suffix := range []string{"-amd64", "-arm64", "-x86_64", "-x64", "-aarch64"} {
		if !strings.HasSuffix(strings.ToLower(rest), suffix) {
			continue
		}
		if NormalizeArch(strings.TrimPrefix(suffix, "-")) != arch {
			return "", false
		}
		tag := rest[:len(rest)-len(suffix)]
		return tag, tag != ""
	}
	return rest, legacyAllowed && rest != ""
}

// BootAssetsForTag returns a kernel and initramfs with the same tag and architecture.
func (r *Resolver) BootAssetsForTag(tag, arch string) (Resolution, Resolution) {
	target, err := r.resolveGuestArch(arch)
	if err != nil {
		return Resolution{Kind: "kernel", Searched: []string{}}, Resolution{Kind: "initramfs", Searched: []string{}}
	}
	tag = strings.TrimSpace(tag)
	if tag == "" {
		tag = r.KernelTag()
	}

	kernelRes := r.kernelForTag(tag, target)
	initrdRes := r.initramfsForTag(tag, target)
	if kernelRes.Found && initrdRes.Found {
		return kernelRes, initrdRes
	}

	dir := r.homeSub("kernels")
	if dir != "" {
		matches, _ := filepath.Glob(filepath.Join(dir, "vmlinuz-*"))
		for _, path := range matches {
			if !isRegularFile(path) {
				continue
			}
			candidateTag, ok := kernelTagFromName(path, target, r.legacyAssetAllowed(target))
			if !ok {
				continue
			}
			candidateInitrd := r.initramfsForTag(candidateTag, target)
			if candidateInitrd.Found {
				return Resolution{Kind: "kernel", Path: path, Source: SourceHome, Found: true, Searched: []string{path}}, candidateInitrd
			}
		}
	}
	return kernelRes, initrdRes
}

// BootAssetsForArch returns a matching boot-asset pair for the configured kernel tag.
func (r *Resolver) BootAssetsForArch(arch string) (Resolution, Resolution) {
	return r.BootAssetsForTag(r.KernelTag(), arch)
}

// KernelForTagArch resolves one kernel asset for a caller-provided initramfs.
func (r *Resolver) KernelForTagArch(tag, arch string) Resolution {
	target, err := r.resolveGuestArch(arch)
	if err != nil {
		return Resolution{Kind: "kernel", Searched: []string{}}
	}
	return r.kernelForTag(strings.TrimSpace(tag), target)
}

// Kernel resolves the configured kernel as part of a matching boot-asset pair.
func (r *Resolver) Kernel() Resolution {
	return r.KernelForArch("")
}

func (r *Resolver) KernelForArch(arch string) Resolution {
	kernelRes, _ := r.BootAssetsForArch(arch)
	return kernelRes
}

// Initramfs resolves the configured initramfs as part of a matching boot-asset pair.
func (r *Resolver) Initramfs() Resolution {
	return r.InitramfsForArch("")
}

func (r *Resolver) InitramfsForArch(arch string) Resolution {
	_, initrdRes := r.BootAssetsForArch(arch)
	return initrdRes
}

// All 返回 guest 所需的所有组件路径，供 doctor / 环境自检一次性展示。
func (r *Resolver) All() []Resolution {
	return r.AllForArch("")
}

// AllForArch 按指定客户机架构返回所有组件路径。
func (r *Resolver) AllForArch(arch string) []Resolution {
	kernelRes, initrdRes := r.BootAssetsForArch(arch)
	return []Resolution{r.QEMUBinary(arch), r.QEMUBiosForArch(arch), kernelRes, initrdRes}
}

// NormalizeArch normalizes common Go, GNU and OCI architecture spellings.
func NormalizeArch(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if strings.Contains(value, "/") {
		parts := strings.Split(value, "/")
		if (len(parts) == 2 || len(parts) == 3) && parts[0] == "linux" && parts[1] != "" && (len(parts) == 2 || parts[2] != "") {
			value = parts[1]
		}
	}
	switch value {
	case "x86_64", "x64":
		return ArchAMD64
	case "aarch64":
		return ArchARM64
	default:
		return value
	}
}

// ParseArch validates an explicitly supplied architecture. Empty and auto remain unresolved.
func ParseArch(value string) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(value))
	arch := NormalizeArch(raw)
	if arch == "" || (arch == "auto" && raw == "auto") {
		return "", nil
	}
	if arch != ArchAMD64 && arch != ArchARM64 {
		return "", fmt.Errorf("unsupported architecture %q: want amd64 or arm64", value)
	}
	return arch, nil
}

// ResolveArch resolves an architecture and uses the current host only for empty/auto.
func ResolveArch(value string) (string, error) {
	return resolveArchForHost(value, runtime.GOARCH)
}

// GuestArchExplicit reports whether PWNBOX_GUEST_ARCH contains a concrete selection.
func GuestArchExplicit() bool {
	raw := strings.TrimSpace(os.Getenv(GuestArchEnv))
	return raw != "" && !strings.EqualFold(raw, "auto")
}

// ResolveGuestArch resolves an explicit guest architecture, then PWNBOX_GUEST_ARCH,
// and finally the host architecture. An explicit empty or auto value defers to the
// environment so generic runtime builds retain host-native behavior by default.
func ResolveGuestArch(explicit ...string) (string, error) {
	value := ""
	if len(explicit) > 0 {
		value = explicit[0]
	}
	if parsed, err := ParseArch(value); err != nil {
		return "", err
	} else if parsed != "" {
		return parsed, nil
	}

	raw := strings.TrimSpace(os.Getenv(GuestArchEnv))
	if raw != "" && !strings.EqualFold(raw, "auto") {
		arch, err := ParseArch(raw)
		if err != nil || arch == "" {
			if err == nil {
				err = fmt.Errorf("architecture is required")
			}
			return "", fmt.Errorf("%s: %w", GuestArchEnv, err)
		}
		return arch, nil
	}
	return resolveArchForHost("", runtime.GOARCH)
}

func (r *Resolver) resolveGuestArch(value string) (string, error) {
	if parsed, err := ParseArch(value); err != nil {
		return "", err
	} else if parsed != "" {
		return parsed, nil
	}
	raw := strings.TrimSpace(os.Getenv(GuestArchEnv))
	if raw != "" && !strings.EqualFold(raw, "auto") {
		arch, err := ParseArch(raw)
		if err != nil || arch == "" {
			if err == nil {
				err = fmt.Errorf("architecture is required")
			}
			return "", fmt.Errorf("%s: %w", GuestArchEnv, err)
		}
		return arch, nil
	}
	return resolveArchForHost("", r.GOARCH)
}

func resolveArchForHost(value, host string) (string, error) {
	arch, err := ParseArch(value)
	if err != nil {
		return "", err
	}
	if arch != "" {
		return arch, nil
	}
	hostArch, err := ParseArch(host)
	if err != nil || hostArch == "" {
		return "", fmt.Errorf("unsupported host architecture %q: want amd64 or arm64", host)
	}
	return hostArch, nil
}

// QEMUBinaryName derives the guest QEMU executable and fails closed on unknown architectures.
func QEMUBinaryName(targetArch, hostArch string) string {
	arch, err := resolveArchForHost(targetArch, hostArch)
	if err != nil {
		return ""
	}
	if arch == ArchARM64 {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

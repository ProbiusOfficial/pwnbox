// Package paths 是 runtime 侧唯一的路径解析真源。
//
// 可执行文件、QEMU、内核与 initramfs 的位置此前分散在 qemusetup、vm、doctor、app 各处，
// 每新增一个自定义路径都要同步多处，遗漏一处即导致界面状态与命令行实际结果不一致。
// 此处将契约收敛为单一优先级链，每次解析均返回「命中来源 + 完整搜索顺序」，
// 供 `runtime doctor --json` 与桌面端环境自检直接展示，无需再推测。
//
// 优先级：环境变量覆盖 > <PWNBOX_HOME>/<组件> > <exeDir>/<组件> > 系统标准路径
package paths

import (
	"encoding/json"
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
	SourceExe    Source = "exe"    // 与 runtime 可执行文件同级（便携分发）
	SourceSystem Source = "system" // 系统标准安装位置（ProgramFiles / PATH / brew ...）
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

// QEMUDirs 返回 QEMU 可执行文件的候选目录（有序、去重）。
// 顺序与历史行为保持一致：显式覆盖 → home/qemu/bin → home/qemu/<goos>_<goarch>/bin → home/qemu
// → exeDir/qemu/bin → exeDir/qemu/<goos>_<goarch>/bin。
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
	return goos == "windows" || st.Mode()&0o111 != 0
}

// HasFirmware 判断目录是否含 QEMU 固件（x86 BIOS 或 arm64 UEFI）。
func HasFirmware(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	return isRegularFile(filepath.Join(dir, "bios-256k.bin")) ||
		isRegularFile(filepath.Join(dir, "edk2-aarch64-code.fd"))
}

// QEMUBinary 解析 qemu-system-<arch> 的完整路径。
func (r *Resolver) QEMUBinary(arch string) Resolution {
	bin := QEMUBinaryName(arch, r.GOARCH)
	names := []string{bin}
	if r.GOOS == "windows" {
		names = append(names, bin+".exe")
	}
	res := Resolution{Kind: "qemu", Searched: []string{}}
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
//   - 便携布局：候选目录是 <bundle>/qemu/bin，固件在 <bundle>/qemu/share/qemu（bin/../share/qemu）；
//   - 系统安装：候选目录就是安装根（如 ProgramFiles 下的 qemu），固件在 <root>/share。
func (r *Resolver) QEMUBios() Resolution {
	res := Resolution{Kind: "qemu-bios", Searched: []string{}}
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
		// 空目录不算命中：真正的固件目录必须含 BIOS/UEFI 固件
		if HasFirmware(clean) {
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

func archMatchesName(name, arch string, suffixes ...string) bool {
	if arch == "" {
		return true
	}
	base := filepath.Base(name)
	for _, ext := range suffixes {
		base = strings.TrimSuffix(base, ext)
	}
	if strings.HasSuffix(base, "-amd64") || strings.HasSuffix(base, "-arm64") {
		return strings.HasSuffix(base, "-"+arch)
	}
	return true
}

// Kernel 解析启动内核（兼容无架构后缀与 amd64 / arm64 后缀）。
func (r *Resolver) Kernel() Resolution {
	return r.KernelForArch("")
}

// KernelForArch 解析指定客户机架构的启动内核：优先 vmlinuz-<tag>-<arch>，
// 兼容旧版无后缀的 vmlinuz-<tag>；通配兜底跳过 .info 侧车文件、目录与其它架构。
func (r *Resolver) KernelForArch(arch string) Resolution {
	res := Resolution{Kind: "kernel", Searched: []string{}}
	tag := r.KernelTag()
	arch = NormalizeArch(arch)
	if tag != "" {
		var names []string
		if arch != "" {
			names = []string{"vmlinuz-" + tag + "-" + arch, "vmlinuz-" + tag}
		} else {
			names = []string{"vmlinuz-" + tag, "vmlinuz-" + tag + "-amd64", "vmlinuz-" + tag + "-arm64"}
		}
		for _, name := range names {
			p := r.homeSub("kernels", name)
			if p == "" {
				continue
			}
			res.Searched = append(res.Searched, p)
			if isRegularFile(p) {
				res.Path, res.Found, res.Source = p, true, SourceHome
				return res
			}
		}
	}
	// 版本目录被手工改过时，按 vmlinuz-* 兜底，避免「文件明明在却说缺内核」
	if dir := r.homeSub("kernels"); dir != "" {
		if matches, _ := filepath.Glob(filepath.Join(dir, "vmlinuz-*")); len(matches) > 0 {
			for _, m := range matches {
				if strings.HasSuffix(m, ".info") || !isRegularFile(m) || !archMatchesName(m, arch) {
					continue
				}
				res.Searched = append(res.Searched, m)
				res.Path, res.Found, res.Source = m, true, SourceHome
				return res
			}
		}
	}
	return res
}

// Initramfs 解析 initramfs（默认优先宿主架构，兼容 amd64 / arm64）。
func (r *Resolver) Initramfs() Resolution {
	return r.InitramfsForArch("")
}

// InitramfsForArch 解析指定客户机架构的 initramfs-<tag>-<arch>.img。
// Apple Silicon 跑 amd64 客户机时必须传 "amd64"，不能只看宿主 GOARCH。
func (r *Resolver) InitramfsForArch(arch string) Resolution {
	res := Resolution{Kind: "initramfs", Searched: []string{}}
	tag := r.KernelTag()
	arch = NormalizeArch(arch)
	if tag != "" {
		arches := []string{"amd64", "arm64"}
		if arch != "" {
			arches = []string{arch}
		} else if NormalizeArch(r.GOARCH) == "arm64" {
			arches = []string{"arm64", "amd64"}
		}
		for _, a := range arches {
			p := r.homeSub("initramfs", "initramfs-"+tag+"-"+a+".img")
			if p == "" {
				continue
			}
			res.Searched = append(res.Searched, p)
			if isRegularFile(p) {
				res.Path, res.Found, res.Source = p, true, SourceHome
				return res
			}
		}
	}
	if dir := r.homeSub("initramfs"); dir != "" {
		if matches, _ := filepath.Glob(filepath.Join(dir, "*.img")); len(matches) > 0 {
			for _, m := range matches {
				if !isRegularFile(m) || !archMatchesName(m, arch, ".img") {
					continue
				}
				res.Searched = append(res.Searched, m)
				res.Path, res.Found, res.Source = m, true, SourceHome
				return res
			}
		}
	}
	return res
}

// All 返回所有组件路径，供 doctor / 环境自检一次性展示。
func (r *Resolver) All() []Resolution {
	return r.AllForArch("")
}

// AllForArch 按指定客户机架构返回所有组件路径。
func (r *Resolver) AllForArch(arch string) []Resolution {
	return []Resolution{
		r.QEMUBinary(arch),
		r.QEMUBios(),
		r.KernelForArch(arch),
		r.InitramfsForArch(arch),
	}
}

// NormalizeArch 将常见架构别名（含 linux/<arch> 平台串）归一化为 amd64 / arm64。
func NormalizeArch(arch string) string {
	arch = strings.ToLower(strings.TrimSpace(arch))
	if i := strings.LastIndexByte(arch, '/'); i >= 0 {
		arch = arch[i+1:]
	}
	switch arch {
	case "x86_64", "x64":
		return "amd64"
	case "aarch64":
		return "arm64"
	default:
		return arch
	}
}

// QEMUBinaryName 由目标架构推导 QEMU 可执行文件名。
func QEMUBinaryName(targetArch, hostArch string) string {
	switch NormalizeArch(targetArch) {
	case "arm64":
		return "qemu-system-aarch64"
	case "amd64":
		return "qemu-system-x86_64"
	default:
		if NormalizeArch(hostArch) == "arm64" {
			return "qemu-system-aarch64"
		}
		return "qemu-system-x86_64"
	}
}

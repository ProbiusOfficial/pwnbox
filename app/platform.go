package main

// 平台原语：文件名、QEMU 发现、系统集成。
//
// 约定：**平台差异只在这里出现**。其它文件不写 runtime.GOOS 分支，也不写死 .exe。
// 历史教训：pwnbox.exe / runtime_windows_amd64.exe / C:\Program Files\qemu 曾经散落在
// 五六个文件里，加一个平台就要全局搜一遍。现在统一收口到这几个函数。

import (
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ---------- 可执行文件名 ----------

func isExecutableFile(path string) bool {
	return isExecutableFileFor(runtime.GOOS, path)
}

func isExecutableFileFor(goos, path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	if normalizeGOOS(goos) == "windows" {
		return true
	}
	// 一个从 Windows zip 中解出的 .exe 即使误带了执行位，也不能被 Unix
	// 的 QEMU/runtime 探测器当成本机二进制使用。
	if strings.EqualFold(filepath.Ext(path), ".exe") {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}

func normalizeGOOS(goos string) string {
	goos = strings.ToLower(strings.TrimSpace(goos))
	switch goos {
	case "win", "win32", "win64", "windows64":
		return "windows"
	case "mac", "macos", "macosx", "osx":
		return "darwin"
	default:
		return goos
	}
}

func normalizeGOARCH(goarch string) string {
	switch strings.ToLower(strings.TrimSpace(goarch)) {
	case "x86_64", "x86-64", "x64":
		return "amd64"
	case "aarch64":
		return "arm64"
	case "x86", "i386":
		return "386"
	default:
		return strings.ToLower(strings.TrimSpace(goarch))
	}
}

func exeSuffix() string {
	return exeSuffixFor(runtime.GOOS)
}

func exeSuffixFor(goos string) string {
	if normalizeGOOS(goos) == "windows" {
		return ".exe"
	}
	return ""
}

// appExeName 返回主程序文件名：Windows 需要 .exe，macOS/Linux 不带扩展名。
func appExeName() string { return appExeNameFor(runtime.GOOS) }

func appExeNameFor(goos string) string { return "pwnbox" + exeSuffixFor(goos) }

// runtimeFileName 返回 runtime 二进制名：runtime_<goos>_<goarch>[.exe]。
// 与 runtime 的发布命名保持一致，分发包把同名文件放在 app 同级即可。
func runtimeFileName() string {
	return runtimeFileNameFor(runtime.GOOS, runtime.GOARCH)
}

func runtimeFileNameFor(goos, goarch string) string {
	goos, goarch = normalizeGOOS(goos), normalizeGOARCH(goarch)
	if goos == "" || goarch == "" {
		return ""
	}
	return "runtime_" + goos + "_" + goarch + exeSuffixFor(goos)
}

// appBundlePath 返回 .app 包路径；非 macOS 或开发态直接跑二进制时返回空。
func appBundlePath() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return appBundlePathFor(runtime.GOOS, exe)
}

func appBundlePathFor(goos, exe string) string {
	if normalizeGOOS(goos) != "darwin" || strings.TrimSpace(exe) == "" {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(strings.TrimSpace(exe), "\\", "/")))
	parts := strings.Split(clean, "/")
	for i := 0; i+2 < len(parts); i++ {
		if !strings.HasSuffix(strings.ToLower(parts[i]), ".app") ||
			!strings.EqualFold(parts[i+1], "Contents") ||
			!strings.EqualFold(parts[i+2], "MacOS") {
			continue
		}
		return filepath.FromSlash(strings.Join(parts[:i+1], "/"))
	}
	return ""
}

// appExecutablePathFor 返回当前应用实际的可执行文件路径。.app 的可执行文件
// 位于 Contents/MacOS，而用户可见的安装目录是 .app 的父目录，二者不能混用。
func appExecutablePathFor(goos, exe string) string {
	if bundle := appBundlePathFor(goos, exe); bundle != "" {
		return filepath.Join(bundle, "Contents", "MacOS", bundleExecutableName(bundle))
	}
	if strings.TrimSpace(exe) == "" {
		return ""
	}
	return filepath.Clean(exe)
}

func appExecutableDirFor(goos, exe string) string {
	path := appExecutablePathFor(goos, exe)
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}

// bundledPayloadRootFor 返回完整包内可释放组件的根目录。
// macOS .app 使用 Contents/Resources/payload，Windows/Linux 保持 exe 同级布局。
func bundledPayloadRootFor(goos, exe string) string {
	exe = strings.TrimSpace(exe)
	if exe == "" {
		return ""
	}
	if bundle := appBundlePathFor(goos, exe); bundle != "" {
		return filepath.Join(bundle, "Contents", "Resources", "payload")
	}
	return filepath.Dir(filepath.Clean(exe))
}

func bundledPayloadRootForCurrent(exe string) string {
	return bundledPayloadRootFor(runtime.GOOS, exe)
}

// installDirFor 是用户/注册记录意义上的安装目录：macOS 返回 .app 的父目录，
// 裸程序返回可执行文件所在目录。runtime 等包内文件应使用 appExecutableDirFor。
func installDirFor(goos, exe string) string {
	if bundle := appBundlePathFor(goos, exe); bundle != "" {
		return filepath.Dir(bundle)
	}
	if strings.TrimSpace(exe) == "" {
		return ""
	}
	return filepath.Dir(filepath.Clean(exe))
}

func supportsInPlaceAppUpdateFor(goos, exe string) bool {
	return appBundlePathFor(goos, exe) == ""
}

func bundleExecutableNameFromInfoPlist(bundle string) string {
	data, err := os.ReadFile(filepath.Join(bundle, "Contents", "Info.plist"))
	if err != nil {
		return ""
	}
	text := string(data)
	const key = "<key>CFBundleExecutable</key>"
	idx := strings.Index(text, key)
	if idx < 0 {
		return ""
	}
	rest := text[idx+len(key):]
	start := strings.Index(rest, "<string>")
	if start < 0 {
		return ""
	}
	rest = rest[start+len("<string>"):]
	end := strings.Index(rest, "</string>")
	if end < 0 {
		return ""
	}
	name := strings.TrimSpace(html.UnescapeString(rest[:end]))
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, `/\\`) {
		return ""
	}
	if strings.EqualFold(filepath.Ext(name), ".exe") {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	if name == "" {
		return ""
	}
	return name
}

func bundleExecutableName(bundle string) string {
	fallback := appExeNameFor("darwin")
	if name := bundleExecutableNameFromInfoPlist(bundle); name != "" {
		return name
	}
	macOSDir := filepath.Join(bundle, "Contents", "MacOS")
	if isExecutableFileFor("darwin", filepath.Join(macOSDir, fallback)) {
		return fallback
	}
	entries, err := os.ReadDir(macOSDir)
	if err != nil {
		return fallback
	}
	var candidates []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "runtime_") || strings.EqualFold(filepath.Ext(name), ".exe") || !entry.Type().IsRegular() {
			continue
		}
		if isExecutableFileFor("darwin", filepath.Join(macOSDir, name)) {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	return fallback
}

func appSupportDataDirFor(goos, exe, home string) (string, bool) {
	if appBundlePathFor(goos, exe) == "" || strings.TrimSpace(home) == "" {
		return "", false
	}
	return filepath.Join(home, "Library", "Application Support", "pwnbox", dataDirName), true
}

func supportsInPlaceAppUpdate() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return supportsInPlaceAppUpdateFor(runtime.GOOS, exe)
}

func runtimeInstallDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return appExecutableDirFor(runtime.GOOS, exe)
}

func setupPathExample() string {
	if runtime.GOOS == "windows" {
		return `D:\pwnbox`
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, "pwnbox")
	}
	return filepath.Join(os.TempDir(), "pwnbox")
}

// ---------- QEMU ----------

// qemuBinaryName 返回桌面端当前客户机架构对应的 QEMU。qemu-system-* 的后缀是
// 客户机架构，不是宿主架构：Apple Silicon 跑固定 amd64 镜像时仍需要 qemu-system-x86_64。
func qemuBinaryName() string {
	return qemuBinaryNameFor(runtime.GOOS, desktopVMArch)
}

func qemuBinaryNameFor(goos, guestArch string) string {
	var name string
	switch normalizeGOARCH(guestArch) {
	case "amd64":
		name = "qemu-system-x86_64"
	case "arm64":
		name = "qemu-system-aarch64"
	default:
		return ""
	}
	return name + exeSuffixFor(goos)
}

func qemuExecutableNames() []string {
	return qemuExecutableNamesFor(runtime.GOOS)
}

func qemuExecutableNamesFor(goos string) []string {
	return []string{
		"qemu-system-x86_64" + exeSuffixFor(goos),
		"qemu-system-aarch64" + exeSuffixFor(goos),
	}
}

func qemuExecutableGlob() string { return qemuExecutableGlobFor(runtime.GOOS) }

func qemuExecutableGlobFor(goos string) string { return "qemu-system-*" + exeSuffixFor(goos) }

func bundledQEMUDirs(base string) []string {
	return bundledQEMUDirsFor(base, runtime.GOOS, runtime.GOARCH)
}

func bundledQEMUDirsFor(base, goos, goarch string) []string {
	if strings.TrimSpace(base) == "" {
		return nil
	}
	dirs := []string{filepath.Join(base, "qemu", "bin")}
	goos, goarch = normalizeGOOS(goos), normalizeGOARCH(goarch)
	if goos != "" && goarch != "" {
		dirs = append(dirs, filepath.Join(base, "qemu", goos+"_"+goarch, "bin"))
	}
	return append(dirs, filepath.Join(base, "qemu"))
}

// systemQEMUDirs 是「系统装了 QEMU」时可能出现的位置。
func systemQEMUDirs() []string {
	switch runtime.GOOS {
	case "windows":
		var dirs []string
		if v := strings.TrimSpace(os.Getenv("ProgramFiles")); v != "" {
			dirs = append(dirs, filepath.Join(v, "qemu"))
		}
		if v := strings.TrimSpace(os.Getenv("ProgramFiles(x86)")); v != "" {
			dirs = append(dirs, filepath.Join(v, "qemu"))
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

// ---------- 路径与系统集成 ----------

// samePath 判断两个路径是否指向同一位置。Windows 忽略大小写，Unix 不忽略。
func samePath(a, b string) bool {
	return samePathFor(runtime.GOOS, a, b)
}

func samePathFor(goos, a, b string) bool {
	if normalizeGOOS(goos) == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// openInFileManager 用系统文件管理器打开目录。
func openInFileManager(dir string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("explorer.exe", dir).Start()
	case "darwin":
		return exec.Command("open", dir).Start()
	default:
		return exec.Command("xdg-open", dir).Start()
	}
}

// openPathWithDefaultApp 用系统默认程序打开文件或 URL。
func openPathWithDefaultApp(path string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", path).Start()
	case "darwin":
		return exec.Command("open", path).Start()
	default:
		return exec.Command("xdg-open", path).Start()
	}
}

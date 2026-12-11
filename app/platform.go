package main

// 平台原语：文件名、QEMU 发现、系统集成。
//
// 约定：**平台差异只在这里出现**。其它文件不写 runtime.GOOS 分支，也不写死 .exe。
// 历史教训：pwnbox.exe / runtime_windows_amd64.exe / C:\Program Files\qemu 曾经散落在
// 五六个文件里，加一个平台就要全局搜一遍。现在统一收口到这几个函数。

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// ---------- 可执行文件名 ----------

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || st.Mode().Perm()&0o111 != 0
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// appExeName 返回主程序文件名：Windows 需要 .exe，macOS/Linux 不带扩展名。
func appExeName() string { return "pwnbox" + exeSuffix() }

// runtimeFileName 返回 runtime 二进制名：runtime_<goos>_<goarch>[.exe]。
// 与 runtime 的发布命名保持一致，分发包把同名文件放在 app 同级即可。
func runtimeFileName() string {
	return "runtime_" + runtime.GOOS + "_" + runtime.GOARCH + exeSuffix()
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
	if goos != "darwin" || strings.TrimSpace(exe) == "" {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(exe))
	const marker = ".app/Contents/MacOS/"
	if idx := strings.Index(clean, marker); idx > 0 {
		return filepath.FromSlash(clean[:idx+len(".app")])
	}
	return ""
}

func appSupportDataDirFor(goos, exe, home string) (string, bool) {
	if appBundlePathFor(goos, exe) == "" || strings.TrimSpace(home) == "" {
		return "", false
	}
	return filepath.Join(home, "Library", "Application Support", "pwnbox", dataDirName), true
}

func supportsInPlaceAppUpdate() bool {
	return appBundlePath() == ""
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
	if desktopVMArch == "arm64" {
		return "qemu-system-aarch64" + exeSuffix()
	}
	return "qemu-system-x86_64" + exeSuffix()
}

func qemuExecutableNames() []string {
	return []string{"qemu-system-x86_64" + exeSuffix(), "qemu-system-aarch64" + exeSuffix()}
}

func qemuExecutableGlob() string { return "qemu-system-*" + exeSuffix() }

func bundledQEMUDirs(base string) []string {
	if strings.TrimSpace(base) == "" {
		return nil
	}
	return []string{
		filepath.Join(base, "qemu", "bin"),
		filepath.Join(base, "qemu", runtime.GOOS+"_"+runtime.GOARCH, "bin"),
		filepath.Join(base, "qemu"),
	}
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
	if runtime.GOOS == "windows" {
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

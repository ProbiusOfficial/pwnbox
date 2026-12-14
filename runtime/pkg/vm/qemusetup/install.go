package qemusetup

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/paths"
	sysprocess "pwnbox/runtime/pkg/sys/process"
)

// EnsureQEMU 确保 QEMU 可用，不可用时交互式引导安装
// 返回 qemu-system 二进制路径
func EnsureQEMU(targetArch string) (string, error) {
	arch, err := paths.ResolveGuestArch(targetArch)
	if err != nil {
		return "", fmt.Errorf("resolve guest architecture: %w", err)
	}
	bin := qemuBinaryName(arch)

	if p, ok := tryFindQEMUBinary(bin); ok {
		return p, nil
	}
	if gbconfig.OfflineMode() {
		return "", fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): %s is not installed", bin)
	}

	// 非交互环境（daemon 等）无法提示安装，直接报错，避免 sudo 挂起等待密码
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("%s not found, install it and retry", bin)
	}

	choices := currentQEMUInstallChoices(bin)
	if len(choices) == 0 {
		return "", fmt.Errorf("no supported QEMU installer for %s/%s guest %s", runtime.GOOS, runtime.GOARCH, bin)
	}
	fmt.Fprintf(os.Stderr, "QEMU (%s) not found. Choose installation method:\n", bin)
	for i, choice := range choices {
		fmt.Fprintf(os.Stderr, "  [%d] %s\n", i+1, choice.label)
	}
	fmt.Fprintf(os.Stderr, "  [%d] Skip (I'll install it myself)\n", len(choices)+1)
	fmt.Fprintf(os.Stderr, "Choice [1-%d] (default 1): ", len(choices)+1)

	reader := bufio.NewReader(os.Stdin)
	answer, _ := reader.ReadString('\n')
	answer = strings.TrimSpace(answer)
	if answer == "" {
		answer = "1"
	}
	selection, err := strconv.Atoi(answer)
	if err != nil || selection < 1 || selection > len(choices)+1 {
		return "", fmt.Errorf("invalid choice: %s", answer)
	}
	if selection == len(choices)+1 {
		return "", fmt.Errorf("QEMU not installed, install it and retry")
	}
	switch choices[selection-1].method {
	case qemuInstallPackageManager:
		return installViaPackageManager(bin)
	case qemuInstallPrebuilt:
		return downloadPrebuilt(bin)
	default:
		return "", fmt.Errorf("unsupported installer choice: %s", choices[selection-1].method)
	}
}

// tryFindQEMUBinary 在 bundled/home QEMU、旧版 ~/.helloctf/bin、PATH、Windows 默认安装目录中查找 QEMU（不触发安装）。
func tryFindQEMUBinary(bin string) (string, bool) {
	if strings.TrimSpace(bin) == "" {
		return "", false
	}
	for _, dir := range bundledQEMUDirs() {
		if p := executableInDir(dir, bin); p != "" {
			return p, true
		}
	}
	// 兼容旧版 downloadPrebuilt 落在 <PWNBOX_HOME>/bin 的布局，并优先于系统 PATH。
	if p := executableInDir(localBinDir(), bin); p != "" {
		return p, true
	}
	if path := findExecutable(bin); path != "" {
		return path, true
	}
	if runtime.GOOS == "windows" {
		if p := findQEMUInWindowsProgramFiles(bin); p != "" {
			return p, true
		}
	}
	return "", false
}

func findExecutable(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	for _, dir := range executableSearchDirs() {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && (runtime.GOOS == "windows" || st.Mode()&0111 != 0) {
			return p
		}
	}
	return ""
}

func executableSearchDirs() []string {
	seen := make(map[string]struct{})
	var dirs []string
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
		dirs = append(dirs, clean)
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		add(dir)
	}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		add("/opt/homebrew/bin")
		add("/opt/homebrew/sbin")
		add("/usr/local/bin")
		add("/usr/local/sbin")
		add("/opt/local/bin")
		add("/opt/local/sbin")
		add(filepath.Join(home, ".local", "bin"))
	case "linux":
		add("/home/linuxbrew/.linuxbrew/bin")
		add("/home/linuxbrew/.linuxbrew/sbin")
		add("/usr/local/bin")
		add("/usr/local/sbin")
		add("/usr/bin")
		add("/bin")
		add("/usr/sbin")
		add("/sbin")
		add("/snap/bin")
		add("/var/lib/flatpak/exports/bin")
		add(filepath.Join(home, ".local", "bin"))
	case "windows":
		add(filepath.Join(os.Getenv("ProgramFiles"), "qemu"))
		add(filepath.Join(os.Getenv("ProgramFiles(x86)"), "qemu"))
		add(filepath.Join(os.Getenv("LocalAppData"), "Programs", "qemu"))
	}
	return dirs
}

// findQEMUInWindowsProgramFiles 检测 winget/官方安装包常见路径（安装器常不把 qemu 加入 PATH）。
func findQEMUInWindowsProgramFiles(bin string) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	var dirs []string
	for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if v := strings.TrimSpace(base); v != "" {
			dirs = append(dirs, filepath.Join(v, "qemu"))
		}
	}
	if v := strings.TrimSpace(os.Getenv("LocalAppData")); v != "" {
		dirs = append(dirs, filepath.Join(v, "Programs", "qemu"))
	}
	for _, dir := range dirs {
		if p := executableInDir(dir, bin); p != "" {
			return p
		}
	}
	return ""
}

// bundledQEMUDirs 返回随包/随 home 携带的 QEMU 目录。
// 真正的顺序定义在 pkg/paths（唯一真源），这里只做转手，
// 避免「app 侧按一个布局落盘、runtime 按另一个布局找」的历史问题再次出现。
func bundledQEMUDirs() []string {
	return paths.New().QEMUDirs()
}

func executableInDir(dir, bin string) string {
	names := []string{bin}
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(bin), ".exe") {
		names = append(names, bin+".exe")
	}
	for _, name := range names {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && (runtime.GOOS == "windows" || st.Mode()&0111 != 0) {
			return p
		}
	}
	return ""
}

func qemuBinaryName(targetArch string) string {
	arch, err := paths.ResolveGuestArch(targetArch)
	if err != nil {
		return ""
	}
	return paths.QEMUBinaryName(arch, runtime.GOARCH)
}

type qemuInstallMethod string

const (
	qemuInstallPackageManager qemuInstallMethod = "package-manager"
	qemuInstallPrebuilt       qemuInstallMethod = "prebuilt"
)

type qemuInstallChoice struct {
	method qemuInstallMethod
	label  string
}

func packageManagerCapabilityName() string {
	switch runtime.GOOS {
	case "darwin":
		if findExecutable("brew") != "" {
			return "brew install qemu"
		}
	case "linux":
		if findExecutable("apt") != "" {
			return "apt install qemu-system"
		}
		if findExecutable("dnf") != "" {
			return "dnf install qemu-system"
		}
		if findExecutable("pacman") != "" {
			return "pacman -S qemu-full"
		}
	case "windows":
		if findExecutable("choco") != "" {
			return "choco install qemu"
		}
		if findExecutable("winget") != "" {
			return "winget install SoftwareFreedomConservancy.QEMU"
		}
	}
	return ""
}

func qemuInstallChoicesFor(packageManager string, prebuiltAvailable, offline bool) []qemuInstallChoice {
	if offline {
		return nil
	}
	var choices []qemuInstallChoice
	if packageManager != "" {
		choices = append(choices, qemuInstallChoice{method: qemuInstallPackageManager, label: "Package manager (" + packageManager + ")"})
	}
	if prebuiltAvailable {
		choices = append(choices, qemuInstallChoice{method: qemuInstallPrebuilt, label: "Download prebuilt component to ~/.helloctf/qemu/"})
	}
	return choices
}

func currentQEMUInstallChoices(bin string) []qemuInstallChoice {
	_, prebuiltErr := currentPrebuiltComponent(bin)
	return qemuInstallChoicesFor(packageManagerCapabilityName(), prebuiltErr == nil, gbconfig.OfflineMode())
}

func packageManagerName() string {
	switch runtime.GOOS {
	case "darwin":
		return "brew install qemu"
	case "linux":
		if findExecutable("apt") != "" {
			return "sudo apt install qemu-system"
		}
		if findExecutable("dnf") != "" {
			return "sudo dnf install qemu-system-aarch64 qemu-system-x86"
		}
		if findExecutable("pacman") != "" {
			return "sudo pacman -S qemu-full"
		}
		return "apt/dnf/pacman install qemu"
	case "windows":
		return "choco install qemu (or winget install SoftwareFreedomConservancy.QEMU)"
	default:
		return "package manager"
	}
}

func localBinDir() string {
	return filepath.Join(gbconfig.BaseDir(), "bin")
}

// ResolveQEMUPath 在 bundled/home QEMU、旧版 ~/.helloctf/bin、PATH 与平台默认目录中查找 QEMU，不触发安装。
func ResolveQEMUPath(targetArch string) (string, error) {
	arch, err := paths.ResolveGuestArch(targetArch)
	if err != nil {
		return "", fmt.Errorf("resolve guest architecture: %w", err)
	}
	bin := qemuBinaryName(arch)
	if p, ok := tryFindQEMUBinary(bin); ok {
		return p, nil
	}
	return "", fmt.Errorf("%s not found", bin)
}

// ResolveQEMUImgPath 查找 qemu-img（随 qemu-system 一起安装）。
func ResolveQEMUImgPath() (string, error) {
	if p, ok := tryFindQEMUBinary("qemu-img"); ok {
		return p, nil
	}
	return "", fmt.Errorf("qemu-img not found")
}

func installViaPackageManager(bin string) (string, error) {
	if gbconfig.OfflineMode() {
		return "", fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): package manager was not started")
	}
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "darwin":
		fmt.Fprintf(os.Stderr, "Running: brew install qemu\n")
		brew := findExecutable("brew")
		if brew == "" {
			return "", fmt.Errorf("brew not found; install QEMU manually or add Homebrew to PATH (common paths: /opt/homebrew/bin, /usr/local/bin)")
		}
		cmd = exec.Command(brew, "install", "qemu")
	case "linux":
		if apt := findExecutable("apt"); apt != "" {
			fmt.Fprintf(os.Stderr, "Running: sudo apt install -y qemu-system\n")
			cmd = exec.Command(findExecutableOrName("sudo"), apt, "install", "-y", "qemu-system")
		} else if dnf := findExecutable("dnf"); dnf != "" {
			fmt.Fprintf(os.Stderr, "Running: sudo dnf install -y qemu-system-aarch64 qemu-system-x86\n")
			cmd = exec.Command(findExecutableOrName("sudo"), dnf, "install", "-y", "qemu-system-aarch64", "qemu-system-x86-core")
		} else if pacman := findExecutable("pacman"); pacman != "" {
			fmt.Fprintf(os.Stderr, "Running: sudo pacman -S --noconfirm qemu-full\n")
			cmd = exec.Command(findExecutableOrName("sudo"), pacman, "-S", "--noconfirm", "qemu-full")
		} else {
			return "", fmt.Errorf("no supported package manager found (apt/dnf/pacman)")
		}
	case "windows":
		if choco := findExecutable("choco"); choco != "" {
			fmt.Fprintf(os.Stderr, "Running: choco install qemu\n")
			cmd = exec.Command(choco, "install", "qemu", "-y")
		} else if winget := findExecutable("winget"); winget != "" {
			fmt.Fprintf(os.Stderr, "Running: winget install SoftwareFreedomConservancy.QEMU\n")
			cmd = exec.Command(winget, "install", "SoftwareFreedomConservancy.QEMU")
		} else {
			return "", fmt.Errorf("no package manager found (choco/winget), use option [2] to download")
		}
	default:
		return "", fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}

	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	sysprocess.SetHidden(cmd)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("install failed: %w", err)
	}

	// 安装器可能未把 QEMU 写入当前会话 PATH，直接再解析一次（含 Program Files）
	if p, ok := tryFindQEMUBinary(bin); ok {
		return p, nil
	}
	return "", fmt.Errorf("QEMU installed but %s not found (not in PATH and not under Program Files\\qemu; restart the terminal or add QEMU to PATH)", bin)
}

func findExecutableOrName(name string) string {
	if p := findExecutable(name); p != "" {
		return p
	}
	return name
}

func downloadPrebuilt(bin string) (string, error) {
	return downloadPrebuiltComponent(bin)
}

func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, 0o755)
}

// bottleURL retains the historical helper name while resolving the locked component asset.
func bottleURL() string {
	component, err := currentPrebuiltComponent(qemuBinaryName(""))
	if err != nil {
		return ""
	}
	return prebuiltComponentURL(component)
}

// bottleSHA256 returns the checksum from the embedded component lock.
func bottleSHA256() string {
	component, err := currentPrebuiltComponent(qemuBinaryName(""))
	if err != nil {
		return ""
	}
	return component.Archive.SHA256
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func downloadFile(url, dest string) error {
	if gbconfig.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): QEMU download required from %s", url)
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "pwnbox-runtime/1.0")
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()

	total := resp.ContentLength
	written := int64(0)
	buf := make([]byte, 32*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			written += int64(n)
			if total > 0 {
				fmt.Fprintf(os.Stderr, "\r  %.1fMB / %.1fMB (%.0f%%)",
					float64(written)/(1024*1024), float64(total)/(1024*1024),
					float64(written)/float64(total)*100)
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
	}
	fmt.Fprintf(os.Stderr, " done\n")
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

// SupportsVirtio9p 检测 QEMU 是否包含 virtio-9p（与 -fsdev 同源；Windows 精简构建常二者皆无）。
func SupportsVirtio9p(qemu string) bool {
	cmd := exec.Command(qemu, "-device", "help")
	sysprocess.SetHidden(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "virtio-9p-pci")
}

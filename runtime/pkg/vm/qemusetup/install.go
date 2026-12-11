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
	arch, err := paths.ResolveArch(targetArch)
	if err != nil {
		return "", fmt.Errorf("resolve guest architecture: %w", err)
	}
	bin := qemuBinaryName(arch)

	if p, ok := tryFindQEMUBinary(bin); ok {
		return p, nil
	}

	// 非交互环境（daemon 等）无法提示安装，直接报错，避免 sudo 挂起等待密码
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", fmt.Errorf("%s not found, install it and retry", bin)
	}

	// 3. 交互式安装
	fmt.Fprintf(os.Stderr, "QEMU (%s) not found. Choose installation method:\n", bin)
	fmt.Fprintf(os.Stderr, "  [1] Package manager (%s)\n", packageManagerName())
	fmt.Fprintf(os.Stderr, "  [2] Download prebuilt binary to ~/.helloctf/bin/\n")
	fmt.Fprintf(os.Stderr, "  [3] Skip (I'll install it myself)\n")
	fmt.Fprintf(os.Stderr, "Choice [1/2/3] (default 1): ")

	reader := bufio.NewReader(os.Stdin)
	choice, _ := reader.ReadString('\n')
	choice = strings.TrimSpace(choice)

	switch choice {
	case "", "1":
		return installViaPackageManager(bin)
	case "2":
		return downloadPrebuilt(bin)
	case "3":
		return "", fmt.Errorf("QEMU not installed, install it and retry")
	default:
		return "", fmt.Errorf("invalid choice: %s", choice)
	}
}

// tryFindQEMUBinary 在 bundled QEMU、~/.helloctf/bin、PATH、Windows 默认安装目录中查找 QEMU（不触发安装）。
func tryFindQEMUBinary(bin string) (string, bool) {
	if strings.TrimSpace(bin) == "" {
		return "", false
	}
	for _, dir := range bundledQEMUDirs() {
		if p := executableInDir(dir, bin); p != "" {
			return p, true
		}
	}
	// downloadPrebuilt 落在 <PWNBOX_HOME>/bin：优先于系统 PATH，避免下次启动悄悄换用另一份 QEMU。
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
	return paths.QEMUBinaryName(targetArch, runtime.GOARCH)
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

// ResolveQEMUPath 在 bundled QEMU、PATH、平台默认目录、~/.helloctf/bin 中查找 QEMU，不触发安装。
func ResolveQEMUPath(targetArch string) (string, error) {
	arch, err := paths.ResolveArch(targetArch)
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
		} else {
			return "", fmt.Errorf("no supported package manager found (apt/dnf)")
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
	url := bottleURL()
	if url == "" {
		return "", fmt.Errorf("no prebuilt binary available for %s/%s", runtime.GOOS, runtime.GOARCH)
	}

	fmt.Fprintf(os.Stderr, "Downloading QEMU from %s...\n", url)

	binDir := localBinDir()
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", fmt.Errorf("create bin dir: %w", err)
	}

	// 下载 bottle tar.gz
	tmp, err := os.CreateTemp(binDir, ".qemu-bottle-*.tar.gz")
	if err != nil {
		return "", fmt.Errorf("create temp archive: %w", err)
	}
	tmpFile := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpFile)
	if err := downloadFile(url, tmpFile); err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}

	// 完整性校验：bottle sha256 来自 Homebrew 官方 formula/manifest（见 bottleSHA256）
	if want := bottleSHA256(); want != "" {
		got, err := fileSHA256(tmpFile)
		if err != nil {
			return "", fmt.Errorf("checksum failed: %w", err)
		}
		if !strings.EqualFold(got, want) {
			return "", fmt.Errorf("checksum mismatch: got sha256 %s, want %s (refusing to extract)", got, want)
		}
		fmt.Fprintf(os.Stderr, "Checksum OK: %s\n", got)
	}

	// 解压 — bottle 结构是 qemu/{version}/bin/{qemu-system-*,qemu-img}
	fmt.Fprintf(os.Stderr, "Extracting...\n")
	extractDir, err := os.MkdirTemp(binDir, ".qemu-extract-*")
	if err != nil {
		return "", fmt.Errorf("create extract dir: %w", err)
	}
	defer os.RemoveAll(extractDir)

	tarCmd := exec.Command("tar", "xzf", tmpFile, "-C", extractDir)
	sysprocess.SetHidden(tarCmd)
	if err := tarCmd.Run(); err != nil {
		return "", fmt.Errorf("extract failed: %w", err)
	}

	found := false
	var copyErr error
	walkErr := filepath.Walk(extractDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		name := info.Name()
		if !strings.HasPrefix(name, "qemu-system-") && name != "qemu-img" {
			return nil
		}
		dst := filepath.Join(binDir, name)
		if err := copyExecutable(path, dst); err != nil {
			if name == bin || copyErr == nil {
				copyErr = fmt.Errorf("install %s: %w", name, err)
			}
			return nil
		}
		if name == bin {
			found = true
		}
		return nil
	})
	if walkErr != nil {
		return "", fmt.Errorf("scan extracted package: %w", walkErr)
	}
	if copyErr != nil {
		return "", copyErr
	}
	if !found {
		return "", fmt.Errorf("%s not found in downloaded package", bin)
	}

	result := filepath.Join(binDir, bin)
	fmt.Fprintf(os.Stderr, "Installed: %s\n", result)
	return result, nil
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

// bottleURL 返回当前平台的预编译 QEMU 下载 URL
func bottleURL() string {
	brewBase := "https://mirrors.tuna.tsinghua.edu.cn/homebrew-bottles"
	brewVer := "10.2.2"

	switch {
	case runtime.GOOS == "darwin" && runtime.GOARCH == "arm64":
		return fmt.Sprintf("%s/qemu-%s.arm64_sonoma.bottle.tar.gz", brewBase, brewVer)
	case runtime.GOOS == "darwin" && runtime.GOARCH == "amd64":
		return fmt.Sprintf("%s/qemu-%s.sonoma.bottle.tar.gz", brewBase, brewVer)
	case runtime.GOOS == "linux" && runtime.GOARCH == "arm64":
		return fmt.Sprintf("%s/qemu-%s.arm64_linux.bottle.tar.gz", brewBase, brewVer)
	case runtime.GOOS == "linux" && runtime.GOARCH == "amd64":
		return fmt.Sprintf("%s/qemu-%s.x86_64_linux.bottle.tar.gz", brewBase, brewVer)
	case runtime.GOOS == "windows":
		// Windows 官方安装包是 NSIS .exe，downloadPrebuilt 一律按 tar.gz 解压，无法处理，
		// 禁用该下载选项（返回空串，调用方提示无预编译包，走包管理器安装）。
		return ""
	default:
		return ""
	}
}

// bottleSHA256 返回 bottleURL 对应文件的官方 sha256。
// 数值与 Homebrew 官方 qemu 10.2.2 bottle 一致（homebrew-core formula qemu.rb @
// bottle 提交 e73b1ef1ab12，并经 ghcr.io homebrew/core/qemu:10.2.2 manifest 的
// sh.brew.bottle.digest 逐项复核）。
func bottleSHA256() string {
	switch {
	case runtime.GOOS == "darwin" && runtime.GOARCH == "arm64":
		return "2836694e064b7cc91791fda8d308e0c3ddf4b4b9f3f203ae6c09244e42785dce"
	case runtime.GOOS == "darwin" && runtime.GOARCH == "amd64":
		return "af1bfa5c635c5b301abc5e20052e011cd6cb5cc314316be825c4332e273d9cd3"
	case runtime.GOOS == "linux" && runtime.GOARCH == "arm64":
		return "3809de28901911abb6c0aa1acb4b90d29d7a86c70a414ee47d6a682502713d7b"
	case runtime.GOOS == "linux" && runtime.GOARCH == "amd64":
		return "04919790dfaae36a079f7efd839ab99fd45fd71479f246756b52dd7b0b656a66"
	default:
		return ""
	}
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

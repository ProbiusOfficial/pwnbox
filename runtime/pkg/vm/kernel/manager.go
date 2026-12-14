package kernel

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/paths"
)

const DefaultVersion = "6.12-lts"

// Manager 内核管理器
type Manager struct {
	kernelDir string
	mirror    string // 镜像站地址
}

// NewManager 创建内核管理器
func NewManager(kernelDir string) (*Manager, error) {
	if kernelDir == "" {
		kernelDir = filepath.Join(gbconfig.BaseDir(), "kernels")
	}

	if err := os.MkdirAll(kernelDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create kernel directory: %w", err)
	}

	return &Manager{
		kernelDir: kernelDir,
		mirror:    strings.TrimSpace(os.Getenv("PWNBOX_ALPINE_MIRROR")),
	}, nil
}

// getMirrors 获取镜像站列表（首选 + 默认）
func (m *Manager) getMirrors() []Mirror {
	if m.mirror != "" {
		// 首选镜像站放第一个，其余作为 fallback
		mirrors := []Mirror{{Name: "preferred", URL: m.mirror}}
		for _, dm := range DefaultMirrors {
			if dm.URL != m.mirror {
				mirrors = append(mirrors, dm)
			}
		}
		return mirrors
	}
	return DefaultMirrors
}

// knownVersions 已知的内核版本映射
// Alpine 版本 -> 内核系列
var knownVersions = []struct {
	version   string
	alpineVer string
	series    string
}{
	{"6.18-lts", "v3.23", "6.18"},
	{"6.12-lts", "v3.22", "6.12"},
	{"6.12-lts-v3.21", "v3.21", "6.12"},
	{"6.6-lts-v3.20", "v3.20", "6.6"},
	{"6.6-lts", "v3.19", "6.6"},
	{"6.1-lts", "v3.18", "6.1"},
	{"5.15-lts", "v3.17", "5.15"},
}

func resolveKernelArch(overrides []string) (string, error) {
	value := ""
	if len(overrides) > 0 {
		value = overrides[0]
	}
	return paths.ResolveGuestArch(value)
}

// Download 下载指定版本的内核（arch 为空时使用 PWNBOX_GUEST_ARCH，未设置则回退 host）
func (m *Manager) Download(ctx context.Context, version string, archOverride ...string) error {
	idx, ok := findVersion(version)
	if !ok {
		return fmt.Errorf("unknown kernel version: %s, available: %v", version, availableVersionNames())
	}
	target := &knownVersions[idx]

	// 所有架构的内核都用 version-arch 命名。
	archName, err := resolveKernelArch(archOverride)
	if err != nil {
		return fmt.Errorf("resolve kernel architecture: %w", err)
	}
	kernelPath := m.getKernelPath(version + "-" + archName)

	if _, err := os.Stat(kernelPath); err == nil {
		return fmt.Errorf("kernel %s already downloaded at %s", version, kernelPath)
	}
	if gbconfig.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): kernel %s for %s is not available at %s", version, archName, kernelPath)
	}

	// 1. 查找 APK 包名并下载（多镜像站 fallback）
	arch := goArchToAlpine(archName)

	tmpApk := filepath.Join(m.kernelDir, "kernel.apk.tmp")

	mirrors := m.getMirrors()
	if m.mirror == "" {
		mirrors = PreferMirror(mirrors, SelectFastestMirror(ctx, mirrors))
	}
	usedMirror, err := TryMirrors(ctx, mirrors, func(mirrorURL string) error {
		apkName, err := m.findApkNameFrom(ctx, mirrorURL, target.alpineVer, arch, target.series)
		if err != nil {
			return err
		}
		apkURL := fmt.Sprintf("%s/%s/main/%s/%s", mirrorURL, target.alpineVer, arch, apkName)
		fmt.Printf("  Downloading %s from %s\n", apkName, mirrorURL)
		return m.downloadFile(ctx, apkURL, tmpApk)
	})
	if err != nil {
		return fmt.Errorf("failed to download kernel from all mirrors: %w", err)
	}
	defer os.Remove(tmpApk)
	fmt.Printf("  Using mirror: %s\n", usedMirror.Name)

	// 3. 从 APK 中提取 vmlinuz
	fmt.Printf("  Extracting vmlinuz...\n")
	fullVersion, err := m.extractVmlinuz(tmpApk, kernelPath)
	if err != nil {
		os.Remove(kernelPath)
		return fmt.Errorf("extract failed: %w", err)
	}

	// 4. 保存版本信息
	os.WriteFile(m.getInfoPath(version), []byte(fullVersion), 0644)

	// 5. 验证
	info, err := os.Stat(kernelPath)
	if err != nil {
		return fmt.Errorf("kernel file not found after extraction")
	}

	fmt.Printf("  Kernel %s (%s) saved: %s (%.1f MB)\n", version, fullVersion, kernelPath, float64(info.Size())/(1024*1024))
	return nil
}

func validAPKFilename(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid APK filename %q", name)
	}
	if filepath.IsAbs(name) || filepath.VolumeName(name) != "" || (len(name) >= 2 && name[1] == ':') {
		return fmt.Errorf("invalid APK filename %q: absolute and volume paths are not allowed", name)
	}
	if !strings.HasSuffix(name, ".apk") {
		return fmt.Errorf("invalid APK filename %q: expected .apk suffix", name)
	}
	return nil
}

// findApkNameFrom 从指定镜像站索引页查找 linux-virt APK 包名
func (m *Manager) findApkNameFrom(ctx context.Context, mirrorURL, alpineVer, arch, series string) (string, error) {
	if gbconfig.OfflineMode() {
		return "", fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): kernel package index was not cached")
	}
	indexURL := fmt.Sprintf("%s/%s/main/%s/", mirrorURL, alpineVer, arch)

	req, err := http.NewRequestWithContext(ctx, "GET", indexURL, nil)
	if err != nil {
		return "", err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch index: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	// 在 HTML 中查找 linux-virt-<series>.xxx.apk
	content := string(body)
	prefix := fmt.Sprintf("linux-virt-%s.", series)

	for _, line := range strings.Split(content, "\"") {
		if strings.HasPrefix(line, prefix) && strings.HasSuffix(line, ".apk") && !strings.Contains(line, "-dev") {
			if err := validAPKFilename(line); err != nil {
				return "", fmt.Errorf("invalid APK index entry at %s: %w", indexURL, err)
			}
			return line, nil
		}
	}

	return "", fmt.Errorf("linux-virt package for series %s not found at %s", series, indexURL)
}

// extractVmlinuz 从 APK (tar.gz) 中提取 vmlinuz-virt
func (m *Manager) extractVmlinuz(apkPath, destPath string) (string, error) {
	f, err := os.Open(apkPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("not a gzip file: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	fullVersion := ""

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}

		name := hdr.Name
		// 查找 boot/vmlinuz-virt 或 boot/vmlinuz-*
		if strings.HasPrefix(name, "boot/vmlinuz") {
			out, err := os.Create(destPath)
			if err != nil {
				return "", err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return "", err
			}
			out.Close()

			// 从文件名提取版本号: boot/vmlinuz-virt -> 从 config 文件获取
			// 或者从包名推断
			fullVersion = strings.TrimPrefix(name, "boot/vmlinuz-")
		}

		// 查找 lib/modules/<version> 来获取精确版本号
		if strings.HasPrefix(name, "lib/modules/") {
			rest := strings.TrimPrefix(name, "lib/modules/")
			if i := strings.IndexByte(rest, '/'); i > 0 {
				rest = rest[:i]
			}
			rest = strings.TrimSuffix(rest, "/")
			if rest != "" && strings.ContainsAny(rest, "0123456789") {
				fullVersion = rest
			}
		}
	}

	if _, err := os.Stat(destPath); err != nil {
		return "", fmt.Errorf("vmlinuz not found in APK")
	}

	return fullVersion, nil
}

// GetKernelPath 获取内核路径（arch 为空时使用 guest 架构）
func (m *Manager) GetKernelPath(version string, archOverride ...string) (string, error) {
	archName, err := resolveKernelArch(archOverride)
	if err != nil {
		return "", fmt.Errorf("resolve kernel architecture: %w", err)
	}
	name := version + "-" + archName

	path := m.getKernelPath(name)
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return "", fmt.Errorf("kernel %s not found", name)
	}
	return path, nil
}

func (m *Manager) getKernelPath(version string) string {
	return filepath.Join(m.kernelDir, fmt.Sprintf("vmlinuz-%s", version))
}

func (m *Manager) getInfoPath(version string) string {
	return filepath.Join(m.kernelDir, fmt.Sprintf("vmlinuz-%s.info", version))
}

func (m *Manager) downloadFile(ctx context.Context, url, dest string) error {
	if gbconfig.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): kernel download required from %s", url)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s from %s", resp.Status, url)
	}

	out, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, resp.Body)
	return err
}

func goArchToAlpine(goarch string) string {
	switch paths.NormalizeArch(goarch) {
	case paths.ArchARM64:
		return "aarch64"
	case paths.ArchAMD64:
		return "x86_64"
	default:
		return ""
	}
}

func availableVersionNames() []string {
	var names []string
	for _, kv := range knownVersions {
		names = append(names, kv.version)
	}
	return names
}

// findVersion 查找 knownVersions 中匹配的条目。
func findVersion(version string) (idx int, ok bool) {
	for i := range knownVersions {
		if knownVersions[i].version == version {
			return i, true
		}
	}
	return -1, false
}

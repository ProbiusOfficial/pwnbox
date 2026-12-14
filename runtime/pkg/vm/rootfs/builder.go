package rootfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/paths"
	"pwnbox/runtime/pkg/vm/kernel"
)

const initramfsBuildVersion = "helloctf-rootfs-v11-exec-env"

type initramfsBuildStamp struct {
	Version             string   `json:"version"`
	Arch                string   `json:"arch"`
	KernelVersion       string   `json:"kernel_version"`
	KernelModuleVersion string   `json:"kernel_module_version"`
	GuestAgentSHA       string   `json:"guest_agent_sha256"`
	NeededModules       []string `json:"needed_modules"`
}

// BuildConfig 构建配置
type BuildConfig struct {
	Arch          string // "arm64" or "amd64"
	KernelVersion string // e.g. "6.6-lts" → Alpine v3.19
	GuestAgentBin []byte // 预编译的 guest-agent 二进制（从 embed 获取）
	OutputPath    string // 输出 initramfs.img 路径
	Mirror        string // Alpine 镜像源
	ForceRebuild  bool   // 强制重建
	NoCache       bool   // 不使用下载缓存
}

// alpineVersion 内核版本到 Alpine 版本的映射
// 返回 (kernelAlpine: 内核 APK 源, pkgAlpine: containerd 等包源, rootfsAlpine: minirootfs 源)
func alpineVersion(kernelVer string) (kernelAlpine, pkgAlpine, rootfsAlpine string) {
	switch {
	case strings.HasPrefix(kernelVer, "6.18"):
		return "v3.23", "v3.23", "v3.23"
	case strings.HasPrefix(kernelVer, "6.12"):
		// 6.12-lts 默认用 v3.22，6.12-lts-v3.21 用 v3.21
		if strings.Contains(kernelVer, "v3.21") {
			return "v3.21", "v3.21", "v3.21"
		}
		return "v3.22", "v3.22", "v3.22"
	case strings.HasPrefix(kernelVer, "6.6"):
		if strings.Contains(kernelVer, "v3.20") {
			return "v3.20", "v3.20", "v3.20"
		}
		return "v3.19", "v3.21", "v3.19"
	case strings.HasPrefix(kernelVer, "6.1"):
		return "v3.18", "v3.21", "v3.18"
	case strings.HasPrefix(kernelVer, "5.15"):
		return "v3.17", "v3.21", "v3.17"
	default:
		return "v3.23", "v3.23", "v3.23"
	}
}

// goArch 转换为 Alpine 架构名。
func alpineArch(arch string) string {
	switch paths.NormalizeArch(arch) {
	case paths.ArchARM64:
		return "aarch64"
	case paths.ArchAMD64:
		return "x86_64"
	default:
		return ""
	}
}

// Build 在内存中解析 tar、合并 rootfs，仅将最终 initramfs 写入 OutputPath（不落盘展开目录）。
func Build(cfg *BuildConfig) error {
	if cfg == nil {
		return fmt.Errorf("rootfs build config is nil")
	}
	resolvedArch, err := paths.ResolveGuestArch(cfg.Arch)
	if err != nil {
		return fmt.Errorf("resolve rootfs architecture: %w", err)
	}
	cfg.Arch = resolvedArch
	if len(cfg.GuestAgentBin) == 0 {
		return fmt.Errorf("guest-agent binary not provided")
	}
	if cfg.Mirror == "" {
		cfg.Mirror = strings.TrimSpace(os.Getenv("PWNBOX_ALPINE_MIRROR"))
	}
	noCache = cfg.NoCache
	stamp := newInitramfsBuildStamp(cfg)
	if !cfg.ForceRebuild {
		if _, err := os.Stat(cfg.OutputPath); err == nil && initramfsStampCurrent(cfg.OutputPath, stamp) {
			fmt.Fprintf(os.Stderr, "Initramfs already exists: %s (use --force-rebuild to rebuild)\n", cfg.OutputPath)
			return nil
		} else if err == nil {
			fmt.Fprintf(os.Stderr, "Initramfs build version changed, rebuilding: %s\n", cfg.OutputPath)
		}
	}
	if cfg.Mirror == "" {
		if gbconfig.OfflineMode() {
			cfg.Mirror = kernel.DefaultMirrors[0].URL
		} else {
			cfg.Mirror = kernel.SelectFastestMirror(context.Background(), kernel.DefaultMirrors).URL
		}
	}

	arch := alpineArch(cfg.Arch)
	if arch == "" {
		return fmt.Errorf("unsupported rootfs architecture %q", cfg.Arch)
	}
	kernelAlpine, pkgAlpine, rootfsAlpine := alpineVersion(cfg.KernelVersion)

	fs := newMemFS()

	fmt.Fprintf(os.Stderr, "[1/5] guest-agent (linux/%s, %.1fMB)\n", cfg.Arch, float64(len(cfg.GuestAgentBin))/(1024*1024))

	fmt.Fprintf(os.Stderr, "[2/5] Downloading Alpine minirootfs (%s/%s)...\n", rootfsAlpine, arch)
	var tarball string
	if gbconfig.OfflineMode() {
		tarball, err = findCachedMinirootfs(arch, rootfsAlpine)
		if err != nil {
			return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): minirootfs for %s is not cached: %w", arch, err)
		}
	} else {
		tarball, err = findAlpineMinirootfs(cfg.Mirror, rootfsAlpine, arch)
		if err != nil {
			return fmt.Errorf("find minirootfs: %w", err)
		}
	}

	cacheKey := arch + "-" + tarball
	tarPath, err := cachePath(cacheKey)
	if err != nil {
		return fmt.Errorf("minirootfs cache path: %w", err)
	}
	pMini := newProgressContainer()
	if err := cachedDownload(fmt.Sprintf("%s/%s/releases/%s/%s", cfg.Mirror, rootfsAlpine, arch, tarball), cacheKey, tarPath, pMini, tarball); err != nil {
		pMini.Wait()
		return fmt.Errorf("download minirootfs: %w", err)
	}
	pMini.Wait()
	tf, err := os.Open(tarPath)
	if err != nil {
		return fmt.Errorf("open minirootfs: %w", err)
	}
	defer tf.Close()
	if err := IngestTarGz(tf, fs); err != nil {
		return fmt.Errorf("ingest minirootfs: %w", err)
	}

	fmt.Fprintf(os.Stderr, "[3/5] Downloading kernel modules + containerd + runc...\n")
	p := newProgressContainer()
	var wg sync.WaitGroup
	var kmodErr error
	var apkMu sync.Mutex
	var apkWarn []string

	wg.Add(1)
	go func() {
		defer wg.Done()
		kmodErr = mergeKernelModulesIntoFS(cfg.Mirror, kernelAlpine, cfg.KernelVersion, arch, fs, p)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		apkPkgs := []apkPkgSpec{
			{"containerd", "community"},
			{"containerd-ctr", "community"},
			{"runc", "community"},
			{"libseccomp", "main"},
			{"kmod", "main"},
			{"zstd-libs", "main"},
			{"xz-libs", "main"},
			{"e2fsprogs", "main"},
			{"e2fsprogs-libs", "main"},
			{"libblkid", "main"},
			{"libuuid", "main"},
			{"libcom_err", "main"},
			{"libeconf", "main"},
			{"iptables", "main"},
			{"iptables-legacy", "main"},
			{"libxtables", "main"},
			{"libmnl", "main"},
			{"libnftnl", "main"},
			{"libip4tc", "main"},
			{"libip6tc", "main"},
			{"iproute2-minimal", "main"},
			{"libelf", "main"},
			{"libcap2", "main"},
		}
		w := fetchAndMergeAPKs(cfg.Mirror, pkgAlpine, arch, apkPkgs, fs, p)
		apkMu.Lock()
		apkWarn = append(apkWarn, w...)
		apkMu.Unlock()
	}()

	wg.Wait()
	p.Wait()
	if kmodErr != nil {
		return kmodErr
	}
	for _, w := range apkWarn {
		fmt.Fprintf(os.Stderr, "  warning: %s\n", w)
	}
	// 缺 containerd/runc 仍能打包成功，但产出的 initramfs 无法启动容器，必须直接失败而不是留下残包。
	for _, required := range []string{"containerd", "containerd-ctr", "runc"} {
		for _, w := range apkWarn {
			if strings.HasPrefix(w, required+":") || strings.HasPrefix(w, required+" ") {
				return fmt.Errorf("required package missing: %s (%s)", required, w)
			}
		}
	}

	fs.remove("usr/bin/containerd-shim")
	fs.remove("usr/bin/containerd-shim-runc-v1")

	fmt.Fprintf(os.Stderr, "[4/5] Preparing rootfs...\n")
	prepareMemFS(fs, cfg.GuestAgentBin)

	fmt.Fprintf(os.Stderr, "[5/5] Packing initramfs...\n")
	if err := os.MkdirAll(filepath.Dir(cfg.OutputPath), 0755); err != nil {
		return err
	}
	if err := WriteCpioGzip(fs, cfg.OutputPath); err != nil {
		return fmt.Errorf("pack initramfs: %w", err)
	}
	stampData, err := json.MarshalIndent(stamp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal initramfs build stamp: %w", err)
	}
	stampData = append(stampData, '\n')
	if err := os.WriteFile(initramfsStampPath(cfg.OutputPath), stampData, 0644); err != nil {
		return fmt.Errorf("write initramfs build stamp: %w", err)
	}

	finalInfo, _ := os.Stat(cfg.OutputPath)
	fmt.Fprintf(os.Stderr, "Done: %s (%.1fMB)\n", cfg.OutputPath, float64(finalInfo.Size())/(1024*1024))
	return nil
}

func initramfsStampPath(outputPath string) string {
	return outputPath + ".build-version"
}

func newInitramfsBuildStamp(cfg *BuildConfig) initramfsBuildStamp {
	sum := sha256.Sum256(cfg.GuestAgentBin)
	modules := append([]string(nil), neededModules...)
	sort.Strings(modules)
	return initramfsBuildStamp{
		Version:             initramfsBuildVersion,
		Arch:                cfg.Arch,
		KernelVersion:       cfg.KernelVersion,
		KernelModuleVersion: kernelModuleVersion(cfg.KernelVersion),
		GuestAgentSHA:       hex.EncodeToString(sum[:]),
		NeededModules:       modules,
	}
}

func initramfsStampCurrent(outputPath string, want initramfsBuildStamp) bool {
	data, err := os.ReadFile(initramfsStampPath(outputPath))
	if err != nil {
		return false
	}
	var got initramfsBuildStamp
	if err := json.Unmarshal(data, &got); err != nil {
		return false
	}
	return got.Version == want.Version &&
		got.Arch == want.Arch &&
		got.KernelVersion == want.KernelVersion &&
		got.KernelModuleVersion == want.KernelModuleVersion &&
		got.GuestAgentSHA == want.GuestAgentSHA &&
		strings.Join(got.NeededModules, "\n") == strings.Join(want.NeededModules, "\n")
}

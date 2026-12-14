package rootfs

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/term"
	gbconfig "pwnbox/runtime/pkg/config"
)

// cacheDir 返回下载缓存目录
func cacheDir() string {
	dir := filepath.Join(gbconfig.BaseDir(), "cache")
	os.MkdirAll(dir, 0755)
	return dir
}

func validateCacheFilename(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid cache filename %q", name)
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid cache filename %q: separators and '..' are not allowed", name)
	}
	if filepath.IsAbs(name) || filepath.VolumeName(name) != "" || (len(name) >= 2 && name[1] == ':') {
		return fmt.Errorf("invalid cache filename %q: absolute and volume paths are not allowed", name)
	}
	return nil
}

func cachePath(name string) (string, error) {
	if err := validateCacheFilename(name); err != nil {
		return "", err
	}
	root, err := filepath.Abs(cacheDir())
	if err != nil {
		return "", fmt.Errorf("resolve cache directory: %w", err)
	}
	candidate := filepath.Clean(filepath.Join(root, name))
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("cache path %q escapes %q", name, root)
	}
	return candidate, nil
}

// noCache 全局标志，由 Build() 设置
var noCache bool

// cachedDownload streams into cache then copies to dest. When pc and label are set, uses the same mpb bars as fetchAndMergeAPKs.
func cachedDownload(url, filename, dest string, pc *mpb.Progress, label string) error {
	if noCache {
		if gbconfig.OfflineMode() {
			return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): download cache is disabled for %s", filename)
		}
		return downloadWithRetry(url, dest, pc, label)
	}
	cached, err := cachePath(filename)
	if err != nil {
		return err
	}
	if _, err := os.Stat(cached); err == nil {
		if pc != nil && label != "" {
			b := pc.AddBar(1,
				mpb.PrependDecorators(decor.Name(label, decor.WCSyncWidth)),
				mpb.AppendDecorators(decor.Name("(cached)", decor.WCSyncWidth)),
			)
			b.SetCurrent(1)
		} else {
			fmt.Fprintf(os.Stderr, "    (cached) %s\n", filename)
		}
		data, err := os.ReadFile(cached)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0644)
	}
	if gbconfig.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): required cache file %s is missing", filename)
	}

	tmp, err := os.CreateTemp(filepath.Dir(cached), filepath.Base(cached)+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	if err := downloadWithRetry(url, tmpPath, pc, label); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cached); err != nil {
		return err
	}
	data, err := os.ReadFile(cached)
	if err != nil {
		return err
	}
	return os.WriteFile(dest, data, 0644)
}

// maxRetries 下载最大重试次数
const maxRetries = 3
const downloadTimeout = 5 * time.Minute

var downloadHTTPClient = &http.Client{Timeout: downloadTimeout}

// downloadWithRetry downloads with exponential backoff; passes pc/label through to downloadFile for mpb when set.
func downloadWithRetry(url, dest string, pc *mpb.Progress, label string) error {
	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(math.Pow(2, float64(attempt-1))) * time.Second
			if label != "" {
				fmt.Fprintf(os.Stderr, "    %s: retry %d/%d (wait %v)...\n", label, attempt, maxRetries, backoff)
			} else {
				fmt.Fprintf(os.Stderr, "    retry %d/%d (wait %v)...\n", attempt, maxRetries, backoff)
			}
			time.Sleep(backoff)
		}
		lastErr = downloadFile(url, dest, pc, label)
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

// newProgressContainer 创建 mpb 容器；非 TTY（如 CI 日志）时开启 WithAutoRefresh 以便仍能刷新。
func newProgressContainer() *mpb.Progress {
	opts := []mpb.ContainerOption{
		mpb.WithOutput(os.Stderr),
		mpb.WithWidth(80),
	}
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		opts = append(opts, mpb.WithAutoRefresh())
	}
	return mpb.New(opts...)
}

// downloadFile 将 url 流式写入 dest。p 与 label 均非空时使用 mpb 进度条；否则回退为单行 \\r 进度（无 TTY 时仍可能略丑，但无 ANSI 光标上移）。
func downloadFile(url, dest string, p *mpb.Progress, label string) error {
	if gbconfig.OfflineMode() {
		return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): rootfs download required from %s", url)
	}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "pwnbox-runtime/1.0")
	resp, err := downloadHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, url)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()

	total := resp.ContentLength

	if p != nil && label != "" {
		var bar *mpb.Bar
		if total > 0 {
			bar = p.AddBar(total,
				mpb.PrependDecorators(decor.Name(label, decor.WCSyncWidth)),
				mpb.AppendDecorators(
					decor.CountersKibiByte(" % .2f / % .2f"),
					decor.Name("  "),
					decor.Percentage(),
				),
			)
		} else {
			bar = p.AddSpinner(0,
				mpb.PrependDecorators(decor.Name(label, decor.WCSyncWidth)),
				mpb.AppendDecorators(decor.CountersKibiByte(" % .2f")),
			)
		}
		pr, err := bar.ProxyReader(resp.Body)
		if err != nil {
			bar.Abort(false)
			return err
		}
		_, err = io.Copy(f, pr)
		if err != nil {
			bar.Abort(false)
			return err
		}
		if total <= 0 {
			bar.EnableTriggerComplete()
		}
		if err := f.Close(); err != nil {
			return err
		}
		return nil
	}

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
				fmt.Fprintf(os.Stderr, "\r    %.1fMB / %.1fMB (%.0f%%)",
					float64(written)/(1024*1024), float64(total)/(1024*1024),
					float64(written)/float64(total)*100)
			} else {
				fmt.Fprintf(os.Stderr, "\r    %.1fMB", float64(written)/(1024*1024))
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
	}
	if written > 0 {
		fmt.Fprintf(os.Stderr, " done\n")
	}
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

const apkDownloadConcurrency = 6

// apkPkgSpec 命名 Alpine 仓库中的一个包（apk 名不含版本）。
type apkPkgSpec struct {
	Name string
	Repo string
}

// fetchAndMergeAPKs 并行解析与下载 APK，再按 pkgs 顺序 ingest；单包失败记入 warnings，不中断其它包。
// pc is the shared mpb container (e.g. with mergeKernelModulesIntoFS); if nil, allocates and waits internally.
func fetchAndMergeAPKs(mirror, ver, arch string, pkgs []apkPkgSpec, fs *MemFS, pc *mpb.Progress) []string {
	n := len(pkgs)
	type row struct {
		display   string
		cachePath string
		url       string
	}
	rows := make([]*row, n)
	resolveErr := make([]error, n)

	var resWg sync.WaitGroup
	for i, p := range pkgs {
		resWg.Add(1)
		go func(i int, p apkPkgSpec) {
			defer resWg.Done()
			var apk string
			var err error
			if gbconfig.OfflineMode() {
				var ok bool
				apk, ok = findCachedAPK(arch, p.Name)
				if !ok {
					err = fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): APK %s for %s is not cached", p.Name, arch)
				}
			} else {
				apk, err = findAPK(mirror, ver, arch, p.Name, p.Repo)
				if err != nil {
					// 索引页取不到（镜像抖动/包换仓库）时回落到本地缓存，避免构建出缺 containerd 的残包。
					if cached, ok := findCachedAPK(arch, p.Name); ok {
						apk, err = cached, nil
					}
				}
			}
			if err != nil {
				resolveErr[i] = err
				return
			}
			ck := arch + "-" + apk
			cachedPath, err := cachePath(ck)
			if err != nil {
				resolveErr[i] = fmt.Errorf("APK %s: %w", p.Name, err)
				return
			}
			u := fmt.Sprintf("%s/%s/%s/%s/%s", mirror, ver, p.Repo, arch, apk)
			rows[i] = &row{display: apk, cachePath: cachedPath, url: u}
		}(i, p)
	}
	resWg.Wait()

	var warns []string
	for i, p := range pkgs {
		if rows[i] == nil {
			warns = append(warns, fmt.Sprintf("%s: %v", p.Name, resolveErr[i]))
		}
	}

	indices := make([]int, 0, n)
	for i := range rows {
		if rows[i] != nil {
			indices = append(indices, i)
		}
	}
	if len(indices) == 0 {
		return warns
	}

	display := make([]string, n)
	for _, i := range indices {
		display[i] = rows[i].display
	}

	ownProgress := false
	if pc == nil {
		pc = newProgressContainer()
		ownProgress = true
	}

	downloadErr := make([]error, n)
	sem := make(chan struct{}, apkDownloadConcurrency)
	var dlWg sync.WaitGroup
	for _, i := range indices {
		dlWg.Add(1)
		go func(idx int) {
			defer dlWg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			r := rows[idx]
			cached := r.cachePath
			if !noCache {
				if _, err := os.Stat(cached); err == nil {
					b := pc.AddBar(1,
						mpb.PrependDecorators(decor.Name(r.display, decor.WCSyncWidth)),
						mpb.AppendDecorators(decor.Name("(cached)", decor.WCSyncWidth)),
					)
					b.SetCurrent(1)
					return
				}
			}

			var lastErr error
			for attempt := 0; attempt <= maxRetries; attempt++ {
				if attempt > 0 {
					backoff := time.Duration(math.Pow(2, float64(attempt-1))) * time.Second
					fmt.Fprintf(os.Stderr, "    %s: retry %d/%d (wait %v)...\n", r.display, attempt, maxRetries, backoff)
					time.Sleep(backoff)
				}
				lastErr = downloadFile(r.url, cached, pc, r.display)
				if lastErr == nil {
					return
				}
			}
			downloadErr[idx] = lastErr
			fmt.Fprintf(os.Stderr, "    %s: download FAILED: %v\n", r.display, lastErr)
		}(i)
	}
	dlWg.Wait()
	if ownProgress {
		pc.Wait()
	}

	for i, p := range pkgs {
		if rows[i] == nil {
			continue
		}
		if downloadErr[i] != nil {
			warns = append(warns, fmt.Sprintf("%s: %v", p.Name, downloadErr[i]))
			continue
		}
		cached := rows[i].cachePath
		f, err := os.Open(cached)
		if err != nil {
			warns = append(warns, fmt.Sprintf("%s: %v", p.Name, err))
			continue
		}
		if err := IngestTarGz(f, fs); err != nil {
			f.Close()
			warns = append(warns, fmt.Sprintf("%s: %v", p.Name, err))
			continue
		}
		f.Close()
	}

	return warns
}

func fetchPage(url string) ([]byte, error) {
	if gbconfig.OfflineMode() {
		return nil, fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): package index required at %s", url)
	}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("User-Agent", "pwnbox-runtime/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func findCachedMinirootfs(arch string, versions ...string) (string, error) {
	entries, err := os.ReadDir(cacheDir())
	if err != nil {
		return "", err
	}
	version := ""
	if len(versions) > 0 {
		version = strings.TrimPrefix(strings.TrimSpace(versions[0]), "v")
	}
	prefix := arch + "-alpine-minirootfs-" + version
	var hits []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".tar.gz") {
			continue
		}
		cachedPath, err := cachePath(name)
		if err != nil {
			continue
		}
		if info, err := os.Stat(cachedPath); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		hits = append(hits, name)
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("no cached alpine-minirootfs %s archive for %s", version, arch)
	}
	sort.Strings(hits)
	return strings.TrimPrefix(hits[len(hits)-1], arch+"-"), nil
}

func findAlpineMinirootfs(mirror, ver, arch string) (string, error) {
	url := fmt.Sprintf("%s/%s/releases/%s/", mirror, ver, arch)
	body, err := fetchPage(url)
	if err != nil {
		return "", err
	}

	re := regexp.MustCompile(fmt.Sprintf(`alpine-minirootfs-[0-9.]+-(%s)\.tar\.gz`, arch))
	matches := re.FindAllString(string(body), -1)
	if len(matches) == 0 {
		return "", fmt.Errorf("no minirootfs found at %s", url)
	}
	sort.Strings(matches)
	return matches[len(matches)-1], nil
}

func validateAPKFilename(name string) error {
	if err := validateCacheFilename(name); err != nil {
		return fmt.Errorf("invalid APK filename %q: %w", name, err)
	}
	if !strings.HasSuffix(name, ".apk") {
		return fmt.Errorf("invalid APK filename %q: expected .apk suffix", name)
	}
	return nil
}

func findAPK(mirror, ver, arch, name, repo string) (string, error) {
	url := fmt.Sprintf("%s/%s/%s/%s/", mirror, ver, repo, arch)
	body, err := fetchPage(url)
	if err != nil {
		return "", err
	}

	re := regexp.MustCompile(fmt.Sprintf(`(?:^|")(%s-[0-9][^"]*\.apk)`, regexp.QuoteMeta(name)))
	submatches := re.FindAllStringSubmatch(string(body), -1)

	// 过滤掉 doc/openrc/ctl 等子包
	var filtered []string
	for _, m := range submatches {
		s := m[1]
		if err := validateAPKFilename(s); err != nil {
			return "", fmt.Errorf("APK index at %s: %w", url, err)
		}
		if !strings.Contains(s, "-doc-") && !strings.Contains(s, "-openrc-") &&
			!strings.Contains(s, "-bash-") && !strings.Contains(s, "-stress-") {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		return "", fmt.Errorf("APK %s not found", name)
	}
	return filtered[0], nil
}

// findCachedAPK 在下载缓存里找已下载过的包，作为索引页不可用（网络/镜像限流/包搬家）时的兜底，
// 让 initramfs 构建在离线或镜像抖动时仍可复现。
func findCachedAPK(arch, name string) (string, bool) {
	entries, err := os.ReadDir(cacheDir())
	if err != nil {
		return "", false
	}
	prefix := arch + "-" + name + "-"
	var hits []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if !strings.HasPrefix(n, prefix) || !strings.HasSuffix(n, ".apk") {
			continue
		}
		rest := strings.TrimSuffix(strings.TrimPrefix(n, prefix), ".apk")
		if rest == "" || rest[0] < '0' || rest[0] > '9' {
			continue
		}
		if strings.Contains(n, "-doc-") || strings.Contains(n, "-openrc-") ||
			strings.Contains(n, "-bash-") || strings.Contains(n, "-stress-") {
			continue
		}
		hits = append(hits, n)
	}
	if len(hits) == 0 {
		return "", false
	}
	sort.Strings(hits)
	cached := hits[len(hits)-1]
	cachedPath, err := cachePath(cached)
	if err != nil {
		return "", false
	}
	if info, err := os.Stat(cachedPath); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", false
	}
	return strings.TrimPrefix(cached, arch+"-"), true
}

var neededModules = []string{
	"drivers/firmware/qemu_fw_cfg.ko.gz",
	"drivers/net/virtio_net.ko.gz",
	"drivers/block/virtio_blk.ko.gz",
	"drivers/char/hw_random/rng-core.ko.gz",
	"drivers/char/hw_random/virtio-rng.ko.gz",
	"drivers/net/veth.ko.gz",
	"drivers/net/tun.ko.gz",
	"drivers/net/dummy.ko.gz",
	"drivers/net/ifb.ko.gz",
	"fs/overlayfs/overlay.ko.gz",
	"fs/ext4/ext4.ko.gz",
	"fs/jbd2/jbd2.ko.gz",
	"fs/mbcache.ko.gz",
	"lib/crc/crc16.ko.gz",
	"crypto/crc32c-cryptoapi.ko.gz",
	"net/9p/9pnet.ko.gz",
	"net/9p/9pnet_virtio.ko.gz",
	"fs/9p/9p.ko.gz",
	"fs/netfs/netfs.ko.gz",
	"net/bridge/bridge.ko.gz",
	"net/bridge/br_netfilter.ko.gz",
	"net/802/stp.ko.gz",
	"net/netfilter/xt_conntrack.ko.gz",
	"net/netfilter/xt_addrtype.ko.gz",
	"net/netfilter/xt_comment.ko.gz",
	"net/netfilter/xt_tcpudp.ko.gz",
	"net/netfilter/xt_multiport.ko.gz",
	"net/netfilter/xt_mark.ko.gz",
	"net/netfilter/xt_state.ko.gz",
	"net/netfilter/xt_limit.ko.gz",
	"net/netfilter/xt_owner.ko.gz",
	"net/ipv4/netfilter/ipt_REJECT.ko.gz",
	"net/ipv4/netfilter/nf_defrag_ipv4.ko.gz",
	"net/ipv6/netfilter/nf_defrag_ipv6.ko.gz",
	"net/netfilter/nf_nat.ko.gz",
	"net/netfilter/xt_nat.ko.gz",
	"net/netfilter/nf_conntrack.ko.gz",
	"net/ipv4/netfilter/nf_reject_ipv4.ko.gz",
	"net/netfilter/xt_MASQUERADE.ko.gz",
	"net/netfilter/x_tables.ko.gz",
	"net/ipv6/netfilter/ip6t_REJECT.ko.gz",
	"net/ipv6/netfilter/nf_reject_ipv6.ko.gz",
	"net/netfilter/nf_tables.ko.gz",
	"net/netfilter/nfnetlink.ko.gz",
	"net/netfilter/nft_compat.ko.gz",
	"net/netfilter/nft_ct.ko.gz",
	"net/netfilter/nft_chain_nat.ko.gz",
	"net/netfilter/nft_nat.ko.gz",
	"net/netfilter/nft_masq.ko.gz",
	"net/sched/sch_htb.ko.gz",
	"net/sched/sch_ingress.ko.gz",
	"net/sched/cls_u32.ko.gz",
	"net/sched/cls_fw.ko.gz",
	"net/sched/act_mirred.ko.gz",
	"net/core/failover.ko.gz",
	"drivers/net/net_failover.ko.gz",
	"net/llc/llc.ko.gz",
}

// moduleAliases 记录不同内核版本里改过名/挪过目录的模块，按顺序取第一个存在的备选。
var moduleAliases = map[string][]string{
	"crypto/crc32c-cryptoapi.ko.gz": {
		"crypto/crc32c_generic.ko.gz",
		"crypto/crc32c.ko.gz",
		"arch/x86/crypto/crc32c-intel.ko.gz",
		"lib/libcrc32c.ko.gz",
	},
}

// kernelModuleVersion 读取内核镜像旁的 .info 侧车文件，返回内核真实版本（如 6.12.101-0-virt）。
// 内核模块必须与之完全一致，否则 modprobe 会因 vermagic 不匹配拒绝加载，导致虚拟机无法启动。
func kernelModuleVersion(kernelVer string) string {
	data, err := os.ReadFile(filepath.Join(gbconfig.BaseDir(), "kernels", "vmlinuz-"+kernelVer+".info"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// findCachedKernelAPK 在缓存里找与内核补丁版本匹配的 linux-virt 包（如 6.12.101 → linux-virt-6.12.101-r*.apk）。
func findCachedKernelAPK(arch, modVer string) (string, bool) {
	patch, _, _ := strings.Cut(modVer, "-")
	if patch == "" {
		return "", false
	}
	prefix := arch + "-linux-virt-" + patch + "-r"
	entries, err := os.ReadDir(cacheDir())
	if err != nil {
		return "", false
	}
	var hits []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, prefix) || !strings.HasSuffix(n, ".apk") {
			continue
		}
		cachedPath, err := cachePath(n)
		if err != nil {
			continue
		}
		if info, err := os.Stat(cachedPath); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		hits = append(hits, n)
	}
	if len(hits) == 0 {
		return "", false
	}
	sort.Strings(hits)
	return strings.TrimPrefix(hits[len(hits)-1], arch+"-"), true
}

func mergeKernelModulesIntoFS(mirror, ver, kernelVer, arch string, fs *MemFS, pc *mpb.Progress) error {
	wantModVer := kernelModuleVersion(kernelVer)
	apk := ""
	// 优先用与内核镜像同版本的缓存包；镜像目录里的最新包往往比内核镜像新，混用会导致 VM 无法启动。
	if wantModVer != "" {
		if cached, ok := findCachedKernelAPK(arch, wantModVer); ok {
			apk = cached
			fmt.Fprintf(os.Stderr, "  modules: linux-virt pinned to kernel %s (%s)\n", wantModVer, apk)
		}
	}
	if apk == "" {
		if gbconfig.OfflineMode() {
			cached, ok := findCachedAPK(arch, "linux-virt")
			if !ok {
				return fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): linux-virt APK for %s is not cached", arch)
			}
			apk = cached
		} else {
			found, err := findAPK(mirror, ver, arch, "linux-virt", "main")
			if err != nil {
				return err
			}
			apk = found
		}
	}

	cacheKey := arch + "-" + apk
	apkPath, err := cachePath(cacheKey)
	if err != nil {
		return err
	}
	if err := cachedDownload(fmt.Sprintf("%s/%s/main/%s/%s", mirror, ver, arch, apk), cacheKey, apkPath, pc, apk); err != nil {
		return err
	}

	kmod := newMemFS()
	kf, err := os.Open(apkPath)
	if err != nil {
		return err
	}
	defer kf.Close()
	if err := IngestTarGz(kf, kmod); err != nil {
		return fmt.Errorf("ingest linux-virt apk: %w", err)
	}

	kver := findKmodVersion(kmod)
	if kver == "" {
		return fmt.Errorf("no kernel modules tree in apk")
	}
	fmt.Fprintf(os.Stderr, "  kernel: %s\n", kver)
	// 模块版本必须与内核镜像一致，否则模块加载失败、虚拟机无法启动。宁可构建失败也不产出残包。
	if wantModVer != "" && kver != wantModVer {
		return fmt.Errorf("kernel modules %s do not match kernel image %s (pin linux-virt matching the image)", kver, wantModVer)
	}

	copied := 0
	var missing []string
	for _, mod := range neededModules {
		key := path.Join("lib/modules", kver, "kernel", mod)
		if kmod.mergeRegKeyTo(fs, key) {
			copied++
			continue
		}
		// 同一模块在不同内核版本里会改名/挪目录，先按别名表尝试，再按文件名唯一匹配兜底。
		altHit := false
		for _, alt := range moduleAliases[mod] {
			if kmod.mergeRegKeyTo(fs, path.Join("lib/modules", kver, "kernel", alt)) {
				copied++
				altHit = true
				break
			}
		}
		if altHit {
			continue
		}
		// 内核包升级会调整模块目录（如 lib/crc16.ko.gz → lib/crc/crc16.ko.gz），
		// 按文件名在模块树内唯一匹配兜底，避免换个内核版本就直接构建失败。
		if alt, ok := kmod.findUniqueByBase(path.Join("lib/modules", kver, "kernel"), path.Base(mod)); ok && kmod.mergeRegKeyTo(fs, alt) {
			copied++
			continue
		}
		missing = append(missing, mod)
	}
	if len(missing) > 0 {
		return fmt.Errorf("kernel modules missing from linux-virt %s: %s", kver, strings.Join(missing, ", "))
	}

	prefix := path.Join("lib/modules", kver) + "/modules."
	kmod.mu.Lock()
	for k, e := range kmod.ent {
		if strings.HasPrefix(k, prefix) && e.kind == memReg {
			fs.mergeReg(k, e.data, e.mode)
			copied++
		}
	}
	kmod.mu.Unlock()

	fmt.Fprintf(os.Stderr, "  %d module files merged\n", copied)
	return nil
}

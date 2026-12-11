// 应用自身的增量更新：只换 pwnbox.exe，不碰组件。
//
// manifest schema 3 里 app 节点描述主程序：
//
//	{ "version": "0.1.1", "asset": "pwnbox.exe", "sha256": "…",
//	  "patches": [{ "from": "0.1.0", "asset": "pwnbox-0.1.0-to-0.1.1.bsdiff", … }] }
//
// 优先下差分补丁（通常 0.6~3MB），没有匹配补丁才下完整 exe（12.6MB）。
// runtime / qemu / 内核 / 镜像的改变不走这里，而是组件通道（components.go）。
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	updateEvent       = "pwnbox:update"
	updateDefaultURL  = "https://github.com/ProbiusOfficial/pwnbox/releases/latest/download/manifest.json"
	updateMaxManifest = 4 << 20
)

func updateManifestURL() string {
	if v := strings.TrimSpace(os.Getenv("PWNBOX_UPDATE_URL")); v != "" {
		return v
	}
	return updateDefaultURL
}

// updateAssetURL 把 manifest 的 URL 换成同目录下的另一个资产。
// GitHub 的 /releases/latest/download/<asset> 正是这个形状，本机测试也同样成立。
func updateAssetURL(asset string) string {
	u := updateManifestURL()
	if i := strings.LastIndex(u, "/"); i > 0 {
		return u[:i+1] + asset
	}
	return asset
}

// downloadManifest 只负责联网取清单，缓存策略在 loadManifest 里。
func downloadManifest() (*ManifestV3, error) {
	req, err := http.NewRequest(http.MethodGet, updateManifestURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", fetchUA())
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 20 * time.Second, Transport: newTransport()}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接更新服务器：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("更新服务器返回 %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, updateMaxManifest))
	if err != nil {
		return nil, err
	}
	var m ManifestV3
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("manifest 解析失败：%w", err)
	}
	if m.Schema < 3 || m.App.Version == "" || m.App.Asset == "" {
		return nil, errors.New("manifest 格式不受支持（需要 schema 3）")
	}
	return &m, nil
}

// ---------- 版本 ----------

func parseVersion(v string) (nums []int, suffix string) {
	v = strings.TrimSpace(strings.TrimPrefix(strings.ToLower(v), "v"))
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		suffix = v[i+1:]
		v = v[:i]
	}
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			break
		}
		nums = append(nums, n)
	}
	return
}

// compareVersion 返回 -1 / 0 / 1。本地开发版带 -dev 后缀，视作小于同号正式版。
func compareVersion(a, b string) int {
	na, sa := parseVersion(a)
	nb, sb := parseVersion(b)
	for i := 0; i < len(na) || i < len(nb); i++ {
		var x, y int
		if i < len(na) {
			x = na[i]
		}
		if i < len(nb) {
			y = nb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	if sa == sb {
		return 0
	}
	if sa == "" {
		return 1
	}
	if sb == "" {
		return -1
	}
	if sa < sb {
		return -1
	}
	return 1
}

func installDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(exe)
}

// ---------- 检查 ----------

type UpdateStatus struct {
	Current      string `json:"current"`
	Latest       string `json:"latest"`
	HasUpdate    bool   `json:"hasUpdate"`
	Published    string `json:"published"`
	PatchAsset   string `json:"patchAsset"`
	DownloadSize int64  `json:"downloadSize"`
	FullSize     int64  `json:"fullSize"`
	Components   int    `json:"components"` // 有更新的组件数量
	Note         string `json:"note"`
	// CanAutoUpdate 表示安装目录可写；false 时应用更新会弹出一次管理员授权。
	CanAutoUpdate bool `json:"canAutoUpdate"`
}

func (a *App) CheckUpdate() UpdateStatus {
	return a.checkUpdateIn(installDir())
}

func (a *App) checkUpdateIn(dir string) UpdateStatus {
	st := UpdateStatus{Current: appVersion, CanAutoUpdate: dirWritable(dir) && supportsInPlaceAppUpdate()}
	m, err := loadManifest()
	if err != nil {
		st.Note = err.Error()
		return st
	}
	// 内置离线快照只带组件（没有 app 段），别拿它当"有更新"的依据
	if m.App.Version == "" || m.App.Sha256 == "" {
		st.Note = "当前用的是离线清单，连网后再检查更新"
		return st
	}
	if goruntime.GOOS != "windows" && isWindowsOnlyAsset(m.App.Asset) {
		st.Note = "当前发布通道仅提供 Windows 主程序，当前平台请从源码更新"
		return st
	}
	st.Latest = m.App.Version
	st.Published = m.Generated
	st.FullSize = m.App.Size

	cmp := compareVersion(m.App.Version, appVersion)
	if cmp < 0 {
		st.Note = "远端版本比本机旧，已忽略"
		return st
	}
	if cmp == 0 {
		st.Note = "已是最新版本"
		return st
	}

	st.HasUpdate = true
	for _, p := range m.App.Patches {
		if p.From == appVersion {
			st.PatchAsset = p.Asset
			st.DownloadSize = p.Size
			break
		}
	}
	if st.PatchAsset == "" {
		st.DownloadSize = m.App.Size
	}
	if !st.CanAutoUpdate {
		st.Note = "安装目录不可写；更新时会按当前平台能力请求授权或提示手动替换"
	}

	// 顺带提示组件落后情况，不阻塞应用更新
	if comps := a.ComponentsStatus(); comps != nil {
		for _, c := range comps {
			if c.State == "outdated" || c.State == "missing" {
				st.Components++
			}
		}
	}
	return st
}

// OpenReleases 在浏览器打开下载页，供「手动更新」兜底。
func (a *App) OpenReleases() {
	wailsRuntime.BrowserOpenURL(a.ctx, "https://github.com/ProbiusOfficial/pwnbox/releases/latest")
}

// ---------- 应用 ----------

func (a *App) emitUpdate(phase string, pct int, msg string) {
	if a.ctx == nil {
		return
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	wailsRuntime.EventsEmit(a.ctx, updateEvent, map[string]any{
		"phase": phase, "pct": pct, "msg": msg,
	})
}

// ApplyUpdate 下载新主程序并替换，成功后重启自身。
func (a *App) ApplyUpdate() error {
	if !a.updating.CompareAndSwap(false, true) {
		return errors.New("更新已在进行中")
	}
	defer a.updating.Store(false)
	return a.applyUpdateTo(installDir(), true)
}

func (a *App) applyUpdateTo(dir string, restart bool) error {
	st := a.checkUpdateIn(dir)
	if !st.HasUpdate {
		if st.Note != "" {
			return errors.New(st.Note)
		}
		return errors.New("已是最新版本")
	}
	m, err := loadManifest()
	if err != nil {
		return err
	}
	if dir == "" {
		return errors.New("无法定位安装目录")
	}

	// 暂存目录优先放安装目录（同卷，替换最快）；安装目录不可写（Program Files 等）时退到 %TEMP%，
	// 后面的替换走提权助手，不再「先在这里撞个权限错误」。
	writable := dirWritable(dir) && supportsInPlaceAppUpdate()
	staging := filepath.Join(dir, ".update")
	if !writable {
		staging = filepath.Join(os.TempDir(), fmt.Sprintf("pwnbox-update-%d", os.Getpid()))
	}
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	target := filepath.Join(dir, appExeName())
	next := filepath.Join(staging, appExeName())

	prepared := false
	if st.PatchAsset != "" {
		a.emitUpdate("download", 0, "下载差分补丁")
		patchPath := filepath.Join(staging, "delta.bsdiff")
		sum := ""
		for _, p := range m.App.Patches {
			if p.Asset == st.PatchAsset {
				sum = p.Sha256
				break
			}
		}
		err := fetchAsset(st.PatchAsset, patchPath, sum, 0, func(pct int, _, _ int64) {
			a.emitUpdate("download", pct, "下载差分补丁")
		})
		if err == nil {
			if perr := applyPatchTo(target, patchPath, next); perr == nil {
				prepared = true
			}
		}
		if !prepared {
			a.emitUpdate("download", 0, "差分补丁不可用，改用完整程序")
		}
	}

	if !prepared {
		a.emitUpdate("download", 0, "下载完整程序")
		if err := fetchAsset(m.App.Asset, next, m.App.Sha256, m.App.Size, func(pct int, _, _ int64) {
			a.emitUpdate("download", pct, "下载完整程序")
		}); err != nil {
			return err
		}
	}

	a.emitUpdate("verify", 80, "校验新版本")
	got, err := fileSHASum(next)
	if err != nil || !strings.EqualFold(got, m.App.Sha256) {
		return errors.New("新版本校验失败，已中止")
	}

	a.emitUpdate("install", 90, "替换主程序")
	if !writable {
		// 目标目录只读：请求一次管理员授权，由提权后的新版本自己完成替换并重启。
		if err := applyUpdateElevated(next, dir); err != nil {
			return fmt.Errorf("当前安装目录不可写（%s），自动更新未完成：%w", dir, err)
		}
		a.emitUpdate("install", 95, "已请求管理员授权，请在系统弹窗中确认")
		// 立即退出，让提权助手能在旧进程释放文件句柄后完成替换。
		os.Exit(0)
	}
	if err := replaceExe(target, next); err != nil {
		return err
	}

	if !restart {
		a.emitUpdate("done", 100, "更新已就位")
		return nil
	}
	a.emitUpdate("restart", 100, "更新完成，正在重启")
	a.relaunch(dir)
	return nil
}

// applyPatchTo 用补丁从当前 exe 还原出新版本。
func applyPatchTo(current, patchPath, out string) error {
	oldExe, err := os.ReadFile(current)
	if err != nil {
		return err
	}
	patch, err := os.ReadFile(patchPath)
	if err != nil {
		return err
	}
	next, err := applyBSDiff(oldExe, patch)
	if err != nil {
		return err
	}
	return os.WriteFile(out, next, 0o755)
}

// replaceExe 把运行中的自身改名再落新文件：Windows 不允许覆盖正在运行的 exe，
// 但允许同卷改名，这也是 Chrome 等程序的常规做法。
//
// 落盘走「临时文件 + rename」，不在目标路径上直接 truncate：
// 中途断电/被杀时，目标要么是旧版要么是新版，不会是半个可执行文件。
func replaceExe(target, next string) error {
	backup := target + ".old"
	tmp := filepath.Join(filepath.Dir(target), appExeName()+".new")
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	_ = os.Remove(tmp)

	hadTarget := false
	if _, err := os.Stat(target); err == nil {
		hadTarget = true
		// 上一轮的 .old 只在目标还在时才可丢；目标缺失说明上次更新中断，
		// 这个 .old 是唯一的旧版本，必须留着当回滚源。
		_ = os.Remove(backup)
		if err := renameWithRetry(target, backup); err != nil {
			return fmt.Errorf("无法替换运行中的程序（%w）", err)
		}
	} else if _, err := os.Stat(backup); err == nil {
		// 目标已经不见了但旧备份还在：先恢复，保证这台机器至少能启动
		if err := renameWithRetry(backup, target); err != nil {
			return fmt.Errorf("安装目录缺少主程序且无法恢复（%w）", err)
		}
		hadTarget = true
		if err := renameWithRetry(target, backup); err != nil {
			return err
		}
	}

	if err := copyFile(next, tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		if hadTarget {
			_ = os.Rename(backup, target)
		}
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		if hadTarget {
			_ = os.Rename(backup, target)
			return fmt.Errorf("落盘失败，已还原旧版本（%w）", err)
		}
		return err
	}
	return nil
}

func renameWithRetry(src, dst string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return err
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if err := out.Chmod(mode); err != nil {
		out.Close()
		return err
	}
	if _, err := io.CopyBuffer(out, in, make([]byte, fetchBuffer)); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (a *App) relaunch(dir string) {
	// 临时目录里有新 exe 的副本，先清掉再退出（defer 会因 os.Exit 而不执行）
	_ = os.RemoveAll(filepath.Join(dir, ".update"))
	exe := filepath.Join(dir, appExeName())
	cmd := exec.Command(exe, "--after-update="+strconv.Itoa(os.Getpid()))
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		a.emitUpdate("error", 0, "重启失败，请手动打开 pwnbox："+err.Error())
		return
	}
	os.Exit(0)
}

// processStart 记录进程启动时刻，用于判断"新版本是否已经活够久"。
var processStart = time.Now()

// cleanupUpdateLeftovers 清理上一轮更新留下的临时文件。
//
// .old 故意延后 20 秒再删：新版本若启动即崩（缺 DLL、被杀软拦），
// 这个副本是唯一能回滚的东西，不能在"看起来启动了"的瞬间就销毁。
func cleanupUpdateLeftovers() {
	dir := installDir()
	if dir == "" {
		return
	}
	_ = os.RemoveAll(filepath.Join(dir, ".update"))
	_ = os.RemoveAll(filepath.Join(dir, appExeName()+".new"))
	if time.Since(processStart) < 20*time.Second {
		go func() {
			time.Sleep(20 * time.Second)
			removeOldBackups(dir)
		}()
		return
	}
	removeOldBackups(dir)
}

func removeOldBackups(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.old"))
	if err != nil {
		return
	}
	for _, m := range matches {
		for i := 0; i < 10; i++ {
			if err := os.Remove(m); err == nil {
				break
			}
			time.Sleep(120 * time.Millisecond)
		}
	}
}

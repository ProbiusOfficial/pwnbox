// 应用自身更新：按当前 OS/架构选择主程序或整包资产，不碰组件。
//
// schema 3 的顶层 app 节点仍是 Windows 兼容镜像；schema 4 可以在 channels
// 中提供平台通道。裸二进制优先使用匹配的差分补丁，macOS/归档包则保留
// 完整发布物供手动替换。runtime / qemu / 内核 / 镜像走组件通道。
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

	updateModeInPlace     = "in-place"
	updateModeManual      = "manual"
	updateModeUnsupported = "unsupported"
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

func updateAssetBase(asset string) string {
	asset = strings.TrimSpace(asset)
	if i := strings.IndexAny(asset, "?#"); i >= 0 {
		asset = asset[:i]
	}
	return strings.ToLower(filepath.Base(filepath.FromSlash(asset)))
}

func updateAssetMatchesPlatform(asset, goos, goarch string) bool {
	if strings.TrimSpace(asset) == "" {
		return false
	}
	goos, goarch = normalizeGOOS(goos), normalizeGOARCH(goarch)
	// schema 3 的 Windows 清单没有平台字段，保持旧的宽松行为。
	if goos == "windows" {
		return true
	}
	name := updateAssetBase(asset)
	for _, suffix := range []string{".exe", ".msi", ".dll", ".sys", ".com"} {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	if strings.Contains(name, "windows") || strings.Contains(name, "win64") || strings.Contains(name, "win32") {
		return false
	}
	if (strings.Contains(name, "darwin") || strings.Contains(name, "macos") || strings.Contains(name, "osx")) && goos != "darwin" {
		return false
	}
	if strings.Contains(name, "linux") && goos != "linux" {
		return false
	}
	if strings.Contains(name, "arm64") || strings.Contains(name, "aarch64") {
		return goarch == "arm64"
	}
	if strings.Contains(name, "amd64") || strings.Contains(name, "x86_64") || strings.Contains(name, "x64") {
		return goarch == "amd64"
	}
	return true
}

type updatePlatformMetadata struct {
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	Platforms []string `json:"platforms"`
}

func updateMetadataMatchesPlatform(metadata updatePlatformMetadata, goos, goarch string) (hasMetadata, matches bool) {
	if metadata.OS != "" || metadata.Arch != "" {
		if (metadata.OS != "" && normalizeGOOS(metadata.OS) != normalizeGOOS(goos)) ||
			(metadata.Arch != "" && normalizeGOARCH(metadata.Arch) != normalizeGOARCH(goarch)) {
			return true, false
		}
		return true, true
	}
	if len(metadata.Platforms) == 0 {
		return false, true
	}
	for _, candidate := range metadata.Platforms {
		if updatePlatformConstraintMatches(candidate, goos, goarch) {
			return true, true
		}
	}
	return true, false
}

func updatePlatformConstraintMatches(value, goos, goarch string) bool {
	value = strings.TrimSpace(value)
	if value == "*" {
		return true
	}
	parts := strings.Split(value, "-")
	if len(parts) != 2 {
		return false
	}
	return (parts[0] == "*" || parts[0] == goos) &&
		(parts[1] == "*" || parts[1] == goarch)
}

func updateAppMatchesPlatform(app ManifestApp, goos, goarch string) bool {
	// schema 3 compatibility only. schema 4 uses the channel key and does not
	// infer platform from the asset name.
	return updateAssetMatchesPlatform(app.Asset, goos, goarch)
}

func updateAppUpdateMode(app ManifestApp) string {
	return strings.ToLower(strings.TrimSpace(app.UpdateMode))
}

func updateAppFormat(app ManifestApp) string {
	return strings.ToLower(strings.TrimSpace(app.Format))
}

func updateAppIsArchive(app ManifestApp) bool {
	switch updateAppFormat(app) {
	case "archive", "package", "bundle", "dmg", "zip", "tar", "tar.gz", "tar.xz", "tgz", "appimage":
		return true
	case "executable", "binary", "bin", "raw":
		return false
	default:
		return isUpdateArchiveAsset(app.Asset)
	}
}

func updateAppCanReplaceInPlace(app ManifestApp) bool {
	if updateAppIsArchive(app) {
		return false
	}
	switch updateAppUpdateMode(app) {
	case "manual", "package", "bundle", "unsupported", "none":
		return false
	case "in-place", "in_place", "inplace", "replace", "":
		return supportsInPlaceAppUpdate()
	default:
		return false
	}
}

func updateModeForApp(app ManifestApp) string {
	if updateAppUpdateMode(app) == "unsupported" {
		return updateModeUnsupported
	}
	if !updateAppMatchesPlatform(app, goruntime.GOOS, goruntime.GOARCH) {
		return updateModeUnsupported
	}
	if !updateAppCanReplaceInPlace(app) {
		return updateModeManual
	}
	return updateModeInPlace
}

func updateManifestAppMatches(m *ManifestV3, goos, goarch string) bool {
	if m == nil || strings.TrimSpace(m.App.Asset) == "" {
		return false
	}
	if m.Schema >= 4 {
		return m.channelKey == manifestChannelKey(goos, goarch)
	}
	return updateAppMatchesPlatform(m.App, goos, goarch)
}

func updateModeForManifest(m *ManifestV3, goos, goarch string) string {
	if m == nil || !updateManifestAppMatches(m, goos, goarch) {
		return updateModeUnsupported
	}
	if updateAppUpdateMode(m.App) == "unsupported" {
		return updateModeUnsupported
	}
	if !updateAppCanReplaceInPlace(m.App) {
		return updateModeManual
	}
	return updateModeInPlace
}

func isUpdateArchiveAsset(asset string) bool {
	name := updateAssetBase(asset)
	for _, suffix := range []string{".zip", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".dmg", ".pkg", ".app.zip"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func updateAssetCanReplaceInPlace(asset string) bool {
	return supportsInPlaceAppUpdate() && !isUpdateArchiveAsset(asset)
}

func updateArtifactExtension(asset string) string {
	name := updateAssetBase(asset)
	for _, suffix := range []string{".tar.gz", ".tar.xz", ".app.zip", ".zip", ".tgz", ".txz", ".dmg", ".pkg"} {
		if strings.HasSuffix(name, suffix) {
			return suffix
		}
	}
	return ""
}

func updateAppArtifactExtension(app ManifestApp) string {
	if ext := updateArtifactExtension(app.Asset); ext != "" {
		return ext
	}
	switch updateAppFormat(app) {
	case "tar.gz", "tgz":
		return ".tar.gz"
	case "tar.xz", "txz":
		return ".tar.xz"
	case "zip", "app.zip":
		return ".zip"
	case "dmg":
		return ".dmg"
	case "pkg":
		return ".pkg"
	default:
		return ""
	}
}

// preserveUpdateArtifact 保存不能原地替换的发布包。文件名保留资产后缀，
// 让用户/系统能按类型打开，而不是把 tar.gz 或 DMG 误显示成可执行文件。
func preserveUpdateArtifact(next, asset string) (string, error) {
	if strings.TrimSpace(next) == "" {
		return "", errors.New("更新文件路径为空")
	}
	var parents []string
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		parents = append(parents, filepath.Join(home, "Downloads"))
	}
	if configDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(configDir) != "" {
		parents = append(parents, filepath.Join(configDir, "pwnbox", "updates"))
	}
	if len(parents) == 0 {
		return "", errors.New("没有可用的用户目录")
	}
	base := "pwnbox-update-" + time.Now().Format("20060102-150405")
	if ext := updateArtifactExtension(asset); ext != "" {
		base += ext
	}
	var lastErr error
	for _, parent := range parents {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			lastErr = err
			continue
		}
		for i := 0; ; i++ {
			name := base
			if i > 0 {
				name = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(base, updateArtifactExtension(asset)), i, updateArtifactExtension(asset))
			}
			dst := filepath.Join(parent, name)
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			mode := os.FileMode(0o755)
			if updateArtifactExtension(asset) != "" {
				mode = 0o644
			}
			if err := copyFile(next, dst, mode); err != nil {
				lastErr = err
				break
			}
			return dst, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可写的更新保存目录")
	}
	return "", lastErr
}

func updatePatchMatchesPlatform(asset, goos, goarch string) bool {
	// macOS 的发布边界是整包替换，bsdiff 只对应裸二进制。
	if normalizeGOOS(goos) == "darwin" {
		return false
	}
	return updateAssetMatchesPlatform(asset, goos, goarch)
}

func updatePatchMatchesManifestPlatform(patch ManifestPatch, goos, goarch string) bool {
	if !updatePatchMatchesPlatform(patch.Asset, goos, goarch) {
		return false
	}
	if len(patch.Platforms) == 0 {
		return true
	}
	for _, candidate := range patch.Platforms {
		if updatePlatformConstraintMatches(candidate, goos, goarch) {
			return true
		}
	}
	return false
}

func updatePatchMatchesManifest(m *ManifestV3, patch ManifestPatch, goos, goarch string) bool {
	if m == nil || updateAppIsArchive(m.App) {
		return false
	}
	if m.Schema >= 4 {
		if len(patch.Platforms) == 0 {
			return true
		}
		for _, candidate := range patch.Platforms {
			constraint, ok := parseStrictComponentPlatform(candidate)
			if ok && componentDimensionMatches(constraint.os, goos) && componentDimensionMatches(constraint.arch, goarch) {
				return true
			}
		}
		return false
	}
	return updatePatchMatchesManifestPlatform(patch, goos, goarch)
}

type updateManifestChannel struct {
	App        ManifestApp         `json:"app"`
	Components []ManifestComponent `json:"components"`
}

type updateManifestEnvelope struct {
	Schema     int                              `json:"schema"`
	Generated  string                           `json:"generated"`
	App        ManifestApp                      `json:"app"`
	Components []ManifestComponent              `json:"components"`
	Channels   map[string]updateManifestChannel `json:"channels"`
}

// updateManifestChannelKey intentionally does not normalize aliases. The
// release contract uses the exact GOOS-GOARCH spelling.
func updateManifestChannelKey(goos, goarch string) string {
	return manifestChannelKey(goos, goarch)
}

// Kept as a source-compatible helper for older package tests; channel lookup
// itself uses the exact key and never calls alias normalization.
func normalizeUpdateManifestChannelKey(key string) string {
	return strings.TrimSpace(key)
}

func selectUpdateManifestChannel(env updateManifestEnvelope) ManifestV3 {
	return selectUpdateManifestChannelFor(env, goruntime.GOOS, goruntime.GOARCH)
}

func selectUpdateManifestChannelFor(env updateManifestEnvelope, goos, goarch string) ManifestV3 {
	m := ManifestV3{
		Schema:     env.Schema,
		Generated:  env.Generated,
		App:        env.App,
		Components: env.Components,
	}
	if env.Schema < 4 {
		markManifestComponents(&m)
		return m
	}
	if raw, err := json.Marshal(env); err == nil {
		m.rawJSON = raw
		var envelope struct {
			Channels map[string]json.RawMessage `json:"channels"`
		}
		if json.Unmarshal(raw, &envelope) == nil {
			m.Channels = envelope.Channels
		}
	}

	key := updateManifestChannelKey(goos, goarch)
	if channel, ok := env.Channels[key]; ok {
		m.App = channel.App
		m.Components = channel.Components
		m.channelKey = key
		markManifestComponents(&m)
		return m
	}
	if key == "windows-amd64" {
		// The top-level mirror is only for the Windows amd64 channel.
		m.channelKey = key
		markManifestComponents(&m)
		return m
	}
	m.App = ManifestApp{}
	m.Components = manifestComponentsForPlatform(env.Components, env.Schema, goos, goarch)
	m.channelKey = ""
	markManifestComponents(&m)
	return m
}

// downloadManifest 只负责联网取清单，缓存策略在 loadManifest 里。
func downloadManifest() (*ManifestV3, error) {
	req, err := http.NewRequest(http.MethodGet, updateManifestURL(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", fetchUA())
	req.Header.Set("Accept", "application/json")
	// 清单和资产共用同一套代理与重定向策略，避免清单能下、资产却在 302 后失效。
	client := newFetchClient()
	client.Timeout = 20 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接更新服务器：%s", redactProxyText(err.Error()))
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
	if m.Schema < 3 || (m.Schema >= 4 && !manifestUsable(&m)) {
		return nil, errors.New("manifest 格式不受支持（需要 schema 3 或 schema 4 channels）")
	}
	if m.Schema < 4 && (m.App.Version == "" || m.App.Asset == "") {
		return nil, errors.New("manifest 缺少 app 版本或资产")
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
	return installDirFor(goruntime.GOOS, exe)
}

func updateExecutablePathFor(goos, exe, dir string) string {
	if bundle := appBundlePathFor(goos, exe); bundle != "" {
		cleanDir := filepath.Clean(dir)
		if samePathFor(goos, bundle, cleanDir) || samePathFor(goos, filepath.Dir(bundle), cleanDir) ||
			samePathFor(goos, filepath.Join(bundle, "Contents", "MacOS"), cleanDir) {
			return appExecutablePathFor(goos, exe)
		}
	}
	return filepath.Join(dir, appExeNameFor(goos))
}

func updateExecutablePathForDir(dir string) string {
	exe, err := os.Executable()
	if err != nil {
		return filepath.Join(dir, appExeName())
	}
	return updateExecutablePathFor(goruntime.GOOS, exe, dir)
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
	// UpdateMode 描述当前通道的更新边界：in-place、manual 或 unsupported。
	UpdateMode string `json:"updateMode"`
	// CanAutoUpdate 表示当前平台/资产支持自动替换且安装目录可写；false 时按平台提示手动安装或请求授权。
	CanAutoUpdate bool `json:"canAutoUpdate"`
}

func (a *App) CheckUpdate() UpdateStatus {
	return a.checkUpdateIn(installDir())
}

func (a *App) checkUpdateIn(dir string) UpdateStatus {
	st := UpdateStatus{Current: appVersion, UpdateMode: updateModeUnsupported}
	m, err := loadManifest()
	if err != nil {
		st.Note = err.Error()
		return st
	}
	if m.Schema >= 4 && m.channelKey == "" {
		st.Note = fmt.Sprintf("当前发布清单没有 %s-%s 通道", goruntime.GOOS, goruntime.GOARCH)
		return st
	}
	// 内置快照只带组件，没有 app 段；它不能作为应用更新依据。
	if m.App.Version == "" || m.App.Sha256 == "" {
		st.Note = "当前用的是离线清单，连网后再检查更新"
		return st
	}
	if !updateManifestAppMatches(m, goruntime.GOOS, goruntime.GOARCH) {
		if m.Schema < 4 && goruntime.GOOS != "windows" && isWindowsOnlyAsset(m.App.Asset) {
			st.Note = "当前发布清单仅提供 Windows 主程序，当前平台请从源码更新"
		} else {
			st.Note = fmt.Sprintf("当前发布清单没有适用于 %s/%s 的更新资产", goruntime.GOOS, goruntime.GOARCH)
		}
		return st
	}

	st.UpdateMode = updateModeForManifest(m, goruntime.GOOS, goruntime.GOARCH)
	st.Latest = m.App.Version
	st.Published = m.Generated
	st.FullSize = m.App.Size
	st.CanAutoUpdate = st.UpdateMode == updateModeInPlace && dirWritable(dir)
	if st.UpdateMode == updateModeUnsupported {
		st.Note = "当前平台暂不支持应用内更新，请从 Release 手动安装"
		return st
	}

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
	if st.UpdateMode == updateModeInPlace && !updateAppIsArchive(m.App) {
		for _, p := range m.App.Patches {
			if p.From == appVersion && updatePatchMatchesManifest(m, p, goruntime.GOOS, goruntime.GOARCH) {
				st.PatchAsset = p.Asset
				st.DownloadSize = p.Size
				break
			}
		}
	}
	if st.PatchAsset == "" {
		st.DownloadSize = m.App.Size
	}
	if st.UpdateMode == updateModeManual {
		st.Note = "当前平台需要完整应用包；下载后会保留文件并提示手动安装"
	} else if !st.CanAutoUpdate {
		st.Note = "安装目录不可写；更新时会按当前平台能力请求授权或提示手动替换"
	}

	// 顺带提示组件落后情况，不阻塞应用更新。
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

// ApplyUpdate 下载当前 channel 的更新物；裸 binary 原地替换，归档包保存后提示手动安装。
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
	if !updateManifestAppMatches(m, goruntime.GOOS, goruntime.GOARCH) {
		return fmt.Errorf("更新资产 %s 不适用于当前平台 %s/%s", m.App.Asset, goruntime.GOOS, goruntime.GOARCH)
	}
	mode := updateModeForManifest(m, goruntime.GOOS, goruntime.GOARCH)
	if mode == updateModeUnsupported {
		return errors.New("当前平台暂不支持应用内更新，请从 Release 手动安装")
	}

	// 归档包和显式 manual 通道只保存发布物，不进入裸 binary replace。
	writable := mode == updateModeInPlace && dirWritable(dir)
	staging := filepath.Join(dir, ".update")
	if !writable {
		staging = filepath.Join(os.TempDir(), fmt.Sprintf("pwnbox-update-%d", os.Getpid()))
	}
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(staging)

	target := updateExecutablePathForDir(dir)
	nextName := filepath.Base(target)
	if updateAppIsArchive(m.App) {
		nextName = filepath.Base(updateAssetBase(m.App.Asset))
		if ext := updateAppArtifactExtension(m.App); ext != "" && filepath.Ext(nextName) == "" {
			nextName += ext
		}
	}
	next := filepath.Join(staging, nextName)

	prepared := false
	if st.PatchAsset != "" && mode == updateModeInPlace && !updateAppIsArchive(m.App) {
		a.emitUpdate("download", 0, "下载差分补丁")
		patchPath := filepath.Join(staging, "delta.bsdiff")
		sum := ""
		for _, p := range m.App.Patches {
			if p.Asset == st.PatchAsset && updatePatchMatchesManifest(m, p, goruntime.GOOS, goruntime.GOARCH) {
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

	if mode == updateModeManual || updateAppIsArchive(m.App) {
		a.emitUpdate("install", 90, "保存完整更新包")
		assetForSave := m.App.Asset
		if ext := updateAppArtifactExtension(m.App); ext != "" && updateArtifactExtension(assetForSave) == "" {
			assetForSave += ext
		}
		savedTo, saveErr := preserveUpdateArtifact(next, assetForSave)
		if saveErr != nil {
			return fmt.Errorf("当前更新资产需要手动安装，但保存更新包失败：%w", saveErr)
		}
		a.emitUpdate("done", 100, "安装包已保存到 "+savedTo)
		_ = openInFileManager(filepath.Dir(savedTo))
		return nil
	}

	a.emitUpdate("install", 90, "替换主程序")
	if !writable {
		// 目标目录只读：仅裸 binary 走平台提权助手。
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
	tmp := filepath.Join(filepath.Dir(target), filepath.Base(target)+".new")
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
	exe := updateExecutablePathForDir(dir)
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
	dirs := []string{dir}
	if exe, err := os.Executable(); err == nil {
		if executableDir := appExecutableDirFor(goruntime.GOOS, exe); executableDir != "" && !samePath(executableDir, dir) {
			dirs = append(dirs, executableDir)
		}
	}
	for _, current := range dirs {
		_ = os.RemoveAll(filepath.Join(current, ".update"))
		_ = os.RemoveAll(filepath.Join(current, filepath.Base(updateExecutablePathForDir(current))+".new"))
	}
	if time.Since(processStart) < 20*time.Second {
		go func() {
			time.Sleep(20 * time.Second)
			for _, current := range dirs {
				removeOldBackups(current)
			}
		}()
		return
	}
	for _, current := range dirs {
		removeOldBackups(current)
	}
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

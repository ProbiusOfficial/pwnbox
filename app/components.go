// 组件（runtime / qemu / 内核 / 镜像）的清单、状态与安装。
//
// 一个裸 pwnbox.exe 只有 12.6MB，首次运行要把这几样从互联网拉下来：
//
//	runtime   25MB  L1  没它就起不了本地服务，必须同步装完才能进主界面
//	qemu     169MB  L2  没它起不了虚拟机
//	kernel    56MB  L2  没它虚拟机没有内核
//	image    546MB  L3  没它做不了题，可延后
//
// 状态判定以「文件在不在、大小对不对」为准，全量哈希只在首次登记和下载后做，
// 避免每次启动都去读 170MB 的 qemu。
package main

import (
	"archive/zip"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const componentEvent = "pwnbox:component"

// manifest_snapshot.json 是构建时打进 exe 的清单快照。
// 有了它，机器完全没网（甚至上面的缓存清单也没有）时，首启仍能列出四个组件并接受本地导入。
//
//go:embed manifest_snapshot.json
var embeddedManifest []byte

// ---------- manifest ----------

type ManifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Sha256 string `json:"sha256"`
}

type ManifestPatch struct {
	From   string `json:"from"`
	Asset  string `json:"asset"`
	Size   int64  `json:"size"`
	Sha256 string `json:"sha256"`
}

type ManifestApp struct {
	Version string          `json:"version"`
	Asset   string          `json:"asset"`
	Size    int64           `json:"size"`
	Sha256  string          `json:"sha256"`
	Patches []ManifestPatch `json:"patches"`
}

type ManifestComponent struct {
	ID       string         `json:"id"`
	Version  string         `json:"version"`
	Tier     int            `json:"tier"`
	Required bool           `json:"required"`
	Asset    string         `json:"asset"`
	Size     int64          `json:"size"`
	Sha256   string         `json:"sha256"`
	Kind     string         `json:"kind"`   // zip | file
	Target   string         `json:"target"` // install | data
	Files    []ManifestFile `json:"files"`
}

type ManifestV3 struct {
	Schema     int                 `json:"schema"`
	Generated  string              `json:"generated"`
	App        ManifestApp         `json:"app"`
	Components []ManifestComponent `json:"components"`
}

func (m *ManifestV3) component(id string) *ManifestComponent {
	for i := range m.Components {
		if m.Components[i].ID == id {
			return &m.Components[i]
		}
	}
	return nil
}

func manifestCachePath() string {
	_, dataRoot := componentRoots()
	return filepath.Join(dataRoot, "run", "manifest.json")
}

// loadManifest 按「联网 → 上次缓存 → 内置快照」逐级降级，
// 保证断网、没网、企业代理全都挡不住组件列表。
func loadManifest() (*ManifestV3, error) {
	if !offlineMode() {
		if m, err := downloadManifest(); err == nil {
			if raw, jerr := json.MarshalIndent(m, "", "  "); jerr == nil {
				_ = os.MkdirAll(filepath.Dir(manifestCachePath()), 0o755)
				_ = os.WriteFile(manifestCachePath(), raw, 0o644)
			}
			return m, nil
		}
	}
	if m, err := readCachedManifest(); err == nil {
		return m, nil
	}
	return parseEmbeddedManifest()
}

func parseEmbeddedManifest() (*ManifestV3, error) {
	var m ManifestV3
	if err := json.Unmarshal(embeddedManifest, &m); err != nil || len(m.Components) == 0 {
		return nil, errors.New("内置组件清单损坏，请重新下载程序")
	}
	return &m, nil
}

func readCachedManifest() (*ManifestV3, error) {
	raw, err := os.ReadFile(manifestCachePath())
	if err != nil {
		if offlineMode() {
			return nil, errors.New("离线模式下没有本地清单，请改用「导入离线包」")
		}
		return nil, err
	}
	var m ManifestV3
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ---------- 本地登记 ----------

type componentRecord struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	Sha256    string `json:"sha256"`
	Installed string `json:"installed"`
}

type componentState struct {
	Components map[string]componentRecord `json:"components"`
}

func componentStatePath() string {
	_, dataRoot := componentRoots()
	return filepath.Join(dataRoot, "run", "components.json")
}

func loadComponentState() componentState {
	st := componentState{Components: map[string]componentRecord{}}
	if raw, err := os.ReadFile(componentStatePath()); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if st.Components == nil {
		st.Components = map[string]componentRecord{}
	}
	return st
}

func saveComponentRecord(rec componentRecord) error {
	st := loadComponentState()
	st.Components[rec.ID] = rec
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(componentStatePath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(componentStatePath(), raw, 0o644)
}

// ---------- 状态 ----------

type ComponentStatus struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	Installed string `json:"installed"`
	Size      int64  `json:"size"`
	State     string `json:"state"` // ok | missing | outdated | unknown
	Detail    string `json:"detail"`
	Tier      int    `json:"tier"`
	Required  bool   `json:"required"`
}

// componentRoots 返回组件落地的两个根目录；测试里可替换成临时目录。
var componentRoots = func() (installRoot, dataRoot string) {
	return installDir(), currentDataDir()
}

func componentBaseDir(target string) string {
	ins, data := componentRoots()
	if target == "install" {
		return ins
	}
	return data
}

func isWindowsOnlyAsset(asset string) bool {
	lower := strings.ToLower(strings.TrimSpace(asset))
	return strings.Contains(lower, "win64") || strings.Contains(lower, "win32") || strings.HasSuffix(lower, ".exe")
}

// localFilesPresent 只看存在性与大小；哈希成本高，留到登记与下载后做。
func localFilesPresent(comp *ManifestComponent) (bool, string) {
	base := componentBaseDir(comp.Target)
	if comp.ID == "image" {
		// 不再写死 pwnbox/pwn/ubuntu24.json：镜像 tag 升版本时那一行会让「已导入」变成「缺失」，
		// 用户每次启动都被要求重新导入 545MB。
		if p := imageManifestPathIn(base); p != "" {
			return true, ""
		}
		return false, "镜像未导入"
	}
	if goruntime.GOOS != "windows" {
		switch comp.ID {
		case "runtime":
			if _, err := runtimePath(); err == nil {
				return true, ""
			}
			return false, "未找到 " + runtimeBinaryName()
		case "qemu":
			exe, _ := os.Executable()
			if findQEMUBinary(exe) != "" {
				return true, ""
			}
			return false, "未找到 " + qemuBinaryName() + "（请用系统包管理器安装 QEMU）"
		case "kernel":
			if note := assetProblem(base); note != "" {
				return false, note
			}
			return true, ""
		}
	}
	for _, f := range comp.Files {
		p := safeJoin(base, f.Path)
		if p == "" {
			return false, "清单路径非法：" + f.Path
		}
		st, err := os.Stat(p)
		if err != nil {
			return false, "缺少 " + f.Path
		}
		if f.Size > 0 && st.Size() != f.Size {
			return false, f.Path + " 大小不符"
		}
	}
	return true, ""
}

func (a *App) ComponentsStatus() []ComponentStatus {
	m, err := loadManifest()
	if err != nil {
		return nil
	}
	state := loadComponentState()
	out := make([]ComponentStatus, 0, len(m.Components))
	for i := range m.Components {
		c := &m.Components[i]
		st := ComponentStatus{
			ID: c.ID, Version: c.Version, Size: c.Size,
			Tier: c.Tier, Required: c.Required, State: "missing",
		}
		rec, hasRec := state.Components[c.ID]
		if hasRec {
			st.Installed = rec.Version
		}
		present, why := localFilesPresent(c)
		switch {
		case present && hasRec && rec.Version == c.Version:
			st.State = "ok"
			st.Detail = "已就绪"
		case present && !hasRec:
			// 老用户（或手工拷贝的目录）：文件在就认，补一条登记
			st.State = "ok"
			st.Installed = c.Version
			st.Detail = "已就绪（沿用本地文件）"
			_ = saveComponentRecord(componentRecord{ID: c.ID, Version: c.Version,
				Sha256: c.Sha256, Installed: time.Now().Format(time.RFC3339)})
		case present && hasRec && rec.Version != c.Version:
			st.State = "outdated"
			st.Detail = fmt.Sprintf("本地 %s，可升到 %s", rec.Version, c.Version)
		default:
			st.State = "missing"
			st.Detail = why
		}
		out = append(out, st)
	}
	return out
}

func (a *App) emitComp(id, phase string, pct int, msg string) {
	if a.ctx == nil {
		return
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	wailsRuntime.EventsEmit(a.ctx, componentEvent, map[string]any{
		"id": id, "phase": phase, "pct": pct, "msg": msg,
	})
}

// ---------- 安装 ----------

// FetchComponent 下载并安装一个组件，成功后写本地登记。
func (a *App) FetchComponent(id string) error {
	m, err := loadManifest()
	if err != nil {
		return err
	}
	comp := m.component(id)
	if comp == nil {
		return fmt.Errorf("清单里没有组件 %s", id)
	}
	if goruntime.GOOS != "windows" && isWindowsOnlyAsset(comp.Asset) {
		switch id {
		case "runtime":
			return fmt.Errorf("当前发布包仅提供 Windows 运行时，Linux 请从源码编译 %s", runtimeBinaryName())
		case "qemu":
			return errors.New("当前发布包仅提供 Windows QEMU，Linux 请通过系统包管理器安装 QEMU")
		default:
			return fmt.Errorf("组件 %s 仅提供 Windows 安装包", id)
		}
	}
	if offlineMode() {
		return errOffline
	}

	_, dataDir := componentRoots()
	if free, _ := diskSpace(dataDir); free > 0 {
		// 下载包 + 解开后的占用，留 256MB 余量
		if need := comp.Size*2 + 256<<20; free < need {
			return fmt.Errorf("磁盘空间不足：需要约 %s，可用 %s", humanMB(need), humanMB(free))
		}
	}

	dlDir := filepath.Join(dataDir, "run", "downloads")
	assetPath := filepath.Join(dlDir, comp.Asset)
	a.emitComp(id, "download", 0, "下载 "+comp.Asset)

	// 上次已经下好且校验过就直接用，不必重下
	if st, err := os.Stat(assetPath); err == nil && comp.Size > 0 && st.Size() == comp.Size {
		if sum, herr := fileSHASum(assetPath); herr == nil && strings.EqualFold(sum, comp.Sha256) {
			a.emitComp(id, "download", 100, "已有安装包，跳过下载")
			return a.installComponent(comp, assetPath)
		}
		_ = os.Remove(assetPath)
	}

	if err := fetchAsset(comp.Asset, assetPath, comp.Sha256, comp.Size, func(pct int, read, total int64) {
		a.emitComp(id, "download", pct, fmt.Sprintf("下载 %s  %s / %s", comp.Asset, humanMB(read), humanMB(total)))
	}); err != nil {
		a.emitComp(id, "error", 0, err.Error())
		return err
	}
	return a.installComponent(comp, assetPath)
}

func (a *App) installComponent(comp *ManifestComponent, assetPath string) error {
	a.emitComp(comp.ID, "install", 60, "校验 "+comp.Asset)
	sum, err := fileSHASum(assetPath)
	if err != nil || !strings.EqualFold(sum, comp.Sha256) {
		a.emitComp(comp.ID, "error", 0, comp.Asset+" 校验失败")
		return fmt.Errorf("%s 校验失败", comp.Asset)
	}

	switch comp.Kind {
	case "zip":
		if err := a.installZip(comp, assetPath); err != nil {
			a.emitComp(comp.ID, "error", 0, err.Error())
			return err
		}
	case "file":
		if err := a.installSingleFile(comp, assetPath); err != nil {
			a.emitComp(comp.ID, "error", 0, err.Error())
			return err
		}
	default:
		return fmt.Errorf("未知组件类型 %s", comp.Kind)
	}

	if err := saveComponentRecord(componentRecord{ID: comp.ID, Version: comp.Version,
		Sha256: comp.Sha256, Installed: time.Now().Format(time.RFC3339)}); err != nil {
		return err
	}
	a.emitComp(comp.ID, "done", 100, "已就绪")
	return nil
}

func (a *App) installZip(comp *ManifestComponent, zipPath string) error {
	base := componentBaseDir(comp.Target)
	if base == "" {
		return errors.New("无法定位安装目录")
	}
	a.emitComp(comp.ID, "install", 65, "解压 "+comp.Asset)
	if err := a.unzipInto(zipPath, base, comp.ID); err != nil {
		return err
	}
	a.emitComp(comp.ID, "install", 90, "复核文件")
	for _, f := range comp.Files {
		p := safeJoin(base, f.Path)
		if p == "" {
			return fmt.Errorf("清单路径非法：%s", f.Path)
		}
		got, err := fileSHASum(p)
		if err != nil {
			return fmt.Errorf("%s 缺失：%w", f.Path, err)
		}
		if !strings.EqualFold(got, f.Sha256) {
			return fmt.Errorf("%s 校验失败", f.Path)
		}
	}
	return nil
}

// installSingleFile 目前只用于镜像：落地后交给 daemon 导入。
func (a *App) installSingleFile(comp *ManifestComponent, assetPath string) error {
	if len(comp.Files) == 0 {
		return errors.New("清单缺少文件信息")
	}
	_, dataRoot := componentRoots()
	incoming := filepath.Join(dataRoot, "incoming")
	if err := os.MkdirAll(incoming, 0o755); err != nil {
		return err
	}
	dst := safeJoin(incoming, comp.Files[0].Path)
	if dst == "" {
		return fmt.Errorf("清单里的镜像文件名非法：%s", comp.Files[0].Path)
	}
	a.emitComp(comp.ID, "install", 65, "落地镜像包")
	if err := moveFile(assetPath, dst); err != nil {
		return err
	}
	a.emitComp(comp.ID, "install", 75, "导入镜像（耗时取决于磁盘）")
	if _, err := a.importImageFrom(dst); err != nil {
		return fmt.Errorf("镜像导入失败：%w", err)
	}
	return nil
}

// unzipInto 解压到 base，逐条目防目录穿越。
func (a *App) unzipInto(zipPath, base, tag string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	total := len(zr.File)
	for i, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		dst := safeJoin(base, f.Name)
		if dst == "" {
			return fmt.Errorf("压缩包条目路径非法：%s", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return err
		}
		_, cerr := io.CopyBuffer(out, rc, make([]byte, fetchBuffer))
		out.Close()
		rc.Close()
		if cerr != nil {
			return cerr
		}
		if total > 0 && i%25 == 0 {
			// 大包（qemu 287 个文件）也要动进度条，否则长时间停在 65%
			a.emitComp(tag, "install", 65+int(float64(i)*25/float64(total)),
				fmt.Sprintf("解压 %d/%d", i+1, total))
		}
	}
	return nil
}

// safeJoin 只允许 base 之内的相对路径，挡住 ../ 与绝对路径。
func safeJoin(base, rel string) string {
	if base == "" || rel == "" {
		return ""
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "://") {
		return ""
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return ""
	}
	dst := filepath.Join(base, clean)
	absBase, err1 := filepath.Abs(base)
	absDst, err2 := filepath.Abs(dst)
	if err1 != nil || err2 != nil {
		return ""
	}
	if absDst != absBase && !strings.HasPrefix(absDst, absBase+string(os.PathSeparator)) {
		return ""
	}
	return dst
}

func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	mode := os.FileMode(0o644)
	if st, serr := os.Stat(src); serr == nil {
		mode = st.Mode().Perm()
	}
	// 跨卷 rename 会失败，退回复制
	if err := copyFile(src, dst, mode); err != nil {
		return err
	}
	return os.Remove(src)
}

func humanMB(n int64) string {
	if n <= 0 {
		return "—"
	}
	if n < 1<<20 {
		return fmt.Sprintf("%d KB", n>>10)
	}
	if n < 1<<30 {
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

// ExportComponents 把数据目录里的大件打成 zip，供离线分发（不含虚拟机磁盘）。
func (a *App) ExportComponents(dst string) error {
	dst = strings.TrimSpace(dst)
	if dst == "" {
		return errors.New("请选择导出位置")
	}
	dataDir := currentDataDir()
	roots := []string{"qemu", "initramfs", "kernels", "incoming"}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	count := 0
	for _, root := range roots {
		base := filepath.Join(dataDir, root)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.Walk(base, func(p string, info os.FileInfo, werr error) error {
			if werr != nil || info.IsDir() {
				return werr
			}
			rel, rerr := filepath.Rel(dataDir, p)
			if rerr != nil {
				return rerr
			}
			arc := filepath.ToSlash(rel)
			w, cerr := zw.Create(arc)
			if cerr != nil {
				return cerr
			}
			in, oerr := os.Open(p)
			if oerr != nil {
				return oerr
			}
			defer in.Close()
			_, cerr = io.CopyBuffer(w, in, make([]byte, fetchBuffer))
			count++
			return cerr
		})
		if err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// ---------- 裸 exe 在线安装 ----------

// PrepareInstall 只做目录创建与设置登记，不释放任何文件。
// 裸 pwnbox.exe（12.6MB）走这条路：目录先备好，组件随后从网上拉。
func (a *App) PrepareInstall(installDir, dataDir string) error {
	installDir = strings.TrimSpace(installDir)
	dataDir = strings.TrimSpace(dataDir)
	if installDir == "" || dataDir == "" {
		return errors.New("安装位置与数据目录都必须填写")
	}
	// 目录选择阶段的硬校验：逗号/不可写/空间不足，一律提前说清楚。
	if err := validateSetupPaths(installDir, dataDir); err != nil {
		return err
	}
	for _, sub := range []string{"initramfs", "kernels", "images", "run", "incoming"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o755); err != nil {
			return fmt.Errorf("创建数据目录失败: %w", err)
		}
	}
	// 只写目标安装目录（或用户配置目录），绝不写「当前 exe 所在目录」——
	// 否则从下载目录运行时会在别人的文件夹里留下 pwnbox-settings.json。
	if err := saveSettingsIn(installDir, appSettings{DataDir: dataDir, InstallDir: installDir}); err != nil {
		return fmt.Errorf("写入设置失败: %w", err)
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	destExe := filepath.Join(installDir, appBinaryName())
	if !samePath(exe, destExe) {
		if err := copyFile(exe, destExe, 0o755); err != nil {
			return fmt.Errorf("复制主程序到安装目录失败: %w", err)
		}
	}
	_ = registerInstall(installDir, dataDir)
	return nil
}

// StartRuntime 在组件就位后把本地服务拉起来（首装最后一步）。
func (a *App) StartRuntime() error {
	if err := a.ensureDaemon(); err != nil {
		return fmt.Errorf("本地服务未能启动：%w", err)
	}
	return nil
}

// ---------- 本地导入 ----------

var componentNames = map[string]string{
	"runtime": "运行时",
	"qemu":    "QEMU 虚拟机体",
	"kernel":  "启动内核",
	"image":   "工具链镜像",
}

// ImportComponentDialog 弹出文件选择框，把选中文件当作某个组件的安装包。
// 网络差、机房没网、或者想用网盘下的包时走这条路。
func (a *App) ImportComponentDialog(id string) (string, error) {
	m, err := loadManifest()
	if err != nil {
		return "", err
	}
	comp := m.component(id)
	if comp == nil {
		return "", fmt.Errorf("清单里没有组件 %s", id)
	}

	name := componentNames[comp.ID]
	if name == "" {
		name = comp.ID
	}
	filters := []wailsRuntime.FileFilter{{DisplayName: "组件包 (*.zip)", Pattern: "*.zip"}}
	if comp.Kind != "zip" {
		filters = []wailsRuntime.FileFilter{{DisplayName: "镜像包 (*.tar, *.oci)", Pattern: "*.tar;*.oci"}}
	}
	path, err := wailsRuntime.OpenFileDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:   "选择「" + name + "」的安装包",
		Filters: filters,
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(path) == "" {
		return "已取消", nil
	}
	return a.ImportComponent(id, path)
}

// ImportComponent 从本地文件安装组件。
//
// 校验口径：**以解压后的文件内容为准**，而不是压缩包本身的 sha256。
// 重新打包（换压缩级别、换 zip 工具）会让包哈希变但内容不变，那种情况不该拦；
// 反过来包里少了文件、或者内容确实是别的版本，必须报出来。
func (a *App) ImportComponent(id, path string) (string, error) {
	m, err := loadManifest()
	if err != nil {
		return "", err
	}
	comp := m.component(id)
	if comp == nil {
		return "", fmt.Errorf("清单里没有组件 %s", id)
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("读不到这个文件：%w", err)
	}
	if st.IsDir() {
		return "", errors.New("请选文件，不要选目录")
	}

	note := ""
	if comp.Size > 0 && st.Size() != comp.Size {
		note = fmt.Sprintf("体积与清单不同（%s / 期望 %s）", humanMB(st.Size()), humanMB(comp.Size))
	}

	a.emitComp(id, "install", 60, "校验 "+filepath.Base(path))
	switch comp.Kind {
	case "zip":
		base := componentBaseDir(comp.Target)
		if base == "" {
			return "", errors.New("无法定位安装目录")
		}
		a.emitComp(id, "install", 65, "解压 "+filepath.Base(path))
		if err := a.unzipInto(path, base, id); err != nil {
			return "", err
		}
		missing, mismatched := verifyComponentFiles(comp)
		if len(missing) > 0 {
			a.emitComp(id, "error", 0, "包内缺少文件")
			return "", fmt.Errorf("这个包里缺少：%s", strings.Join(shortList(missing), "、"))
		}
		if len(mismatched) > 0 {
			note = joinNote(note, fmt.Sprintf("%d 个文件与清单不一致，可能是别的版本", len(mismatched)))
		}

	case "file":
		if len(comp.Files) == 0 {
			return "", errors.New("清单缺少文件信息")
		}
		_, dataRoot := componentRoots()
		incoming := filepath.Join(dataRoot, "incoming")
		if err := os.MkdirAll(incoming, 0o755); err != nil {
			return "", err
		}
		dst := safeJoin(incoming, comp.Files[0].Path)
		if dst == "" {
			return "", fmt.Errorf("清单里的镜像文件名非法：%s", comp.Files[0].Path)
		}
		a.emitComp(id, "install", 70, "落地镜像包")
		if err := copyFile(path, dst, 0o644); err != nil {
			return "", err
		}
		a.emitComp(id, "install", 75, "导入镜像（耗时取决于磁盘）")
		if _, err := a.importImageFrom(dst); err != nil {
			return "", fmt.Errorf("镜像导入失败：%w", err)
		}

	default:
		return "", fmt.Errorf("未知组件类型 %s", comp.Kind)
	}

	if err := saveComponentRecord(componentRecord{
		ID: comp.ID, Version: comp.Version, Sha256: comp.Sha256,
		Installed: time.Now().Format(time.RFC3339),
	}); err != nil {
		return note, err
	}
	a.emitComp(id, "done", 100, "已就绪")
	return note, nil
}

// verifyComponentFiles 逐文件比对，返回缺失与不一致两组（都不为空说明包能用但版本存疑）。
func verifyComponentFiles(comp *ManifestComponent) (missing, mismatched []string) {
	base := componentBaseDir(comp.Target)
	for _, f := range comp.Files {
		p := safeJoin(base, f.Path)
		if p == "" {
			missing = append(missing, f.Path)
			continue
		}
		got, err := fileSHASum(p)
		if err != nil {
			missing = append(missing, f.Path)
			continue
		}
		if !strings.EqualFold(got, f.Sha256) {
			mismatched = append(mismatched, f.Path)
		}
	}
	return
}

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "；" + b
}

func shortList(items []string) []string {
	const max = 4
	if len(items) <= max {
		return items
	}
	out := append([]string{}, items[:max]...)
	return append(out, fmt.Sprintf("等 %d 项", len(items)))
}

// ImportBundleDialog 导入一整包离线组件（qemu / 内核 / 镜像按目录结构解到数据目录）。
func (a *App) ImportBundleDialog() (string, error) {
	path, err := wailsRuntime.OpenFileDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:   "选择离线包（导出组件包生成的那个 zip）",
		Filters: []wailsRuntime.FileFilter{{DisplayName: "离线包 (*.zip)", Pattern: "*.zip"}},
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(path) == "" {
		return "已取消", nil
	}
	return a.ImportBundle(path)
}

// ImportBundle 把离线包解开到数据目录。
// 包内结构就是导出时的 data/ 结构（qemu/、initramfs/、kernels/、incoming/），
// 所以不必逐个组件判断，解完重新扫一遍状态即可。
func (a *App) ImportBundle(path string) (string, error) {
	installRoot, dataRoot := componentRoots()
	if dataRoot == "" {
		return "", errors.New("无法定位数据目录")
	}
	a.emitComp("bundle", "install", 5, "解压离线包")
	if err := a.unzipInto(path, dataRoot, "bundle"); err != nil {
		return "", err
	}

	var notes []string

	// 运行时不属于数据目录，包里放在根上，得挪到安装目录才认
	rtName := runtimeBinaryName()
	rtSrc := filepath.Join(dataRoot, rtName)
	if _, err := os.Stat(rtSrc); err == nil {
		a.emitComp("bundle", "install", 70, "安放运行时")
		if err := moveFile(rtSrc, filepath.Join(installRoot, rtName)); err != nil {
			notes = append(notes, "运行时没能落到安装目录："+err.Error())
		}
	}

	// 文件都已就位，按清单核对一遍再登记，状态立刻能变绿。
	// 核对不上的要说明原因——否则用户只看到「未安装」，不知道缺什么。
	if m, err := loadManifest(); err == nil {
		a.emitComp("bundle", "install", 75, "核对文件")
		var incomplete []string
		for i := range m.Components {
			c := &m.Components[i]
			if c.Kind != "zip" {
				continue
			}
			ok, why := localFilesPresent(c)
			if !ok {
				incomplete = append(incomplete, fmt.Sprintf("%s（%s）", c.ID, why))
				continue
			}
			_ = saveComponentRecord(componentRecord{
				ID: c.ID, Version: c.Version, Sha256: c.Sha256,
				Installed: time.Now().Format(time.RFC3339),
			})
		}
		if len(incomplete) > 0 {
			notes = append(notes, "导入后仍不完整："+strings.Join(incomplete, "、"))
		}
	}

	// 包里带了镜像 tar 就顺手导进去，省得用户再点一次
	matches, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.tar"))
	matches2, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.oci"))
	matches = append(matches, matches2...)
	if len(matches) > 0 {
		a.emitComp("bundle", "install", 80, "导入镜像（耗时取决于磁盘）")
		if _, err := a.importImageFrom(matches[0]); err != nil {
			notes = append(notes, "镜像导入失败："+err.Error())
		}
	}

	a.emitComp("bundle", "done", 100, "离线包已导入")
	return strings.Join(notes, "；"), nil
}

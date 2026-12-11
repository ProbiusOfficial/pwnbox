// 组件（runtime / qemu / 内核 / 镜像）的清单、状态与安装。
//
// 裸 pwnbox.exe 约 12.6MB，首次运行时需从网络下载以下组件：
//
//	runtime   25MB  L1  本地服务必需，须同步安装完成后才能进入主界面
//	qemu     169MB  L2  启动虚拟机必需
//	kernel    56MB  L2  虚拟机内核
//	image    546MB  L3  练习环境必需，可延后安装
//
// 状态判定以「文件是否存在、大小是否一致」为准，全量哈希仅在首次登记和下载后执行，
// 避免每次启动读取 170MB 的 qemu。
package main

import (
	"archive/zip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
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

// lastManifestErr 记录最近一次清单加载失败的原因。
// 以前非法清单 / 缓存损坏只会得到「空列表」，界面上就一句「没有可用清单」，
// 既误导（内置快照其实能用）又没法定位，所以这里把每一级的失败原因留给人看。
var (
	manifestErrMu sync.Mutex
	manifestErr   string
)

func setManifestErr(msg string) {
	manifestErrMu.Lock()
	manifestErr = msg
	manifestErrMu.Unlock()
}

// ComponentsError 把最近一次清单加载的具体原因交给界面显示。
func (a *App) ComponentsError() string {
	manifestErrMu.Lock()
	defer manifestErrMu.Unlock()
	return manifestErr
}

// loadManifest 按「联网 → 上次缓存 → 内置快照」逐级降级，
// 保证断网、没网、企业代理全都挡不住组件列表。
// 任何一级拿到的清单只要没有组件，都按“这一级失败”处理，继续往下一级走 ——
// 绝不把空清单当成成功，否则界面就只剩一句「没有可用清单」。
func loadManifest() (*ManifestV3, error) {
	var reasons []string

	if !offlineMode() {
		if m, err := downloadManifest(); err == nil {
			if raw, jerr := json.MarshalIndent(m, "", "  "); jerr == nil {
				_ = os.MkdirAll(filepath.Dir(manifestCachePath()), 0o755)
				_ = os.WriteFile(manifestCachePath(), raw, 0o644)
			}
			setManifestErr("")
			return m, nil
		} else {
			reasons = append(reasons, "联网："+err.Error())
		}
	}
	if m, err := readCachedManifest(); err == nil {
		setManifestErr("")
		return m, nil
	} else {
		reasons = append(reasons, "本地缓存："+err.Error())
	}
	if m, err := parseEmbeddedManifest(); err == nil {
		setManifestErr("")
		return m, nil
	} else {
		reasons = append(reasons, "内置快照："+err.Error())
	}

	msg := strings.Join(reasons, "；")
	setManifestErr(msg)
	logAppError("清单加载失败: " + msg)
	return nil, errors.New(msg)
}

// logAppError 把失败原因追加到 <数据目录>\run\app.log，事后能查。
// 不依赖日志框架：只在这种"用户看得见但说不清"的故障上写一行。
func logAppError(msg string) {
	// 走 componentRoots 而不是 currentDataDir：测试替换了根目录后不会写进用户真实数据目录。
	_, dataRoot := componentRoots()
	p := filepath.Join(dataRoot, "run", "app.log")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(time.Now().Format("2006-01-02 15:04:05") + " " + msg + "\n")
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
		return nil, fmt.Errorf("缓存清单损坏: %w", err)
	}
	// 只认 schema 3 且真的有组件：空清单不能当成“读取成功”
	if m.Schema < 3 || len(m.Components) == 0 {
		return nil, fmt.Errorf("缓存清单不完整（schema=%d，组件 %d 个）", m.Schema, len(m.Components))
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
	return configuredInstallDir(), currentDataDir()
}

func componentBaseDir(target string) string {
	ins, data := componentRoots()
	if target == "install" {
		return ins
	}
	return data
}

// isWindowsOnlyAsset 判断资产是不是 Windows 专用。
//
// 这是过渡判据：清单还没有平台字段之前，只能按命名约定挡一下。等 manifest schema 4
// 落地后改为读 components[].platforms（见 docs/release-multiplatform-plan.md）。
func isWindowsOnlyAsset(asset string) bool {
	lower := strings.ToLower(strings.TrimSpace(asset))
	return strings.Contains(lower, "win64") || strings.Contains(lower, "win32") || strings.HasSuffix(lower, ".exe")
}

func runtimeManifestFile(files []ManifestFile) *ManifestFile {
	if len(files) == 0 {
		return nil
	}
	for i := range files {
		if filepath.Base(filepath.FromSlash(files[i].Path)) == runtimeFileName() {
			return &files[i]
		}
	}
	return &files[0]
}

func localComponentDiff(path string, files []ManifestFile) bool {
	expected := runtimeManifestFile(files)
	if expected == nil {
		return false
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || expected.Size <= 0 || st.Size() == expected.Size {
		return false
	}
	if expected.Sha256 != "" {
		if sum, err := fileSHASum(path); err == nil && strings.EqualFold(sum, expected.Sha256) {
			return false
		}
	}
	return true
}

// checkComponentFiles 检查组件文件是否齐备。
//
// 判定「装没装」只看文件在不在；尺寸/哈希不同记为 diff（仅用于提示），不据此判成未安装。
// 之前的实现把字节数当判据，结果 runtime 在另一台机器/另一版 Go 上重编（或加不加 UPX）
// 就被报「大小不符」——哪怕组件版本号根本没变、协议完全一致。是否对版由版本号
// （components.json 与清单）表达，字节相等只用于保证「下载来的就是发布的那份」。
//
// 非 Windows 平台不随包分发 runtime / qemu：改用「本机能不能找到可用实例」判定
// （系统包管理器装的 QEMU、本地编译的 runtime），而不是去核对 Windows 资产的文件清单。
func checkComponentFiles(comp *ManifestComponent) (present, diff bool, why string) {
	base := componentBaseDir(comp.Target)
	if comp.ID == "image" {
		// 不再写死 pwnbox/pwn/ubuntu24.json：镜像 tag 升版本时那一行会让「已导入」变成「缺失」，
		// 用户每次启动都被要求重新导入 545MB。
		if p := imageManifestPathIn(base); p != "" {
			return true, false, ""
		}
		return false, false, "镜像未导入"
	}
	if goruntime.GOOS != "windows" {
		switch comp.ID {
		case "runtime":
			local := safeJoin(base, runtimeFileName())
			if local != "" && isExecutableFile(local) {
				return true, localComponentDiff(local, comp.Files), ""
			}
			if path, err := runtimePath(); err == nil {
				return true, localComponentDiff(path, comp.Files), ""
			}
			return false, false, "未找到 " + runtimeFileName()
		case "qemu":
			exe, _ := os.Executable()
			if findQEMUBinary(exe) != "" {
				return true, false, ""
			}
			return false, false, "未找到 " + qemuBinaryName() + "（请用系统包管理器安装 QEMU）"
		case "kernel":
			if note := assetProblemForArch(base, desktopVMArch); note != "" {
				return false, false, note
			}
			return true, false, ""
		}
	}
	for _, f := range comp.Files {
		p := safeJoin(base, f.Path)
		if p == "" {
			return false, false, "清单路径非法：" + f.Path
		}
		st, err := os.Stat(p)
		if err != nil {
			return false, false, "缺少 " + f.Path
		}
		if f.Size > 0 && st.Size() != f.Size {
			// 大小不同不立刻判死：哈希对上说明只是被重新打包过（压缩级别、UPX 等）。
			// 哈希也不同才算 diff —— 本地构建件正属此类，记提示而不阻塞。
			if f.Sha256 != "" {
				if sum, herr := fileSHASum(p); herr == nil && strings.EqualFold(sum, f.Sha256) {
					continue
				}
			}
			diff = true
		}
	}
	return true, diff, ""
}

// runtimeDiffNote 给首页自检用：实际会被拉起的那份 runtime 若与清单不是同一份构建，
// 给一句说明（可用性不变）。只读本地缓存/内置快照，不发网络请求。
func runtimeDiffNote(path string) string {
	m, err := readCachedManifest()
	if err != nil {
		m, err = parseEmbeddedManifest()
	}
	if err != nil {
		return ""
	}
	c := m.component("runtime")
	if c == nil {
		return ""
	}
	f := runtimeManifestFile(c.Files)
	if f == nil {
		return ""
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || f.Size <= 0 || st.Size() == f.Size {
		return ""
	}
	if f.Sha256 != "" {
		if sum, herr := fileSHASum(path); herr == nil && strings.EqualFold(sum, f.Sha256) {
			return ""
		}
	}
	return "本地构建，与官方包不同"
}

func (a *App) ComponentsStatus() []ComponentStatus {
	m, err := loadManifest()
	if err != nil {
		return nil
	}
	// 更新检查用的清单可以只有 app 节点；但“列组件”没有组件就等于失败，
	// 这时改用手上的内置快照（而不是把空列表丢给界面）。
	if len(m.Components) == 0 {
		emb, eerr := parseEmbeddedManifest()
		if eerr != nil {
			setManifestErr("清单里没有组件，内置快照也不可用：" + eerr.Error())
			logAppError("组件列表为空: " + eerr.Error())
			return nil
		}
		m = emb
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
		present, diff, why := checkComponentFiles(c)
		note := ""
		if diff {
			note = "文件与官方包不同（本地构建或重新打包），可用但建议重装"
		}
		switch {
		case present && hasRec && rec.Version == c.Version:
			st.State = "ok"
			st.Detail = "已就绪"
			if note != "" {
				st.Detail = note
			}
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

// compEmit 是进度事件的出口，抽成变量以便测试里换成一个记录器，
// 不用造一个假的 wails 上下文去接 EventsEmit。
var compEmit = func(ctx context.Context, id, phase string, pct int, msg string) {
	wailsRuntime.EventsEmit(ctx, componentEvent, map[string]any{
		"id": id, "phase": phase, "pct": pct, "msg": msg,
	})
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
	compEmit(a.ctx, id, phase, pct, msg)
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
			return fmt.Errorf("当前发布包仅提供 Windows 运行时，当前平台请从源码编译 %s", runtimeFileName())
		case "qemu":
			return errors.New("当前发布包仅提供 Windows QEMU，当前平台请通过系统包管理器安装 QEMU")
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
	if err := a.unzipInto(zipPath, base, comp.ID, 65, 25); err != nil {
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
//
// 进度按「已解压字节数」报，不按文件个数：离线包里经常是一个 500MB 的镜像 tar
// 配十几个小文件，按个数报会让进度条在 5% 上钉好几分钟，用户只能看到转圈。
// startPct/spanPct 是这次解压占整条进度的哪一段。
func (a *App) unzipInto(zipPath, base, tag string, startPct, spanPct int) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}

	var totalBytes uint64
	files := 0
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		totalBytes += f.UncompressedSize64
		files++
	}

	var doneBytes uint64
	var last time.Time
	lastPct := -1
	emit := func(force bool) {
		pct := startPct
		if totalBytes > 0 {
			pct = startPct + int(float64(doneBytes)/float64(totalBytes)*float64(spanPct))
		}
		// 快盘上大文件可能在 150ms 内解完。百分比前进时必须立即发一帧，
		// 同百分比内才按时间节流，否则测试和 UI 都只能看到 65% 与 90%。
		if !force && pct == lastPct && time.Since(last) < 150*time.Millisecond {
			return
		}
		last = time.Now()
		lastPct = pct
		a.emitComp(tag, "install", pct,
			fmt.Sprintf("解压 %d 个文件 · %s / %s", files, humanMB(int64(doneBytes)), humanMB(int64(totalBytes))))
	}
	emit(true)

	buf := make([]byte, fetchBuffer)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		dst := safeJoin(base, f.Name)
		if dst == "" {
			return fmt.Errorf("压缩包条目路径非法：%s", f.Name)
		}
		if err := ensureResolvedPathWithin(base, dst); err != nil {
			return fmt.Errorf("压缩包条目 %s: %w", f.Name, err)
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
		if err := out.Chmod(0o755); err != nil {
			rc.Close()
			out.Close()
			return err
		}
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				if _, werr := out.Write(buf[:n]); werr != nil {
					out.Close()
					rc.Close()
					return werr
				}
				doneBytes += uint64(n)
				emit(false)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				out.Close()
				rc.Close()
				return rerr
			}
		}
		out.Close()
		rc.Close()
	}
	emit(true)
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

// ensureResolvedPathWithin 在词法 safeJoin 之外再解析目标已有的祖先目录，防止
// data/qemu 等符号链接把解压/复制穿透到根目录之外。
func ensureResolvedPathWithin(base, target string) error {
	absBase, err := filepath.Abs(base)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if !isInside(absBase, absTarget) {
		return fmt.Errorf("目标不在根目录内")
	}
	resolvedBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return fmt.Errorf("无法解析根目录: %w", err)
	}
	probe := absTarget
	for {
		if _, err := os.Lstat(probe); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(probe)
		if samePath(parent, probe) {
			break
		}
		probe = parent
	}
	resolvedProbe, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return fmt.Errorf("无法解析目标祖先: %w", err)
	}
	if !isInside(resolvedBase, resolvedProbe) {
		return fmt.Errorf("目标祖先链接到根目录之外：%s", resolvedProbe)
	}
	return nil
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

// PrepareInstall 做目录创建、应用归位与设置登记，组件随后从网上拉取。
// 裸程序与不含 payload 的 macOS .app 都走这条路。
func (a *App) PrepareInstall(installDir, dataDir string) error {
	installDir = strings.TrimSpace(installDir)
	dataDir = strings.TrimSpace(dataDir)
	if installDir == "" || dataDir == "" {
		return errors.New("安装位置与数据目录都必须填写")
	}
	// 目录选择阶段的硬校验：逗号/不可写/空间不足，一律提前说清楚。
	// .app 已在当前目录时只使用现有 bundle，不要求 /Applications 可写。
	validateInstallDir := installDir
	if bundle := appBundlePath(); bundle != "" && samePath(installDir, filepath.Dir(bundle)) {
		validateInstallDir = ""
	}
	if err := validateSetupPaths(validateInstallDir, dataDir); err != nil {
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
	if bundle := appBundlePath(); bundle != "" {
		destBundle := filepath.Join(installDir, filepath.Base(bundle))
		if !samePath(bundle, destBundle) {
			var copied int64
			if err := copyTreeProgress(bundle, destBundle, &copied, func(string, int64) {}); err != nil {
				return fmt.Errorf("复制应用包到安装目录失败: %w", err)
			}
		}
	} else {
		destExe := filepath.Join(installDir, appExeName())
		if !samePath(exe, destExe) {
			if err := copyFile(exe, destExe, 0o755); err != nil {
				return fmt.Errorf("复制主程序到安装目录失败: %w", err)
			}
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
		return "", fmt.Errorf("无法读取该文件：%w", err)
	}
	if st.IsDir() {
		return "", errors.New("请选择文件，而非目录")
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
		if err := a.unzipInto(path, base, id, 65, 25); err != nil {
			return "", err
		}
		missing, mismatched := verifyComponentFiles(comp)
		if len(missing) > 0 {
			a.emitComp(id, "error", 0, "包内缺少文件")
			return "", fmt.Errorf("离线包缺少以下文件：%s", strings.Join(shortList(missing), "、"))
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
		a.emitComp(id, "install", 70, "落地镜像包 "+humanMB(st.Size()))
		if !samePath(path, dst) {
			// 以前这里走 copyFile：4KB 一块、没有进度回调，572MB 镜像在界面上就是
			// 进度条钉死不动 + 一个字都不变，看起来完全是卡死。
			total := st.Size()
			var copied int64
			emit := func(_ string, n int64) {
				pct := 70
				if total > 0 {
					pct = 70 + int(float64(n)/float64(total)*15)
				}
				a.emitComp(id, "install", pct,
					fmt.Sprintf("落地镜像包 %s / %s", humanMB(n), humanMB(total)))
			}
			if err := copyFileProgress(path, dst, "image", &copied, emit); err != nil {
				return "", err
			}
		}
		a.emitComp(id, "install", 85, "导入镜像（最慢的一步，取决于磁盘）")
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
		Title:   "选择组件离线包（.zip）",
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

// ImportBundle 先解到独立暂存区并核对，再合并进数据目录。这样外部整包不会
// 未经检查直接覆盖正在使用的 runtime，也不会把“文件不同”登记成官方原包。
func (a *App) ImportBundle(path string) (string, error) {
	installRoot, dataRoot := componentRoots()
	if dataRoot == "" || installRoot == "" {
		return "", errors.New("无法定位安装或数据目录")
	}
	if err := os.MkdirAll(dataRoot, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(dataRoot, ".bundle-import-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)

	a.emitComp("bundle", "install", 5, "解压离线包到暂存区")
	if err := a.unzipInto(path, staging, "bundle", 5, 62); err != nil {
		return "", err
	}

	var notes []string
	manifest, manifestErr := loadManifest()
	if manifestErr != nil {
		notes = append(notes, "组件清单不可用，运行时不会自动覆盖")
	}

	var runtimeSrc string
	if manifestErr == nil {
		a.emitComp("bundle", "install", 68, "核对暂存文件")
		for i := range manifest.Components {
			c := &manifest.Components[i]
			if c.Kind != "zip" {
				continue
			}
			if c.ID == "runtime" {
				candidates := []string{filepath.Join(staging, runtimeFileName())}
				if len(c.Files) > 0 {
					candidates = append(candidates, safeJoin(staging, c.Files[0].Path))
				}
				for _, candidate := range candidates {
					if candidate != "" && isExecutableFile(candidate) {
						runtimeSrc = candidate
						break
					}
				}
				if runtimeSrc != "" && localComponentDiff(runtimeSrc, c.Files) {
					notes = append(notes, "runtime 与清单构建不同，将按本地构建登记")
				}
				continue
			}
			var missing, mismatched []string
			for _, f := range c.Files {
				p := safeJoin(staging, f.Path)
				if p == "" {
					missing = append(missing, f.Path)
					continue
				}
				got, err := fileSHASum(p)
				if err != nil {
					missing = append(missing, f.Path)
					continue
				}
				if f.Sha256 != "" && !strings.EqualFold(got, f.Sha256) {
					mismatched = append(mismatched, f.Path)
				}
			}
			if len(missing) > 0 {
				notes = append(notes, fmt.Sprintf("%s 未完整包含（缺 %s）", c.ID, strings.Join(shortList(missing), "、")))
			} else if len(mismatched) > 0 {
				notes = append(notes, fmt.Sprintf("%s 有 %d 个文件与清单不同", c.ID, len(mismatched)))
			}
		}
	}

	if runtimeSrc != "" {
		a.emitComp("bundle", "install", 70, "安放运行时")
		if goruntime.GOOS == "darwin" && appBundlePath() != "" {
			notes = append(notes, "macOS .app 使用包内 runtime，未覆盖签名内容")
		} else {
			if err := os.MkdirAll(installRoot, 0o755); err != nil {
				return "", err
			}
			runtimeDst := filepath.Join(installRoot, runtimeFileName())
			if err := ensureResolvedPathWithin(installRoot, runtimeDst); err != nil {
				return "", err
			}
			if err := copyFile(runtimeSrc, runtimeDst, 0o755); err != nil {
				return "", fmt.Errorf("运行时没能落到安装目录：%w", err)
			}
		}
		if err := os.Remove(runtimeSrc); err != nil && !os.IsNotExist(err) {
			return "", err
		}
	}

	entries, err := os.ReadDir(staging)
	if err != nil {
		return "", err
	}
	a.emitComp("bundle", "install", 74, "写入数据目录")
	for _, entry := range entries {
		src := filepath.Join(staging, entry.Name())
		dst := filepath.Join(dataRoot, entry.Name())
		if err := ensureResolvedPathWithin(dataRoot, dst); err != nil {
			return "", err
		}
		if entry.IsDir() {
			if err := copyTree(src, dst); err != nil {
				return "", fmt.Errorf("复制 %s 失败：%w", entry.Name(), err)
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return "", err
		}
		if info.Mode().IsRegular() {
			if err := copyFile(src, dst, info.Mode().Perm()); err != nil {
				return "", fmt.Errorf("复制 %s 失败：%w", entry.Name(), err)
			}
		}
	}

	if manifestErr == nil {
		var incomplete []string
		for i := range manifest.Components {
			c := &manifest.Components[i]
			if c.Kind != "zip" {
				continue
			}
			ok, diff, why := checkComponentFiles(c)
			if !ok {
				incomplete = append(incomplete, fmt.Sprintf("%s（%s）", c.ID, why))
				continue
			}
			recordedHash := c.Sha256
			if diff {
				recordedHash = ""
			}
			_ = saveComponentRecord(componentRecord{
				ID: c.ID, Version: c.Version, Sha256: recordedHash,
				Installed: time.Now().Format(time.RFC3339),
			})
		}
		if len(incomplete) > 0 {
			notes = append(notes, "导入后仍不完整："+strings.Join(incomplete, "、"))
		}
	}

	matches, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.tar"))
	matches2, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.oci"))
	matches = append(matches, matches2...)
	if len(matches) > 0 {
		a.emitComp("bundle", "install", 82, "导入镜像（耗时取决于磁盘）")
		if _, err := a.importImageFrom(matches[0]); err != nil {
			notes = append(notes, "镜像导入失败："+err.Error())
		}
	}

	a.emitComp("bundle", "done", 100, "离线包已导入")
	return strings.Join(notes, "；"), nil
}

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
	"strconv"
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

type ManifestApp struct {
	Version    string          `json:"version"`
	Asset      string          `json:"asset"`
	Size       int64           `json:"size"`
	Sha256     string          `json:"sha256"`
	Patches    []ManifestPatch `json:"patches"`
	Format     string          `json:"format,omitempty"`
	UpdateMode string          `json:"updateMode,omitempty"`
}

type ManifestPatch struct {
	From      string   `json:"from"`
	Asset     string   `json:"asset"`
	Size      int64    `json:"size"`
	Sha256    string   `json:"sha256"`
	Platforms []string `json:"platforms,omitempty"`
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
	Target   string         `json:"target"` // install | data | data/incoming
	Files    []ManifestFile `json:"files"`

	// schema 4 只使用 platforms 表达主机平台，例如 windows-amd64、darwin-*。
	Platforms   []string `json:"platforms,omitempty"`
	Bundled     bool     `json:"bundled,omitempty"`
	Provider    string   `json:"provider,omitempty"`
	InstallHint string   `json:"installHint,omitempty"`

	// schema 3 过渡字段；schema 4 不使用它们。
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`

	// Incremental 是 image 组件可选的增量层更新描述（schema 4 扩展字段）。
	Incremental *ManifestIncremental `json:"incremental,omitempty"`

	manifestSchema int
}

type ManifestV3 struct {
	Schema     int                 `json:"schema"`
	Generated  string              `json:"generated"`
	App        ManifestApp         `json:"app"`
	Components []ManifestComponent `json:"components"`
	// Channels 保留每个 channel 的原始 JSON。App/Components 是当前进程的
	// 选中视图，不能把视图重新编码后当作联网缓存，否则 channel 扩展字段会丢失。
	Channels map[string]json.RawMessage `json:"channels,omitempty"`

	rawJSON    []byte
	channelKey string
}

// manifestChannelKey is deliberately strict: channel names are canonical
// GOOS-GOARCH pairs, not human-friendly aliases.
func manifestChannelKey(goos, goarch string) string {
	goos = strings.TrimSpace(goos)
	goarch = strings.TrimSpace(goarch)
	if goos == "" || goarch == "" {
		return ""
	}
	return goos + "-" + goarch
}

func markManifestComponents(m *ManifestV3) {
	if m == nil {
		return
	}
	for i := range m.Components {
		m.Components[i].manifestSchema = m.Schema
	}
}

func manifestComponentsForPlatform(components []ManifestComponent, schema int, goos, goarch string) []ManifestComponent {
	result := make([]ManifestComponent, 0, len(components))
	for i := range components {
		component := components[i]
		component.manifestSchema = schema
		if _, ok := componentPlatformScoreForSchema(&component, goos, goarch, schema); ok {
			result = append(result, component)
		}
	}
	return result
}

func decodeManifestChannel(raw json.RawMessage) (ManifestApp, []ManifestComponent, error) {
	var channel struct {
		App        ManifestApp         `json:"app"`
		Components []ManifestComponent `json:"components"`
	}
	if err := json.Unmarshal(raw, &channel); err != nil {
		return ManifestApp{}, nil, err
	}
	return channel.App, channel.Components, nil
}

// UnmarshalJSON selects exactly one schema 4 channel while retaining the
// original document for cache writes. Schema 3 keeps its historical top-level
// Windows behavior.
func (m *ManifestV3) UnmarshalJSON(data []byte) error {
	var raw struct {
		Schema     int                        `json:"schema"`
		Generated  string                     `json:"generated"`
		App        ManifestApp                `json:"app"`
		Components []ManifestComponent        `json:"components"`
		Channels   map[string]json.RawMessage `json:"channels"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	*m = ManifestV3{
		Schema:     raw.Schema,
		Generated:  raw.Generated,
		App:        raw.App,
		Components: raw.Components,
		Channels:   raw.Channels,
		rawJSON:    append([]byte(nil), data...),
	}
	if raw.Schema < 4 {
		markManifestComponents(m)
		return nil
	}

	key := manifestChannelKey(goruntime.GOOS, goruntime.GOARCH)
	if channelRaw, ok := raw.Channels[key]; ok {
		app, components, err := decodeManifestChannel(channelRaw)
		if err != nil {
			return fmt.Errorf("channel %s 损坏: %w", key, err)
		}
		m.App, m.Components, m.channelKey = app, components, key
	} else if key == "windows-amd64" {
		// The top-level mirror is the only permitted schema 4 fallback.
		m.channelKey = key
	} else {
		// A missing channel may only use top-level nodes that explicitly list the
		// current host in platforms (for example shared guest kernel/image assets).
		m.App = ManifestApp{}
		m.Components = manifestComponentsForPlatform(raw.Components, raw.Schema, goruntime.GOOS, goruntime.GOARCH)
		m.channelKey = ""
	}
	markManifestComponents(m)
	return nil
}

// MarshalJSON returns the original document whenever this value came from
// JSON. This preserves unknown fields inside channels during cache round trips.
func (m ManifestV3) MarshalJSON() ([]byte, error) {
	if len(m.rawJSON) > 0 {
		return append([]byte(nil), m.rawJSON...), nil
	}
	type manifestAlias ManifestV3
	return json.Marshal(manifestAlias(m))
}

func manifestCacheBytes(m ManifestV3) ([]byte, error) {
	if len(m.rawJSON) > 0 {
		return append([]byte(nil), m.rawJSON...), nil
	}
	return json.Marshal(m)
}

// component 返回当前主机平台最匹配的组件变体。旧 schema 3 清单没有
// 平台字段时，runtime/qemu 仍按历史上的 Windows/amd64 资产解释。
func (m *ManifestV3) component(id string) *ManifestComponent {
	goos, goarch := currentComponentPlatform()
	return m.componentForPlatform(id, goos, goarch)
}

// componentForPlatform 在同一 ID 有多个变体时选择匹配度最高的一个。
// 选择顺序稳定：精确 os+arch > 单维匹配 > 通配，分数相同保留清单顺序。
func (m *ManifestV3) componentForPlatform(id, goos, goarch string) *ManifestComponent {
	if m == nil {
		return nil
	}
	var best *ManifestComponent
	bestScore := -1
	for i := range m.Components {
		c := &m.Components[i]
		if c.ID != id {
			continue
		}
		c.manifestSchema = m.Schema
		score, ok := componentPlatformScoreForSchema(c, goos, goarch, m.Schema)
		if ok && score > bestScore {
			best, bestScore = c, score
		}
	}
	return best
}

// componentAny 用于需要向用户解释“清单有该组件，但当前平台没有变体”的
// 错误路径；它不绕过 componentForPlatform 的平台选择。
func (m *ManifestV3) componentAny(id string) *ManifestComponent {
	if m == nil {
		return nil
	}
	for i := range m.Components {
		if m.Components[i].ID == id {
			return &m.Components[i]
		}
	}
	return nil
}

func (m *ManifestV3) componentForUse(id string) *ManifestComponent {
	if c := m.component(id); c != nil {
		return c
	}
	if m != nil && m.Schema >= 4 {
		return nil
	}
	return m.componentAny(id)
}

func (m *ManifestV3) componentForOperation(id string) (*ManifestComponent, error) {
	if c := m.component(id); c != nil {
		return c, nil
	}
	if m != nil {
		if any := m.componentAny(id); any != nil {
			any.manifestSchema = m.Schema
			return nil, componentOperationPlatformError(any)
		}
	}
	return nil, fmt.Errorf("清单里没有组件 %s", id)
}

// componentsForStatus 为每个 ID 保留一个当前平台变体，避免多平台清单
// 在界面上出现重复行。schema 3 没有匹配变体时保留首项以解释旧清单；
// schema 4 不把其它 channel 的组件当作当前平台组件。
func (m *ManifestV3) componentsForStatus() []*ManifestComponent {
	if m == nil {
		return nil
	}
	goos, goarch := currentComponentPlatform()
	seen := make(map[string]bool, len(m.Components))
	out := make([]*ManifestComponent, 0, len(m.Components))
	for i := range m.Components {
		id := m.Components[i].ID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		c := m.componentForPlatform(id, goos, goarch)
		if c == nil && m.Schema < 4 {
			c = m.componentAny(id)
		}
		if c != nil {
			out = append(out, c)
		}
	}
	return out
}

// ---------- 平台与架构 ----------

type componentPlatformConstraint struct {
	os   string
	arch string
}

func currentComponentPlatform() (string, string) {
	return goruntime.GOOS, goruntime.GOARCH
}

func componentDimensionMatches(constraint, value string) bool {
	return constraint == "" || constraint == "*" || constraint == value
}

func parseStrictComponentPlatform(value string) (componentPlatformConstraint, bool) {
	value = strings.TrimSpace(value)
	if value == "*" {
		return componentPlatformConstraint{os: "*", arch: "*"}, true
	}
	parts := strings.Split(value, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return componentPlatformConstraint{}, false
	}
	if parts[0] != "*" && parts[0] != "windows" && parts[0] != "darwin" && parts[0] != "linux" {
		return componentPlatformConstraint{}, false
	}
	if parts[1] != "*" {
		switch parts[1] {
		case "amd64", "arm64", "386", "arm", "ppc64", "ppc64le", "riscv64", "s390x":
		default:
			return componentPlatformConstraint{}, false
		}
	}
	return componentPlatformConstraint{os: parts[0], arch: parts[1]}, true
}

func componentConstraintScore(constraint componentPlatformConstraint, goos, goarch string) (int, bool) {
	if !componentDimensionMatches(constraint.os, goos) || !componentDimensionMatches(constraint.arch, goarch) {
		return -1, false
	}
	score := 0
	if constraint.os != "" && constraint.os != "*" {
		score += 2
	}
	if constraint.arch != "" && constraint.arch != "*" {
		score += 2
	}
	return score, true
}

func strictComponentPlatformScore(c *ManifestComponent, goos, goarch string) (int, bool) {
	if c == nil || len(c.Platforms) == 0 {
		return -1, false
	}
	best := -1
	for _, raw := range c.Platforms {
		constraint, ok := parseStrictComponentPlatform(raw)
		if !ok {
			continue
		}
		if score, ok := componentConstraintScore(constraint, strings.TrimSpace(goos), strings.TrimSpace(goarch)); ok && score > best {
			best = score
		}
	}
	if best < 0 {
		return -1, false
	}
	return best + 10, true
}

func componentPlatformScoreForSchema(c *ManifestComponent, goos, goarch string, schema int) (int, bool) {
	if schema >= 4 {
		return strictComponentPlatformScore(c, goos, goarch)
	}
	return componentPlatformScore(c, goos, goarch)
}

func componentPlatformScore(c *ManifestComponent, goos, goarch string) (int, bool) {
	if c == nil {
		return -1, false
	}
	if c.manifestSchema >= 4 {
		return strictComponentPlatformScore(c, goos, goarch)
	}
	goos, goarch = strings.TrimSpace(goos), strings.TrimSpace(goarch)
	if c.Platforms != nil {
		return strictComponentPlatformScore(c, goos, goarch)
	}
	if c.OS != "" || c.Arch != "" {
		constraint := componentPlatformConstraint{os: normalizeGOOS(c.OS), arch: normalizeGOARCH(c.Arch)}
		if score, ok := componentConstraintScore(constraint, normalizeGOOS(goos), normalizeGOARCH(goarch)); ok {
			return score + 10, true
		}
		return -1, false
	}
	// schema 3 的历史清单没有平台字段：kernel/image 是共享客户机资产，
	// 其它组件只保留 Windows/amd64 发布形态。
	if componentIsLegacyShared(c) || componentUsesExternalProvider(c) {
		return 0, true
	}
	if goos == "windows" && goarch == "amd64" {
		return 0, true
	}
	return -1, false
}

func componentHasExplicitPlatform(c *ManifestComponent) bool {
	return c != nil && (c.manifestSchema >= 4 || c.Platforms != nil || c.OS != "" || c.Arch != "")
}

func componentIsLegacyShared(c *ManifestComponent) bool {
	return c != nil && c.manifestSchema < 4 && !componentHasExplicitPlatform(c) && (c.ID == "kernel" || c.ID == "image")
}

func componentProvider(c *ManifestComponent) string {
	if c == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(c.Provider))
}

func componentIsBundled(c *ManifestComponent) bool {
	return c != nil && (c.Bundled || componentProvider(c) == "bundled")
}

func componentUsesExternalProvider(c *ManifestComponent) bool {
	return componentIsBundled(c) || componentProvider(c) == "system"
}

func componentAction(c *ManifestComponent) string {
	if c == nil {
		return "unavailable"
	}
	if componentIsBundled(c) {
		return "bundled"
	}
	if componentProvider(c) == "system" {
		return "system"
	}
	if strings.TrimSpace(c.Asset) != "" {
		return "download"
	}
	return "unavailable"
}

func componentExternalMissingDetail(c *ManifestComponent) string {
	if componentIsBundled(c) {
		if c != nil && c.ID == "qemu" {
			return "随应用包提供，但在当前安装中未找到完整的 qemu-system-x86_64、qemu-img 与 x86 BIOS"
		}
		return "随应用包提供，但在当前安装中未找到"
	}
	if hint := componentInstallHint(c); hint != "" {
		return "由系统提供：" + hint
	}
	return "由系统提供，请先安装后重试"
}

type bundledQEMUFiles struct {
	System  string
	Image   string
	BIOSDir string
}

// bundledQEMUSearchDirsFor 只构造包内 QEMU 的候选层，不混入系统宽搜索。
// PWNBOX_QEMU_DIR 与专业设置指向可执行文件目录；数据和 canonical payload 根目录则展开便携包布局。
func bundledQEMUSearchDirsFor(envDir, configDir, dataDir, payloadDir, goos, goarch string) []string {
	seen := make(map[string]bool, 8)
	out := make([]string, 0, 8)
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}
	add(envDir)
	add(configDir)
	for _, base := range []string{dataDir, payloadDir} {
		for _, dir := range bundledQEMUDirsFor(base, goos, goarch) {
			add(dir)
		}
	}
	return out
}

func qemuImageBinaryNameFor(goos string) string {
	return "qemu-img" + exeSuffixFor(goos)
}

func bundledQEMUFilesForPayload(goos, goarch, exe string) (bundledQEMUFiles, bool) {
	payloadDir := bundledPayloadRootFor(goos, exe)
	return bundledQEMUFilesIn(
		bundledQEMUDirsFor(payloadDir, goos, goarch), nil, goos,
	)
}

func bundledQEMUFilesForCurrentPayload(exe string) (bundledQEMUFiles, bool) {
	return bundledQEMUFilesForPayload(goruntime.GOOS, goruntime.GOARCH, exe)
}

func isX86BIOSDir(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(filepath.Clean(dir), "bios-256k.bin"))
	return err == nil && st.Mode().IsRegular()
}

func bundledQEMUFilesIn(searchDirs, biosOverrides []string, goos string) (bundledQEMUFiles, bool) {
	systemName := qemuBinaryNameFor(goos, desktopVMArch)
	imageName := qemuImageBinaryNameFor(goos)
	if systemName == "" {
		return bundledQEMUFiles{}, false
	}
	for _, dir := range searchDirs {
		system := filepath.Join(dir, systemName)
		image := filepath.Join(dir, imageName)
		if !isExecutableFileFor(goos, system) || !isExecutableFileFor(goos, image) {
			continue
		}
		candidates := append([]string{}, biosOverrides...)
		candidates = append(candidates,
			filepath.Join(dir, "..", "share", "qemu"),
			filepath.Join(dir, "..", "share"),
			filepath.Join(dir, "share"),
		)
		seen := make(map[string]bool, len(candidates))
		for _, candidate := range candidates {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			candidate = filepath.Clean(candidate)
			if seen[candidate] {
				continue
			}
			seen[candidate] = true
			if isX86BIOSDir(candidate) {
				return bundledQEMUFiles{System: system, Image: image, BIOSDir: candidate}, true
			}
		}
	}
	return bundledQEMUFiles{}, false
}

func findBundledQEMUBinary(exe string) string {
	settings := loadSettings()
	payloadDir := bundledPayloadRootFor(goruntime.GOOS, exe)
	dirs := bundledQEMUSearchDirsFor(
		os.ExpandEnv(strings.TrimSpace(os.Getenv("PWNBOX_QEMU_DIR"))),
		os.ExpandEnv(strings.TrimSpace(settings.QemuDir)),
		currentDataDir(), payloadDir, goruntime.GOOS, goruntime.GOARCH,
	)
	biosOverrides := []string{
		os.ExpandEnv(strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS"))),
		os.ExpandEnv(strings.TrimSpace(settings.QemuBios)),
	}
	files, ok := bundledQEMUFilesIn(dirs, biosOverrides, goruntime.GOOS)
	if !ok {
		return ""
	}
	return files.System
}

func componentMatchesPlatform(c *ManifestComponent, goos, goarch string) bool {
	_, ok := componentPlatformScore(c, goos, goarch)
	return ok
}

func componentMatchesCurrentPlatform(c *ManifestComponent) bool {
	goos, goarch := currentComponentPlatform()
	return componentMatchesPlatform(c, goos, goarch)
}

func componentPlatformDescription(c *ManifestComponent) string {
	if c == nil {
		return "未知平台"
	}
	if len(c.Platforms) > 0 {
		return strings.Join(c.Platforms, ", ")
	}
	if c.OS != "" || c.Arch != "" {
		return strings.TrimSpace(c.OS + "-" + c.Arch)
	}
	if componentIsLegacyShared(c) {
		return "共享客户机资产"
	}
	if c.manifestSchema < 4 && c.Platforms == nil {
		return "Windows/amd64（旧清单）"
	}
	return "未声明平台"
}

func componentPlatformError(c *ManifestComponent) error {
	if c == nil {
		return errors.New("组件清单为空")
	}
	goos, goarch := currentComponentPlatform()
	return fmt.Errorf("组件 %s 不支持当前平台/架构 %s/%s（清单支持 %s）",
		c.ID, goos, goarch, componentPlatformDescription(c))
}

func componentOperationPlatformError(c *ManifestComponent) error {
	if c != nil && goruntime.GOOS != "windows" && !componentHasExplicitPlatform(c) {
		switch c.ID {
		case "runtime":
			return fmt.Errorf("当前清单仅提供 Windows/amd64 运行时，当前平台请准备 %s", runtimeFileName())
		case "qemu":
			return errors.New("当前清单仅提供 Windows/amd64 QEMU，当前平台请通过系统包管理器安装 QEMU")
		}
	}
	err := componentPlatformError(c)
	if hint := componentInstallHint(c); hint != "" {
		return fmt.Errorf("%w；%s", err, hint)
	}
	return err
}

func componentInstallHint(c *ManifestComponent) string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.InstallHint)
}

func componentExternallyAvailable(c *ManifestComponent) bool {
	exe, _ := os.Executable()
	return componentExternallyAvailableForEXE(c, exe)
}

// qemuBundledCheckRequired 区分完整包和瘦包：只有 canonical payload 根目录确实有 qemu/ 时，
// bundled provider 才启用严格三件套校验；瘦包继续使用 system 宽搜索。
func qemuBundledCheckRequired(bundled, adjacentQEMU bool) bool {
	return bundled && adjacentQEMU
}

func bundledQEMUAtPayloadRootFor(goos, exe string) bool {
	payloadDir := bundledPayloadRootFor(goos, exe)
	if strings.TrimSpace(payloadDir) == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(payloadDir, "qemu"))
	return err == nil && st.IsDir()
}

func bundledQEMUAtExecutable(exe string) bool {
	return bundledQEMUAtPayloadRootFor(goruntime.GOOS, exe)
}

func componentExternallyAvailableForEXE(c *ManifestComponent, exe string) bool {
	if c == nil {
		return false
	}
	switch c.ID {
	case "runtime":
		_, err := runtimePath()
		return err == nil
	case "qemu":
		if qemuBundledCheckRequired(componentIsBundled(c), bundledQEMUAtExecutable(exe)) {
			return findBundledQEMUBinary(exe) != ""
		}
		// system provider 保留历史宽搜索：显式覆盖、数据/应用目录和系统目录均可命中。
		return findQEMUBinary(exe) != ""
	default:
		return false
	}
}

// componentPackageMatchesCurrent 允许旧清单导入本机命名的 runtime/QEMU，
// 但不会把带 .exe/.dll 的 Windows 包当成 Unix 包。
func componentPackageMatchesCurrent(c *ManifestComponent) bool {
	if c == nil {
		return false
	}
	if componentMatchesCurrentPlatform(c) || componentIsLegacyShared(c) {
		return true
	}
	if componentHasExplicitPlatform(c) {
		return false
	}
	if c.ID == "runtime" {
		for _, f := range c.Files {
			if filepath.Base(filepath.FromSlash(f.Path)) == runtimeFileName() {
				return true
			}
		}
	}
	if c.ID == "qemu" && !isWindowsOnlyAsset(c.Asset) {
		for _, f := range c.Files {
			base := strings.ToLower(filepath.Base(filepath.FromSlash(f.Path)))
			if strings.HasPrefix(base, "qemu-system-") && !isWindowsOnlyAsset(f.Path) {
				return true
			}
		}
	}
	return false
}

func manifestCachePath() string {
	_, dataRoot := componentRoots()
	return filepath.Join(dataRoot, "run", "manifest.json")
}

const manifestMemoryTTL = 3 * time.Second

type manifestMemoryEntry struct {
	manifest *ManifestV3
	expires  time.Time
}

type manifestLoadCall struct {
	done     chan struct{}
	manifest *ManifestV3
	err      error
}

var manifestMemory = struct {
	sync.Mutex
	entries  map[string]manifestMemoryEntry
	inflight map[string]*manifestLoadCall
}{
	entries:  make(map[string]manifestMemoryEntry),
	inflight: make(map[string]*manifestLoadCall),
}

type manifestLoadContext struct {
	manifestURL     string
	cachePath       string
	dataRoot        string
	offline         bool
	proxyGeneration uint64
}

func currentManifestLoadContext() manifestLoadContext {
	_, dataRoot := componentRoots()
	return manifestLoadContext{
		manifestURL:     updateManifestURL(),
		cachePath:       filepath.Join(dataRoot, "run", "manifest.json"),
		dataRoot:        dataRoot,
		offline:         offlineMode(),
		proxyGeneration: currentProxyGeneration(),
	}
}

func (c manifestLoadContext) key() string {
	return strings.Join([]string{
		c.manifestURL,
		c.cachePath,
		strconv.FormatBool(c.offline),
		strconv.FormatUint(c.proxyGeneration, 10),
	}, "\x00")
}

// manifestLoadKey 把网络地址、磁盘缓存位置、代理 generation 和离线开关
// 都纳入缓存身份。测试和多数据目录运行不会共享一份可能过期的结果。
func manifestLoadKey() string {
	return currentManifestLoadContext().key()
}

func cloneManifest(m *ManifestV3) *ManifestV3 {
	if m == nil {
		return nil
	}
	clone := *m
	clone.App.Patches = append([]ManifestPatch(nil), m.App.Patches...)
	clone.Components = make([]ManifestComponent, len(m.Components))
	for i := range m.Components {
		clone.Components[i] = m.Components[i]
		clone.Components[i].Platforms = append([]string(nil), m.Components[i].Platforms...)
		clone.Components[i].Files = append([]ManifestFile(nil), m.Components[i].Files...)
	}
	if m.Channels != nil {
		clone.Channels = make(map[string]json.RawMessage, len(m.Channels))
		for key, raw := range m.Channels {
			clone.Channels[key] = append(json.RawMessage(nil), raw...)
		}
	}
	clone.rawJSON = append([]byte(nil), m.rawJSON...)
	return &clone
}

// resetManifestMemoryCache 只用于测试和切换数据源后的显式失效。
func resetManifestMemoryCache() {
	manifestMemory.Lock()
	manifestMemory.entries = make(map[string]manifestMemoryEntry)
	manifestMemory.Unlock()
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
// 保证断网、没网、企业代理全都挡不住组件列表。schema 3 的空组件清单
// 视为失败；schema 4 缺少当前 channel 时保留该清单，让调用方明确处理
// “当前平台未发布”，不再回落到其它平台。
//
// 同一数据源在短 TTL 内只保留一份内存结果；并发调用共享同一个加载调用，
// 避免 CheckUpdate、组件页和后台自检同时打出多个 manifest 请求。
func loadManifest() (*ManifestV3, error) {
	loadCtx := currentManifestLoadContext()
	key := loadCtx.key()
	now := time.Now()

	manifestMemory.Lock()
	for cachedKey, entry := range manifestMemory.entries {
		if !now.Before(entry.expires) {
			delete(manifestMemory.entries, cachedKey)
		}
	}
	if entry, ok := manifestMemory.entries[key]; ok {
		if now.Before(entry.expires) {
			m := cloneManifest(entry.manifest)
			manifestMemory.Unlock()
			setManifestErr("")
			return m, nil
		}
		delete(manifestMemory.entries, key)
	}
	if call, ok := manifestMemory.inflight[key]; ok {
		manifestMemory.Unlock()
		<-call.done
		if call.err == nil {
			setManifestErr("")
		}
		return cloneManifest(call.manifest), call.err
	}
	call := &manifestLoadCall{done: make(chan struct{})}
	manifestMemory.inflight[key] = call
	manifestMemory.Unlock()

	m, err := loadManifestUncachedIn(loadCtx)

	manifestMemory.Lock()
	call.manifest = cloneManifest(m)
	call.err = err
	if err == nil && m != nil {
		manifestMemory.entries[key] = manifestMemoryEntry{
			manifest: cloneManifest(m),
			expires:  time.Now().Add(manifestMemoryTTL),
		}
	}
	delete(manifestMemory.inflight, key)
	close(call.done)
	manifestMemory.Unlock()

	return cloneManifest(m), err
}

func loadManifestUncached() (*ManifestV3, error) {
	return loadManifestUncachedIn(currentManifestLoadContext())
}

func loadManifestUncachedIn(loadCtx manifestLoadContext) (*ManifestV3, error) {
	var reasons []string

	if !loadCtx.offline {
		if m, err := downloadManifestAt(loadCtx.manifestURL); err == nil {
			if raw, jerr := manifestCacheBytes(*m); jerr == nil {
				if err := writeManifestCacheAtomic(loadCtx.cachePath, raw); err != nil {
					// 缓存失败不应掩盖已经验证过的网络清单；下次启动仍可再次尝试。
					logAppErrorAt(loadCtx.dataRoot, "清单缓存写入失败: "+err.Error())
				}
			}
			setManifestErr("")
			return reconcileManifestForCurrentDistribution(m), nil
		} else {
			reasons = append(reasons, "联网："+err.Error())
		}
	}
	if m, err := readCachedManifestAt(loadCtx.cachePath, loadCtx.offline); err == nil {
		setManifestErr("")
		return reconcileManifestForCurrentDistribution(m), nil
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
	logAppErrorAt(loadCtx.dataRoot, "清单加载失败: "+msg)
	return nil, errors.New(msg)
}

// writeManifestCacheAtomic 先写同目录临时文件并同步，再 rename 替换正式缓存。
// 这样进程在写入中途退出时，读者只会看到完整旧文件或完整新文件。
func writeManifestCacheAtomic(path string, raw []byte) error {
	path = filepath.Clean(path)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replaceFileAtomic(tmpName, path); err != nil {
		return err
	}
	return nil
}

// logAppError 把失败原因追加到 <数据目录>\run\app.log，事后能查。
// 不依赖日志框架：只在这种"用户看得见但说不清"的故障上写一行。
func logAppError(msg string) {
	_, dataRoot := componentRoots()
	logAppErrorAt(dataRoot, msg)
}

func logAppErrorAt(dataRoot, msg string) {
	if strings.TrimSpace(dataRoot) == "" {
		return
	}
	p := filepath.Join(dataRoot, "run", "app.log")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(time.Now().Format("2006-01-02 15:04:05") + " " + redactProxyText(msg) + "\n")
}

func manifestUsable(m *ManifestV3) bool {
	if m == nil || m.Schema < 3 {
		return false
	}
	if m.Schema >= 4 {
		return len(m.Channels) > 0
	}
	return len(m.Components) > 0
}

func parseEmbeddedManifest() (*ManifestV3, error) {
	var m ManifestV3
	if err := json.Unmarshal(embeddedManifest, &m); err != nil || !manifestUsable(&m) {
		return nil, errors.New("内置组件清单损坏，请重新下载程序")
	}
	return &m, nil
}

// reconcileManifestForEXE 让 full 分发继续遵守内嵌的 bundled QEMU 合同。
// 在线 channel 为 slim 包发布 system provider；同一台机器的 full 包联网后不能因此
// 丢失 qemu-img/BIOS 严格检查，也不能在两种版本之间反复显示 outdated。
func reconcileManifestForEXE(m *ManifestV3, exe string) *ManifestV3 {
	if m == nil || strings.TrimSpace(exe) == "" || !bundledQEMUAtExecutable(exe) {
		return m
	}
	embedded, err := parseEmbeddedManifest()
	if err != nil {
		return m
	}
	var bundledQEMU *ManifestComponent
	for i := range embedded.Components {
		candidate := &embedded.Components[i]
		if candidate.ID == "qemu" && componentIsBundled(candidate) && componentMatchesCurrentPlatform(candidate) {
			bundledQEMU = candidate
			break
		}
	}
	if bundledQEMU == nil {
		return m
	}
	out := cloneManifest(m)
	for i := range out.Components {
		if out.Components[i].ID == "qemu" {
			out.Components[i] = *bundledQEMU
			markManifestComponents(out)
			return out
		}
	}
	return m
}

func reconcileManifestForCurrentDistribution(m *ManifestV3) *ManifestV3 {
	exe, err := os.Executable()
	if err != nil {
		return m
	}
	return reconcileManifestForEXE(m, exe)
}

func readCachedManifest() (*ManifestV3, error) {
	return readCachedManifestAt(manifestCachePath(), offlineMode())
}

func readCachedManifestAt(path string, offline bool) (*ManifestV3, error) {
	raw, err := readFileConsistent(path)
	if err != nil {
		if offline {
			return nil, errors.New("离线模式下没有本地清单，请改用「导入离线包」")
		}
		return nil, err
	}
	var m ManifestV3
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("缓存清单损坏: %w", err)
	}
	if !manifestUsable(&m) {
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
	Action    string `json:"action"` // download | bundled | system | unavailable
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

func componentSingleFileBaseDir(comp *ManifestComponent) string {
	_, data := componentRoots()
	if comp != nil && (comp.ID == "image" || comp.Target == "data/incoming") {
		return filepath.Join(data, "incoming")
	}
	if comp == nil {
		return ""
	}
	return componentBaseDir(comp.Target)
}

func imageRefInDataDir(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return containerImg
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "pwnbox-image")); err == nil {
		if ref := strings.TrimSpace(string(raw)); ref != "" {
			return ref
		}
	}
	return containerImg
}

func imageNamePathOK(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsRune(name, '\x00') || strings.Contains(name, "\\") {
		return false
	}
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
		if !strings.Contains(part, ":") {
			continue
		}
		// registry host:port 只允许出现在第一段，且端口必须是数字；
		// 其它段的冒号在 Windows 上可能是 ADS，拒绝。
		if i != 0 || strings.Count(part, ":") != 1 {
			return false
		}
		hostPort := strings.SplitN(part, ":", 2)
		if hostPort[0] == "" || hostPort[1] == "" {
			return false
		}
		for _, r := range hostPort[1] {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// imageManifestPathForRef 只认 runtime 为当前 ref 写入的那一份 manifest。
// 例如 pwnbox/pwn:ubuntu24 对应 images/manifests/pwnbox/pwn/ubuntu24.json；
// 不能用 images/manifests 下的任意 JSON 代替当前 ref。
func imageManifestPathForRef(dataDir, ref string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "://") || strings.ContainsRune(ref, '\x00') || strings.Contains(ref, "\\") {
		return ""
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	name, tag := ref, "latest"
	if lastColon > lastSlash {
		name, tag = ref[:lastColon], ref[lastColon+1:]
	}
	if !imageNamePathOK(name) || !manifestRelativePathOK(tag) {
		return ""
	}
	root := filepath.Join(dataDir, "images", "manifests")
	candidate := filepath.Join(root, filepath.FromSlash(name), tag+".json")
	rootAbs, err1 := filepath.Abs(root)
	candidateAbs, err2 := filepath.Abs(candidate)
	if err1 != nil || err2 != nil || !isInside(rootAbs, candidateAbs) {
		return ""
	}
	st, err := os.Lstat(candidate)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	return candidate
}

// isWindowsOnlyAsset 只用于 schema 3 旧清单的包内容兜底。
// schema 4 的平台归属由 channel 与 platforms 决定，不依赖资产名。
func isWindowsOnlyAsset(asset string) bool {
	lower := strings.ToLower(strings.TrimSpace(asset))
	return strings.Contains(lower, "win64") || strings.Contains(lower, "win32") ||
		strings.HasSuffix(lower, ".exe") || strings.HasSuffix(lower, ".dll") ||
		strings.HasSuffix(lower, ".sys") || strings.HasSuffix(lower, ".com")
}

func isRuntimeArtifactName(name string) bool {
	name = strings.ToLower(filepath.Base(filepath.FromSlash(strings.TrimSpace(name))))
	for _, goos := range []string{"windows", "darwin", "linux", "freebsd"} {
		if strings.HasPrefix(name, "runtime_"+goos+"_") {
			return true
		}
	}
	return false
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

func manifestRelativePathOK(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return false
	}
	raw = strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(raw, "/") || strings.Contains(raw, "://") {
		return false
	}
	// Windows 的盘符路径与 ADS（file:stream）在 Unix 测试主机上也要拒绝，
	// 否则换到 Windows 运行时会被解释成盘外路径或备用数据流。
	if strings.ContainsRune(raw, ':') {
		return false
	}
	if filepath.VolumeName(filepath.FromSlash(raw)) != "" {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(raw))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.IsAbs(clean) {
		return false
	}
	return true
}

func validateManifestComponentPaths(comp *ManifestComponent) error {
	if comp == nil {
		return errors.New("组件清单为空")
	}
	switch comp.Target {
	case "", "install", "data", "data/incoming":
	default:
		return fmt.Errorf("组件 %s 的 target 非法：%s", comp.ID, comp.Target)
	}
	seen := make(map[string]bool, len(comp.Files))
	for _, f := range comp.Files {
		if !manifestRelativePathOK(f.Path) {
			return fmt.Errorf("组件 %s 的文件路径非法：%s", comp.ID, f.Path)
		}
		clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.ReplaceAll(f.Path, "\\", "/"))))
		if goruntime.GOOS == "windows" {
			clean = strings.ToLower(clean)
		}
		if seen[clean] {
			return fmt.Errorf("组件 %s 重复声明文件路径：%s", comp.ID, f.Path)
		}
		seen[clean] = true
	}
	if inc := comp.Incremental; inc != nil {
		if !manifestRelativePathOK(inc.Asset) || strings.ContainsAny(inc.Asset, "/\\") {
			return fmt.Errorf("组件 %s 的增量层路径非法：%s", comp.ID, inc.Asset)
		}
		if strings.TrimSpace(inc.From) == "" || inc.Size <= 0 || len(strings.TrimSpace(inc.Sha256)) != 64 {
			return fmt.Errorf("组件 %s 的增量元数据非法", comp.ID)
		}
	}
	return nil
}

func validateZipArchivePaths(zipPath string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	seen := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		name := strings.TrimSuffix(f.Name, "/")
		if name == "" || !manifestRelativePathOK(name) {
			return fmt.Errorf("压缩包条目路径非法：%s", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		key := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.ReplaceAll(name, "\\", "/"))))
		if goruntime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		if seen[key] {
			return fmt.Errorf("压缩包包含重复条目路径：%s", f.Name)
		}
		seen[key] = true
	}
	return nil
}

func validateArchivePlatform(comp *ManifestComponent, zipPath string) error {
	if comp == nil || comp.manifestSchema >= 4 || goruntime.GOOS == "windows" || (comp.ID != "runtime" && comp.ID != "qemu") {
		return nil
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := strings.ToLower(strings.ReplaceAll(f.Name, "\\", "/"))
		base := filepath.Base(name)
		wrongRuntime := comp.ID == "runtime" && strings.HasPrefix(base, "runtime_") &&
			base != strings.ToLower(runtimeFileName())
		wrongWindowsFile := isWindowsOnlyAsset(name)
		wrongQEMU := comp.ID == "qemu" && strings.Contains(base, "qemu-system-aarch64") && desktopVMArch != "arm64"
		if wrongRuntime || wrongWindowsFile || wrongQEMU {
			return fmt.Errorf("组件 %s 的离线包包含不适用于当前平台/架构（可能是 Windows 包）的文件：%s", comp.ID, f.Name)
		}
	}
	return nil
}

func validateStagedComponentPlatform(comp *ManifestComponent, staging string) error {
	if comp == nil || comp.manifestSchema >= 4 || goruntime.GOOS == "windows" || (comp.ID != "runtime" && comp.ID != "qemu") {
		return nil
	}
	for _, root := range componentBundleRoots(comp) {
		base := safeJoin(staging, root)
		if base == "" {
			continue
		}
		if _, err := os.Lstat(base); err != nil {
			continue
		}
		err := filepath.Walk(base, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info == nil || info.IsDir() {
				return walkErr
			}
			rel, err := filepath.Rel(staging, path)
			if err != nil {
				return err
			}
			name := strings.ToLower(filepath.ToSlash(rel))
			baseName := strings.ToLower(filepath.Base(path))
			wrongRuntime := comp.ID == "runtime" && strings.HasPrefix(baseName, "runtime_") &&
				baseName != strings.ToLower(runtimeFileName())
			wrongWindowsFile := isWindowsOnlyAsset(name)
			wrongQEMU := comp.ID == "qemu" && strings.Contains(baseName, "qemu-system-aarch64") && desktopVMArch != "arm64"
			if wrongRuntime || wrongWindowsFile || wrongQEMU {
				return fmt.Errorf("组件 %s 的离线包包含不适用于当前平台/架构（可能是 Windows 包）的文件：%s", comp.ID, rel)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// checkComponentFiles 检查组件文件是否齐备。
//
// 判定「装没装」只看文件在不在；尺寸/哈希不同记为 diff（仅用于提示），不据此判成未安装。
// 之前的实现把字节数当判据，结果 runtime 在另一台机器/另一版 Go 上重编（或加不加 UPX）
// 就被报「大小不符」——哪怕组件版本号根本没变、协议完全一致。是否对版由版本号
// （components.json 与清单）表达，字节相等只用于保证「下载来的就是发布的那份」。
//
// 非 Windows 平台上，external provider 负责判定本机实例：system 保留宽搜索，
// bundled 则只认显式覆盖、当前数据目录与 canonical payload 中的完整便携 QEMU；下载组件仍按清单文件核对。
func checkComponentFiles(comp *ManifestComponent) (present, diff bool, why string) {
	if comp == nil {
		return false, false, "组件清单为空"
	}
	if err := validateManifestComponentPaths(comp); err != nil {
		return false, false, err.Error()
	}
	if componentHasExplicitPlatform(comp) && !componentMatchesCurrentPlatform(comp) {
		return false, false, componentPlatformError(comp).Error()
	}
	base := componentBaseDir(comp.Target)
	if base == "" {
		return false, false, "无法定位组件目录"
	}
	if comp.ID == "image" {
		if !componentMatchesCurrentPlatform(comp) && !componentIsLegacyShared(comp) {
			return false, false, componentPlatformError(comp).Error()
		}
		_, dataRoot := componentRoots()
		ref := imageRefInDataDir(dataRoot)
		if p := imageManifestPathForRef(dataRoot, ref); p != "" {
			return true, false, ""
		}
		return false, false, fmt.Sprintf("镜像 %s 未导入", ref)
	}
	if comp.Kind == "file" {
		base = componentSingleFileBaseDir(comp)
		if base == "" {
			return false, false, "无法定位组件目录"
		}
	}
	if componentUsesExternalProvider(comp) {
		if componentExternallyAvailable(comp) {
			return true, false, ""
		}
		return false, false, componentExternalMissingDetail(comp)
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
			if !componentMatchesCurrentPlatform(comp) && !componentIsLegacyShared(comp) {
				return false, false, componentPlatformError(comp).Error()
			}
			if note := assetProblemForArch(base, desktopVMArch); note != "" {
				return false, false, note
			}
			return true, false, ""
		}
	}
	if !componentMatchesCurrentPlatform(comp) && !componentIsLegacyShared(comp) {
		return false, false, componentPlatformError(comp).Error()
	}
	if len(comp.Files) == 0 {
		return false, false, "清单缺少文件信息"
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
	c := m.componentForUse("runtime")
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
	return a.componentsStatusFromManifest(m)
}

// componentsStatusFromManifest 计算组件状态时不再加载清单。
// CheckUpdate 把已经选中的同一份 manifest 传进来，避免一次检查触发第二次联网，
// 也避免状态计算期间远端清单换版造成组件与应用版本漂移。
func (a *App) componentsStatusFromManifest(m *ManifestV3) []ComponentStatus {
	if m == nil {
		return nil
	}
	// 选择平台时会给组件写入 manifestSchema；先复制一份，调用方持有的
	// 已加载 manifest 保持只读，便于并发状态计算和事务复用。
	m = cloneManifest(m)
	// 更新检查用的清单可以只有 app 节点；但“列组件”没有组件就等于失败，
	// 这时改用手上的内置快照（而不是把空列表丢给界面）。这是本地解析，不会联网。
	if len(m.Components) == 0 && m.Schema < 4 {
		emb, eerr := parseEmbeddedManifest()
		if eerr != nil {
			setManifestErr("清单里没有组件，内置快照也不可用：" + eerr.Error())
			logAppError("组件列表为空: " + eerr.Error())
			return nil
		}
		m = emb
	}
	state := loadComponentState()
	components := m.componentsForStatus()
	out := make([]ComponentStatus, 0, len(components))
	for _, c := range components {
		st := ComponentStatus{
			ID: c.ID, Version: c.Version, Size: c.Size,
			Tier: c.Tier, Required: c.Required, State: "missing", Action: componentAction(c),
		}
		rec, hasRec := state.Components[c.ID]
		if hasRec {
			st.Installed = rec.Version
		}
		present, diff, why := checkComponentFiles(c)
		platformOK := componentMatchesCurrentPlatform(c)
		if !platformOK && !componentIsLegacyShared(c) && c.ID != "runtime" && c.ID != "qemu" {
			// 变体存在但当前平台不适用的组件仍然显示一行，避免界面
			// 静默丢掉必需插件；同名文件碰巧存在也不能算当前变体就绪。
			present, diff = false, false
			why = componentPlatformError(c).Error()
		}
		if !platformOK && (c.ID == "runtime" || c.ID == "qemu") && !present {
			why = componentPlatformError(c).Error()
			if hint := componentInstallHint(c); hint != "" {
				why += "；" + hint
			}
		}
		note := ""
		if diff {
			note = "文件与官方包不同（本地构建或重新打包），可用但建议重装"
		}
		switch {
		case present && componentUsesExternalProvider(c):
			// system/bundled provider 的版本是分发合同，不是可下载目录的登记版本。
			// full/slim 切换后只要当前 provider 的严格检查通过，就刷新登记而不是永久报 outdated。
			st.State = "ok"
			st.Installed = c.Version
			st.Detail = "已就绪"
			if note != "" {
				st.Detail = note
			}
			if !hasRec || rec.Version != c.Version || rec.Sha256 != c.Sha256 {
				_ = saveComponentRecord(componentRecord{ID: c.ID, Version: c.Version,
					Sha256: c.Sha256, Installed: time.Now().Format(time.RFC3339)})
			}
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
	comp, err := m.componentForOperation(id)
	if err != nil {
		return err
	}
	platformOK := componentMatchesCurrentPlatform(comp)
	if !platformOK && !componentIsLegacyShared(comp) && !componentPackageMatchesCurrent(comp) {
		return componentOperationPlatformError(comp)
	}
	if !platformOK && goruntime.GOOS != "windows" && isWindowsOnlyAsset(comp.Asset) && !componentIsLegacyShared(comp) {
		return componentOperationPlatformError(comp)
	}
	if componentUsesExternalProvider(comp) {
		if componentExternallyAvailable(comp) {
			return nil
		}
		if componentIsBundled(comp) {
			return fmt.Errorf("组件 %s 随应用包提供，但在当前安装中未找到", comp.ID)
		}
		if hint := componentInstallHint(comp); hint != "" {
			return fmt.Errorf("组件 %s 由系统提供：%s", comp.ID, hint)
		}
		return fmt.Errorf("组件 %s 由系统提供，请先安装后重试", comp.ID)
	}
	if strings.TrimSpace(comp.Asset) == "" {
		return fmt.Errorf("组件 %s 没有可下载资产", id)
	}
	if err := validateManifestComponentPaths(comp); err != nil {
		return err
	}
	if !manifestRelativePathOK(comp.Asset) {
		return fmt.Errorf("组件 %s 的资产路径非法：%s", id, comp.Asset)
	}
	if offlineMode() {
		return errOffline
	}

	_, dataDir := componentRoots()
	if dataDir == "" {
		return errors.New("无法定位数据目录")
	}
	// image 组件带增量层描述时，先尝试只下载新增的一层、本地合成并导入；
	// 条件不满足或任一步失败都会回退到下面的完整镜像下载。
	if comp.ID == "image" && comp.Incremental != nil {
		free, _ := diskSpace(dataDir)
		if free <= 0 || free >= comp.Size+256<<20 {
			if a.tryFetchImageIncremental(comp, dataDir) {
				return nil
			}
			a.emitComp(id, "download", 0, "增量更新不可用，回退完整镜像下载")
		}
	}
	if free, _ := diskSpace(dataDir); free > 0 {
		// 下载包 + 解开后的占用，留 256MB 余量
		if need := comp.Size*2 + 256<<20; free < need {
			return fmt.Errorf("磁盘空间不足：需要约 %s，可用 %s", humanMB(need), humanMB(free))
		}
	}

	dlDir := filepath.Join(dataDir, "run", "downloads")
	assetPath := safeJoin(dlDir, comp.Asset)
	if assetPath == "" {
		return fmt.Errorf("组件 %s 的资产路径非法：%s", id, comp.Asset)
	}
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
	if comp == nil {
		return errors.New("组件清单为空")
	}
	if err := validateManifestComponentPaths(comp); err != nil {
		return err
	}
	if componentHasExplicitPlatform(comp) && !componentMatchesCurrentPlatform(comp) {
		return componentPlatformError(comp)
	}
	if componentUsesExternalProvider(comp) {
		if componentExternallyAvailable(comp) {
			return nil
		}
		return errors.New(componentExternalMissingDetail(comp))
	}
	a.emitComp(comp.ID, "install", 60, "校验 "+comp.Asset)
	sum, err := fileSHASum(assetPath)
	if err != nil || !strings.EqualFold(sum, comp.Sha256) {
		a.emitComp(comp.ID, "error", 0, comp.Asset+" 校验失败")
		return fmt.Errorf("%s 校验失败", comp.Asset)
	}

	install := func() error {
		switch comp.Kind {
		case "zip":
			if err := a.installZip(comp, assetPath); err != nil {
				err = componentInstallBusyError(err)
				a.emitComp(comp.ID, "error", 0, err.Error())
				return err
			}
		case "file":
			if err := a.installSingleFileWithLifecycle(comp, assetPath, true); err != nil {
				err = componentInstallBusyError(err)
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
		return nil
	}

	needed := componentInstallNeedsSandboxStop() && componentTouchesSandboxBinaries(comp)
	installErr := a.withSandboxLifecycle(comp.ID, needed, install)
	if installErr != nil {
		return componentInstallBusyError(installErr)
	}
	a.emitComp(comp.ID, "done", 100, "已就绪")
	return nil
}

func (a *App) installZip(comp *ManifestComponent, zipPath string) error {
	if err := validateManifestComponentPaths(comp); err != nil {
		return err
	}
	if err := validateArchivePlatform(comp, zipPath); err != nil {
		return err
	}
	base := componentBaseDir(comp.Target)
	if base == "" {
		return errors.New("无法定位安装目录")
	}
	a.emitComp(comp.ID, "install", 65, "解压 "+comp.Asset)
	check, err := a.stageComponentZip(comp, zipPath, base, comp.ID, 65, 25, false)
	if err != nil {
		return err
	}
	a.emitComp(comp.ID, "install", 90, "复核文件")
	if len(check.missing) > 0 {
		return fmt.Errorf("组件包缺少以下文件：%s", strings.Join(shortList(check.missing), "、"))
	}
	if len(check.mismatched) > 0 {
		return fmt.Errorf("%s 校验失败", check.mismatched[0])
	}
	cleanupObsoleteComponentFiles(comp, base)
	return nil
}

func cleanupObsoleteComponentFiles(comp *ManifestComponent, base string) {
	if comp == nil || comp.ID != "qemu" || strings.TrimSpace(base) == "" {
		return
	}
	for _, file := range comp.Files {
		if strings.HasPrefix(filepath.ToSlash(file.Path), "qemu/share/qemu/") {
			return
		}
	}
	legacy := safeJoin(base, "qemu/share/qemu")
	if legacy != "" {
		_ = os.RemoveAll(legacy)
	}
}

func (a *App) installSingleFile(comp *ManifestComponent, assetPath string) error {
	return a.installSingleFileWithLifecycle(comp, assetPath, false)
}

func (a *App) installSingleFileWithLifecycle(comp *ManifestComponent, assetPath string, locked bool) error {
	if err := validateManifestComponentPaths(comp); err != nil {
		return err
	}
	if len(comp.Files) == 0 {
		return errors.New("清单缺少文件信息")
	}
	base := componentSingleFileBaseDir(comp)
	if base == "" {
		return errors.New("无法定位组件目录")
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return err
	}
	dst := safeJoin(base, comp.Files[0].Path)
	if dst == "" {
		return fmt.Errorf("清单里的单文件路径非法：%s", comp.Files[0].Path)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := ensureResolvedPathWithin(base, dst); err != nil {
		return err
	}
	a.emitComp(comp.ID, "install", 65, "落地组件文件")
	return replaceFileTransactional(assetPath, dst, 0o755, func() error {
		if comp.ID != "image" {
			return nil
		}
		a.emitComp(comp.ID, "install", 75, "导入镜像（耗时取决于磁盘）")
		var err error
		if locked {
			_, err = a.importImageFromLocked(dst)
		} else {
			_, err = a.importImageFrom(dst)
		}
		if err != nil {
			return fmt.Errorf("镜像导入失败：%w", err)
		}
		return nil
	})
}

// unzipInto 解压到 base，逐条目防目录穿越。
//
// 进度按「已解压字节数」报，不按文件个数：离线包里经常是一个 500MB 的镜像 tar
// 配十几个小文件，按个数报会让进度条在 5% 上钉好几分钟，用户只能看到转圈。
// startPct/spanPct 是这次解压占整条进度的哪一段。
func (a *App) unzipInto(zipPath, base, tag string, startPct, spanPct int) error {
	if err := validateZipArchivePaths(zipPath); err != nil {
		return err
	}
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
	if base == "" || !manifestRelativePathOK(rel) {
		return ""
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	clean := filepath.Clean(filepath.FromSlash(rel))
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
	if err := updateSettingsIn(installDir, func(next *appSettings) error {
		next.InstallDir = filepath.Clean(installDir)
		next.DataDir = filepath.Clean(dataDir)
		return nil
	}); err != nil {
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
			if err := copyTreeProgress(bundle, destBundle, "exe", &copied, func(string, int64) {}); err != nil {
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
	comp, err := m.componentForOperation(id)
	if err != nil {
		return "", err
	}
	if componentHasExplicitPlatform(comp) && !componentMatchesCurrentPlatform(comp) {
		return "", componentOperationPlatformError(comp)
	}
	if !componentPackageMatchesCurrent(comp) && !componentUsesExternalProvider(comp) {
		return "", componentOperationPlatformError(comp)
	}
	if componentUsesExternalProvider(comp) {
		if componentExternallyAvailable(comp) {
			return "", nil
		}
		return "", errors.New(componentExternalMissingDetail(comp))
	}

	name := componentNames[comp.ID]
	if name == "" {
		name = comp.ID
	}
	filters := []wailsRuntime.FileFilter{{DisplayName: "组件包 (*.zip)", Pattern: "*.zip"}}
	if comp.Kind == "file" {
		if comp.ID == "image" {
			filters = []wailsRuntime.FileFilter{{DisplayName: "镜像包 (*.tar, *.oci)", Pattern: "*.tar;*.oci"}}
		} else {
			filters = []wailsRuntime.FileFilter{{DisplayName: "组件文件", Pattern: "*"}}
		}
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
func (a *App) ImportComponent(id, path string) (result string, err error) {
	// 离线导入走的是同一段原地写入，占用错误也在这里统一翻译成人话。
	defer func() { err = componentInstallBusyError(err) }()
	m, err := loadManifest()
	if err != nil {
		return "", err
	}
	comp, err := m.componentForOperation(id)
	if err != nil {
		return "", err
	}
	if err := validateManifestComponentPaths(comp); err != nil {
		return "", err
	}
	if componentHasExplicitPlatform(comp) && !componentMatchesCurrentPlatform(comp) {
		return "", componentOperationPlatformError(comp)
	}
	if componentUsesExternalProvider(comp) {
		if componentExternallyAvailable(comp) {
			return "", nil
		}
		return "", errors.New(componentExternalMissingDetail(comp))
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("无法读取该文件：%w", err)
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("请选择普通文件，而非目录或特殊文件")
	}
	if comp.Kind == "zip" {
		if err := validateZipArchivePaths(path); err != nil {
			return "", err
		}
		if err := validateArchivePlatform(comp, path); err != nil {
			return "", err
		}
	}
	if !componentPackageMatchesCurrent(comp) && !componentUsesExternalProvider(comp) {
		return "", componentOperationPlatformError(comp)
	}

	note := ""
	if comp.Size > 0 && st.Size() != comp.Size {
		note = fmt.Sprintf("体积与清单不同（%s / 期望 %s）", humanMB(st.Size()), humanMB(comp.Size))
	}
	if comp.Kind == "file" && len(comp.Files) > 0 && comp.Files[0].Sha256 != "" {
		got, sumErr := fileSHASum(path)
		if sumErr != nil {
			return "", fmt.Errorf("无法校验离线文件：%w", sumErr)
		}
		if !strings.EqualFold(got, comp.Files[0].Sha256) {
			note = joinNote(note, "文件内容与清单不一致，可能是别的版本")
		}
	}

	install := func() (string, error) {
		a.emitComp(id, "install", 60, "校验 "+filepath.Base(path))
		switch comp.Kind {
		case "zip":
			base := componentBaseDir(comp.Target)
			if base == "" {
				return "", errors.New("无法定位安装目录")
			}
			a.emitComp(id, "install", 65, "解压 "+filepath.Base(path))
			check, err := a.stageComponentZip(comp, path, base, id, 65, 25, true)
			if err != nil {
				if len(check.missing) > 0 {
					a.emitComp(id, "error", 0, "包内缺少文件")
				}
				return "", err
			}
			if len(check.mismatched) > 0 {
				note = joinNote(note, fmt.Sprintf("%d 个文件与清单不一致，可能是别的版本", len(check.mismatched)))
			}

		case "file":
			if len(comp.Files) == 0 {
				return "", errors.New("清单缺少文件信息")
			}
			base := componentSingleFileBaseDir(comp)
			if base == "" {
				return "", errors.New("无法定位组件目录")
			}
			if err := os.MkdirAll(base, 0o755); err != nil {
				return "", err
			}
			dst := safeJoin(base, comp.Files[0].Path)
			if dst == "" {
				return "", fmt.Errorf("清单里的单文件路径非法：%s", comp.Files[0].Path)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return "", err
			}
			if err := ensureResolvedPathWithin(base, dst); err != nil {
				return "", err
			}
			a.emitComp(id, "install", 70, "落地组件文件 "+humanMB(st.Size()))
			if !samePath(path, dst) {
				if err := copyFileTransactional(path, dst, st.Mode().Perm(), func() error {
					if comp.ID != "image" {
						return nil
					}
					a.emitComp(id, "install", 85, "导入镜像（最慢的一步，取决于磁盘）")
					if _, err := a.importImageFromLocked(dst); err != nil {
						return fmt.Errorf("镜像导入失败：%w", err)
					}
					return nil
				}); err != nil {
					return "", err
				}
			} else if comp.ID == "image" {
				a.emitComp(id, "install", 85, "导入镜像（最慢的一步，取决于磁盘）")
				if _, err := a.importImageFromLocked(dst); err != nil {
					return "", fmt.Errorf("镜像导入失败：%w", err)
				}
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
		return note, nil
	}

	needed := componentInstallNeedsSandboxStop() && componentTouchesSandboxBinaries(comp)
	installErr := a.withSandboxLifecycle(comp.ID, needed, func() error {
		var err error
		note, err = install()
		return err
	})
	if installErr != nil {
		return note, installErr
	}
	a.emitComp(id, "done", 100, "已就绪")
	return note, nil
}

// verifyComponentFiles 逐文件比对，返回缺失与不一致两组（都不为空说明包能用但版本存疑）。
func verifyComponentFiles(comp *ManifestComponent) (missing, mismatched []string) {
	base := componentBaseDir(comp.Target)
	bufp := fileHashBufferPool.Get().(*[]byte)
	defer fileHashBufferPool.Put(bufp)
	for _, f := range comp.Files {
		p := safeJoin(base, f.Path)
		if p == "" {
			missing = append(missing, f.Path)
			continue
		}
		got, err := fileSHASumWithBuffer(p, *bufp)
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

// ImportBundleDialog 导入一整包离线组件/插件，并按各自 target 合并到安装或数据目录。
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

func manifestPathRoot(raw string) string {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	raw = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(filepath.FromSlash(raw))), "./")
	if raw == "" || raw == "." {
		return ""
	}
	if i := strings.IndexByte(raw, '/'); i >= 0 {
		return raw[:i]
	}
	return raw
}

func componentBundleRootKey(root string) string {
	root = filepath.ToSlash(strings.TrimSpace(root))
	if goruntime.GOOS == "windows" {
		return strings.ToLower(root)
	}
	return root
}

func componentBundleRoots(c *ManifestComponent) []string {
	if c == nil {
		return nil
	}
	if c.ID == "image" || c.Target == "data/incoming" {
		return []string{"incoming"}
	}
	seen := map[string]bool{}
	var roots []string
	for _, f := range c.Files {
		if root := manifestPathRoot(f.Path); root != "" && !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	if len(roots) > 0 {
		return roots
	}
	switch c.ID {
	case "qemu":
		return []string{"qemu"}
	case "kernel":
		return []string{"initramfs", "kernels"}
	case "image":
		return []string{"incoming"}
	}
	return nil
}

func componentBundleUsable(c *ManifestComponent) bool {
	if c == nil {
		return false
	}
	return componentPackageMatchesCurrent(c) ||
		(componentUsesExternalProvider(c) && componentMatchesCurrentPlatform(c))
}

func componentBundleUsableInStaging(c *ManifestComponent, staging string) bool {
	if componentBundleUsable(c) {
		return true
	}
	if c != nil && c.ID == "runtime" && !componentHasExplicitPlatform(c) {
		candidate := safeJoin(staging, runtimeFileName())
		return candidate != "" && isExecutableFile(candidate)
	}
	if c != nil && c.ID == "qemu" && !componentHasExplicitPlatform(c) && !isWindowsOnlyAsset(c.Asset) {
		for _, dir := range []string{filepath.Join(staging, "qemu", "bin"), filepath.Join(staging, "qemu")} {
			candidate := filepath.Join(dir, qemuBinaryName())
			if isExecutableFile(candidate) {
				return true
			}
		}
	}
	return false
}

// ImportBundle 先解到独立暂存区并核对，再按 target 合并进安装或数据目录。
// 外部整包不会未经检查直接覆盖正在使用的 runtime，也不会把“文件不同”登记成官方原包。
func (a *App) ImportBundle(path string) (result string, err error) {
	// 整包导入也是原地覆盖 runtime / qemu，占用错误在这里统一翻译成人话。
	defer func() { err = componentInstallBusyError(err) }()

	installRoot, dataRoot := componentRoots()
	if dataRoot == "" || installRoot == "" {
		return "", errors.New("无法定位安装或数据目录")
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("无法读取离线包：%w", err)
	}
	if !st.Mode().IsRegular() {
		return "", errors.New("请选择普通 ZIP 文件")
	}
	if err := validateZipArchivePaths(path); err != nil {
		return "", err
	}
	manifest, manifestErr := loadManifest()
	var notes []string
	mismatchedComponents := map[string]bool{}
	if manifestErr == nil && manifest.Schema >= 4 && manifest.channelKey == "" {
		return "", fmt.Errorf("当前平台没有 %s-%s 组件通道", goruntime.GOOS, goruntime.GOARCH)
	}
	if manifestErr != nil {
		notes = append(notes, "组件清单不可用，仅导入当前平台可识别的共享资产")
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

	var runtimeSrc string
	runtimeInstalled := false
	allowedRoots := map[string]string{}
	var selected []*ManifestComponent
	if manifestErr == nil {
		selected = manifest.componentsForStatus()
		a.emitComp("bundle", "install", 68, "核对暂存文件与平台")
		for _, c := range selected {
			if err := validateManifestComponentPaths(c); err != nil {
				return "", err
			}
			usable := componentBundleUsableInStaging(c, staging)
			if !usable {
				notes = append(notes, fmt.Sprintf("%s 不适用于当前平台/架构，已跳过", c.ID))
				continue
			}
			if err := validateStagedComponentPlatform(c, staging); err != nil {
				return "", err
			}
			rootBase := componentBaseDir(c.Target)
			if rootBase == "" {
				return "", fmt.Errorf("组件 %s 无法定位落地目录", c.ID)
			}
			if err := os.MkdirAll(rootBase, 0o755); err != nil {
				return "", err
			}
			for _, root := range componentBundleRoots(c) {
				key := componentBundleRootKey(root)
				if previous, exists := allowedRoots[key]; exists && !samePath(previous, rootBase) {
					return "", fmt.Errorf("离线包顶层目录 %s 同时属于安装目录和数据目录", root)
				}
				allowedRoots[key] = rootBase
			}
			if c.Kind == "file" && len(c.Files) > 0 {
				stagedBase := staging
				if c.ID == "image" || c.Target == "data/incoming" {
					stagedBase = filepath.Join(staging, "incoming")
				}
				p := safeJoin(stagedBase, c.Files[0].Path)
				if p == "" {
					return "", fmt.Errorf("离线包单文件路径非法：%s", c.Files[0].Path)
				}
				got, sumErr := fileSHASum(p)
				if sumErr != nil {
					notes = append(notes, fmt.Sprintf("%s 未完整包含（缺 %s）", c.ID, c.Files[0].Path))
				} else if c.Files[0].Sha256 != "" && !strings.EqualFold(got, c.Files[0].Sha256) {
					mismatchedComponents[c.ID] = true
					notes = append(notes, c.ID+" 与清单文件不同")
				}
				continue
			}
			if c.ID == "runtime" {
				candidates := []string{safeJoin(staging, runtimeFileName())}
				for _, f := range c.Files {
					if filepath.Base(filepath.FromSlash(f.Path)) == runtimeFileName() {
						candidates = append(candidates, safeJoin(staging, f.Path))
					}
				}
				for _, candidate := range candidates {
					if candidate != "" && isExecutableFile(candidate) {
						runtimeSrc = candidate
						break
					}
				}
				if runtimeSrc != "" {
					different := localComponentDiff(runtimeSrc, c.Files)
					if expected := runtimeManifestFile(c.Files); expected != nil && expected.Sha256 != "" {
						if got, sumErr := fileSHASum(runtimeSrc); sumErr == nil && !strings.EqualFold(got, expected.Sha256) {
							different = true
						}
					}
					if different {
						mismatchedComponents[c.ID] = true
						notes = append(notes, "runtime 与清单构建不同，将按本地构建登记")
					}
				}
				continue
			}
			if c.Kind != "zip" {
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
				mismatchedComponents[c.ID] = true
				notes = append(notes, fmt.Sprintf("%s 有 %d 个文件与清单不同", c.ID, len(mismatched)))
			}
		}
	} else {
		allowedRoots["initramfs"] = dataRoot
		allowedRoots["kernels"] = dataRoot
		allowedRoots["incoming"] = dataRoot
		if goruntime.GOOS == "windows" {
			allowedRoots["qemu"] = dataRoot
		}
		if candidate := safeJoin(staging, runtimeFileName()); candidate != "" && isExecutableFile(candidate) {
			runtimeSrc = candidate
		}
	}

	writeBundle := func() (result string, retErr error) {
		tx := &pathTransaction{}
		committed := false
		defer func() {
			if committed {
				return
			}
			if restoreErr := tx.rollback(); restoreErr != nil {
				if retErr == nil {
					retErr = fmt.Errorf("写入失败，回滚失败：%w", restoreErr)
				} else {
					retErr = fmt.Errorf("%v；回滚失败：%w", retErr, restoreErr)
				}
			}
		}()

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
				if err := tx.backupPath(runtimeDst); err != nil {
					return "", fmt.Errorf("备份 runtime 失败：%w", err)
				}
				if err := copyFile(runtimeSrc, runtimeDst, 0o755); err != nil {
					return "", fmt.Errorf("运行时没能落到安装目录：%w", err)
				}
			}
			runtimeInstalled = true
			if err := os.Remove(runtimeSrc); err != nil && !os.IsNotExist(err) {
				return "", err
			}
		}

		entries, err := os.ReadDir(staging)
		if err != nil {
			return "", err
		}
		a.emitComp("bundle", "install", 74, "写入组件目录")
		for _, entry := range entries {
			name := entry.Name()
			if isRuntimeArtifactName(name) {
				continue
			}
			rootBase, allowed := allowedRoots[componentBundleRootKey(name)]
			if !allowed {
				if name == "qemu" {
					notes = append(notes, "qemu 不适用于当前平台/架构，已跳过")
				}
				continue
			}
			src := safeJoin(staging, name)
			dst := safeJoin(rootBase, name)
			if src == "" || dst == "" {
				return "", fmt.Errorf("离线包顶层路径非法：%s", name)
			}
			if err := ensureResolvedPathWithin(rootBase, dst); err != nil {
				return "", err
			}
			if err := tx.backupPath(dst); err != nil {
				return "", fmt.Errorf("备份 %s 失败：%w", name, err)
			}
			if entry.IsDir() {
				if err := copyTree(src, dst); err != nil {
					return "", fmt.Errorf("复制 %s 失败：%w", name, err)
				}
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return "", err
			}
			if info.Mode().IsRegular() {
				if err := copyFile(src, dst, info.Mode().Perm()); err != nil {
					return "", fmt.Errorf("复制 %s 失败：%w", name, err)
				}
			}
		}

		if manifestErr == nil {
			var incomplete []string
			for _, c := range selected {
				usable := componentBundleUsable(c)
				if c.ID == "runtime" && !componentHasExplicitPlatform(c) && runtimeInstalled {
					usable = true
				}
				if (c.Kind != "zip" && c.Kind != "file") || !usable {
					continue
				}
				ok, diff, why := checkComponentFiles(c)
				if !ok {
					incomplete = append(incomplete, fmt.Sprintf("%s（%s）", c.ID, why))
					continue
				}
				recordedHash := c.Sha256
				if diff || mismatchedComponents[c.ID] {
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
		tx.commit()
		committed = true
		return strings.Join(notes, "；"), nil
	}

	needed := componentInstallNeedsSandboxStop() && bundleTouchesSandboxBinaries(staging)
	writeErr := a.withSandboxLifecycle("bundle", needed, func() error {
		_, err := writeBundle()
		return err
	})
	if writeErr != nil {
		return strings.Join(notes, "；"), writeErr
	}

	var imagePath string
	if manifestErr == nil {
		if image := manifest.componentForUse("image"); image != nil && componentBundleUsable(image) && len(image.Files) > 0 {
			imagePath = safeJoin(filepath.Join(dataRoot, "incoming"), image.Files[0].Path)
		}
	} else {
		matches, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.tar"))
		matches2, _ := filepath.Glob(filepath.Join(dataRoot, "incoming", "*.oci"))
		matches = append(matches, matches2...)
		if len(matches) > 0 {
			imagePath = matches[0]
		}
	}
	if imagePath != "" {
		if info, err := os.Stat(imagePath); err == nil && info.Mode().IsRegular() {
			a.emitComp("bundle", "install", 82, "导入镜像（耗时取决于磁盘）")
			if _, err := a.importImageFrom(imagePath); err != nil {
				notes = append(notes, "镜像导入失败："+err.Error())
			}
		}
	}

	a.emitComp("bundle", "done", 100, "离线包已导入")
	return strings.Join(notes, "；"), nil
}

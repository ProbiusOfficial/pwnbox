package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	goruntime "runtime"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

const (
	vmName        = "helloctf-vm"
	desktopVMArch = "amd64"
	containerID   = "pwnbox-shell"
	containerImg  = "pwnbox/pwn:ubuntu24"
	workspaceDir  = "/root"

	// guestPathEnv 与镜像里 pwn 环境的 PATH 对齐：pwntools 在 /opt/pwn-venv。
	guestPathEnv = "/opt/pwn-venv/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	// osc7Prompt 让 bash 每个提示符都把 cwd 用 OSC 7 告诉前端，文件树才能跟着终端走。
	osc7Prompt = `printf "\033]7;file://%s%s\033\\" "$HOSTNAME" "$PWD"`

	frameStdin      byte = 0
	frameStdinClose byte = 1
	frameStdout     byte = 2
	frameStderr     byte = 3
	frameExit       byte = 4
	frameError      byte = 5
)

// guestEnv 是容器 exec 的固定环境。guest-agent 只有在传入 env 非空时
// 才会合并容器 spec 的 env，所以这里必须显式给全，否则 HOME/PATH 会丢。
func guestEnv() map[string]string {
	return map[string]string{
		"HOME":           "/root",
		"SHELL":          "/bin/bash",
		"PATH":           guestPathEnv,
		"TERM":           "xterm-256color",
		"LANG":           "C.UTF-8",
		"PROMPT_COMMAND": osc7Prompt,
	}
}

type App struct {
	ctx context.Context

	mu       sync.Mutex
	sessions map[string]*termSession
	image    string

	readyMu sync.Mutex
	readyAt time.Time

	daemonMu sync.Mutex
	daemonAt time.Time

	// updating 防止连续点击/双实例把同一批文件替换两次
	updating atomic.Bool

	rawMu     sync.Mutex
	rawServer *http.Server
	rawLogMu  sync.Mutex

	rawWaitMu sync.Mutex
	rawWait   map[string]chan rawResult

	// 用户可见的初始化（StartSandbox）：可取消 ctx + 轮询 daemon 日志/提醒状态
	initMu        sync.Mutex
	initCancel    context.CancelFunc
	initRunID     uint64
	initCancelled bool
}

type termSession struct {
	id    string
	cwd   string
	nonce string
	conn  net.Conn
	done  chan struct{}
}

type FileEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Kind string `json:"kind"` // dir | file | link
	Size int64  `json:"size"`
}

type ImageInfo struct {
	Name   string `json:"name"`
	Tag    string `json:"tag"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int32  `json:"exitCode"`
}

type rawCommand struct {
	Action    string `json:"action"`
	Selector  string `json:"selector,omitempty"`
	Text      string `json:"text,omitempty"`
	Code      string `json:"code,omitempty"`
	Key       string `json:"key,omitempty"`
	Session   string `json:"session,omitempty"`
	Path      string `json:"path,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	WaitMS    int    `json:"wait_ms,omitempty"`
}

// rawResult 是前端动作执行完回传的结果，供 /raw 同步等待。
type rawResult struct {
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
	Output string `json:"output,omitempty"`
}

func NewApp() *App {
	return &App{
		sessions: map[string]*termSession{},
		image:    containerImg,
		rawWait:  map[string]chan rawResult{},
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	// 上一轮更新留下的 .old / .update 只能等旧进程退出后才删得掉
	cleanupUpdateLeftovers()
	// 老版本把 UninstallString 指向 uninstall.cmd；升级后第一次启动纠正成 exe，
	// 同时把记录里的数据目录和当前事实对齐（只对已登记过的安装生效，便携运行不写）。
	refreshRegistrationIfInstalled()
	if saved := strings.TrimSpace(readImagePreference()); saved != "" {
		a.image = saved
	}
	if os.Getenv("PWNBOX_RAW") == "1" {
		if err := a.startRawServer(); err != nil {
			runtime.EventsEmit(a.ctx, "pwnbox:raw-error", err.Error())
		}
	}
}
func (a *App) domReady(ctx context.Context) {}
func (a *App) beforeClose(ctx context.Context) bool {
	a.closeAllSessions()
	if a.ReleaseOnClose() {
		a.releaseSandbox()
	}
	return false
}

// ReleaseOnClose 报告关闭窗口时是否停止容器与虚拟机（释放 QEMU 占用的内存）。
func (a *App) ReleaseOnClose() bool {
	value, err := readPref("pwnbox-release-on-close")
	if err != nil {
		return false
	}
	return value == "1"
}

// SetReleaseOnClose 切换关闭行为；保留沙箱可使下次启动直接恢复连接。
func (a *App) SetReleaseOnClose(on bool) error {
	value := "0"
	if on {
		value = "1"
	}
	return writePref("pwnbox-release-on-close", value)
}

// AITakeoverMode 返回 AI 接管方式：visible（默认，必须走界面终端）或 silent。
func (a *App) AITakeoverMode() string {
	value, err := readPref("pwnbox-ai-mode")
	if err != nil {
		return "visible"
	}
	if value == "silent" {
		return "silent"
	}
	return "visible"
}

// SetAITakeoverMode 持久化 AI 接管方式；visible 让 AI 的每一步都落在界面终端里。
func (a *App) SetAITakeoverMode(mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "visible" && mode != "silent" {
		return fmt.Errorf("invalid ai mode: %s", mode)
	}
	return writePref("pwnbox-ai-mode", mode)
}

// aiPolicy 是给 AI 的硬约束说明，和模式一起从 /raw/health 返回。
func aiPolicy(mode string) string {
	if mode == "silent" {
		return "允许 eval/RunCommand 静默执行；每步仍需写 RAW 日志并汇报进度。"
	}
	return "只能通过 type/terminal-write/exec-visible/screen 操作界面终端；禁止 eval 执行写操作和 run-file。"
}

// releaseSandbox 先停容器再停 VM，尽量让 QEMU 优雅退出（直接杀进程有写坏磁盘的风险）。
func (a *App) releaseSandbox() {
	_, _ = a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/stop", nil, 20*time.Second)
	path, err := runtimePath()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "vm", "stop", vmName)
	cmd.Env = BuildRuntimeEnv()
	cmd.SysProcAttr = procAttrs(true)
	_, _ = cmd.CombinedOutput()
}
func (a *App) shutdown(ctx context.Context) {
	a.closeAllSessions()
	a.stopRawServer()
}

// DaemonHealth 返回控制面健康摘要，供前端状态条显示。
func (a *App) DaemonHealth() (string, error) {
	if err := a.ensureDaemon(); err != nil {
		return "", err
	}
	body, err := a.doJSON(http.MethodGet, "/v1/health", nil, 3*time.Second)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// CurrentImage 返回当前沙箱使用的镜像。
func (a *App) CurrentImage() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.image
}

// ListImages 返回 daemon 本地镜像列表。
func (a *App) ListImages() ([]ImageInfo, error) {
	if err := a.ensureDaemon(); err != nil {
		return nil, err
	}
	body, err := a.doJSON(http.MethodGet, "/v1/images", nil, 10*time.Second)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Name   string `json:"name"`
		Tag    string `json:"tag"`
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]ImageInfo, 0, len(raw))
	for _, im := range raw {
		out = append(out, ImageInfo{Name: im.Name, Tag: im.Tag, Digest: im.Digest, Size: im.Size})
	}
	sort.Slice(out, func(i, j int) bool { return fullTag(out[i]) < fullTag(out[j]) })
	return out, nil
}

// UseImage 切换下一次启动使用的镜像；需要重置沙箱才生效。
func (a *App) UseImage(tag string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return fmt.Errorf("image tag required")
	}
	for _, r := range tag {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._:-", r)) {
			return fmt.Errorf("invalid image tag")
		}
	}
	a.mu.Lock()
	a.image = tag
	a.mu.Unlock()
	_ = writePref("pwnbox-image", tag)
	return nil
}

// bundledImagePath 查找随包携带的工具链镜像（assets/*.oci.tar）。
// 在线安装包没有 assets/ 目录时返回空字符串。
func bundledImagePath(dir string) string {
	cands, _ := filepath.Glob(filepath.Join(dir, "assets", "*.oci.tar"))
	if len(cands) == 0 {
		return ""
	}
	sort.Strings(cands)
	return cands[0]
}

func bundledImageManifestFile(m *ManifestV3) (ManifestFile, error) {
	if m == nil {
		return ManifestFile{}, fmt.Errorf("当前组件清单不可用，无法校验包内镜像")
	}
	component, err := m.componentForOperation("image")
	if err != nil {
		return ManifestFile{}, fmt.Errorf("当前组件清单没有可用的 image 组件，无法校验包内镜像: %w", err)
	}
	if len(component.Files) == 0 {
		return ManifestFile{}, fmt.Errorf("当前组件清单的 image.files 为空，无法校验包内镜像")
	}
	expected := component.Files[0]
	if expected.Size <= 0 {
		return ManifestFile{}, fmt.Errorf("当前组件清单的 image.files[0].size 无效，无法校验包内镜像")
	}
	expected.Sha256 = strings.TrimSpace(expected.Sha256)
	decoded, err := hex.DecodeString(expected.Sha256)
	if err != nil || len(decoded) != 32 {
		return ManifestFile{}, fmt.Errorf("当前组件清单的 image.files[0].sha256 无效，无法校验包内镜像")
	}
	return expected, nil
}

func verifyBundledImageFile(path string, expected ManifestFile) error {
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("读取包内镜像失败: %w", err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("包内镜像不是普通文件: %s", path)
	}
	if st.Size() != expected.Size {
		return fmt.Errorf("包内镜像大小与当前清单不符（实际 %d，期望 %d）", st.Size(), expected.Size)
	}
	got, err := fileSHASum(path)
	if err != nil {
		return fmt.Errorf("计算包内镜像 SHA-256 失败: %w", err)
	}
	if !strings.EqualFold(got, expected.Sha256) {
		return fmt.Errorf("包内镜像 SHA-256 与当前清单不符")
	}
	return nil
}

// selectBundledImageFile 优先使用构建时嵌入的当前 channel 清单。
// 只有内嵌快照不可用（或没有可用 image.files[0] 元数据）时，才调用 fallback。
func selectBundledImageFile(embedded *ManifestV3, embeddedErr error, fallback func() (*ManifestV3, error)) (ManifestFile, error) {
	embeddedReason := embeddedErr
	if embeddedReason == nil {
		if expected, err := bundledImageManifestFile(embedded); err == nil {
			return expected, nil
		} else {
			embeddedReason = err
		}
	}
	if fallback == nil {
		return ManifestFile{}, fmt.Errorf("内嵌组件清单不可用，且没有回退清单: %w", embeddedReason)
	}
	fallbackManifest, err := fallback()
	if err != nil {
		return ManifestFile{}, fmt.Errorf("内嵌组件清单不可用（%v），回退清单也不可用: %w", embeddedReason, err)
	}
	expected, err := bundledImageManifestFile(fallbackManifest)
	if err != nil {
		return ManifestFile{}, fmt.Errorf("内嵌组件清单不可用（%v），回退清单的 image 元数据也不可用: %w", embeddedReason, err)
	}
	return expected, nil
}

func bundledImageFileFromManifests() (ManifestFile, error) {
	embedded, embeddedErr := parseEmbeddedManifest()
	return selectBundledImageFile(embedded, embeddedErr, loadManifest)
}

func verifyBundledImage(path string) error {
	expected, err := bundledImageFileFromManifests()
	if err != nil {
		return fmt.Errorf("当前组件清单不可用，无法校验包内镜像: %w", err)
	}
	return verifyBundledImageFile(path, expected)
}

// ImportBundledImage 校验并导入包内镜像，省掉在文件对话框里翻找 assets 目录。
func (a *App) ImportBundledImage() (ImageInfo, error) {
	exe, err := os.Executable()
	if err != nil {
		return ImageInfo{}, err
	}
	p := bundledImagePath(bundledPayloadRootFor(goruntime.GOOS, exe))
	if p == "" {
		return ImageInfo{}, fmt.Errorf("安装包里没有找到镜像文件（assets/*.oci.tar）")
	}
	if err := verifyBundledImage(p); err != nil {
		return ImageInfo{}, err
	}
	return a.importImageFrom(p)
}

func (a *App) ImportImage() (ImageInfo, error) {
	path, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择工具链镜像包",
		Filters: []runtime.FileFilter{
			{DisplayName: "OCI 镜像包 (*.tar, *.oci)", Pattern: "*.tar;*.oci"},
		},
	})
	if err != nil {
		return ImageInfo{}, err
	}
	if strings.TrimSpace(path) == "" {
		return ImageInfo{}, nil
	}
	return a.importImageFrom(path)
}

// importMu 串行化镜像导入。按钮未禁用时连点、或向导与镜像页同时触发，都会并发上传
// 同一个 545MB 包：界面被拖到「未响应」，daemon 还要抢同一把导入锁，最后表现为闪退。
var importMu sync.Mutex

// importImageFrom 确保当前 daemon 就绪后，把镜像包流式上传到它。
func (a *App) importImageFrom(path string) (ImageInfo, error) {
	if err := a.ensureDaemon(); err != nil {
		return ImageInfo{}, err
	}
	return a.importImageFromAtCurrent(path)
}

func (a *App) importImageFromLocked(path string) (ImageInfo, error) {
	if err := a.ensureDaemonLocked(); err != nil {
		return ImageInfo{}, err
	}
	return a.importImageFromAtCurrent(path)
}

func (a *App) importImageFromAtCurrent(path string) (ImageInfo, error) {
	token, err := readAdminToken()
	if err != nil {
		return ImageInfo{}, err
	}
	return a.importImageFromAt(path, daemonAddress(), token)
}

// importImageFromAt 使用调用方已经确认的 daemon 地址和 token，供安装流程连接目标数据目录。
// 不能先 ReadFile：单个镜像包 500MB+，会顶满内存。
func (a *App) importImageFromAt(path, addr, token string) (ImageInfo, error) {
	ref := a.CurrentImage()
	return a.importImageFromAtRef(path, addr, token, ref)
}

func (a *App) importImageFromAtRef(path, addr, token, ref string) (ImageInfo, error) {
	if !importMu.TryLock() {
		return ImageInfo{}, fmt.Errorf("正在导入镜像，请等待当前导入完成")
	}
	defer importMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("打开镜像包失败: %w", err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return ImageInfo{}, err
	}
	if !st.Mode().IsRegular() {
		return ImageInfo{}, fmt.Errorf("请选择一个镜像包文件")
	}
	total := st.Size()
	addr = strings.TrimSpace(addr)
	token = strings.TrimSpace(token)
	if addr == "" || token == "" {
		return ImageInfo{}, fmt.Errorf("daemon 地址或认证信息为空")
	}

	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = containerImg
	}
	req, err := http.NewRequest(http.MethodPost,
		"http://"+addr+"/v1/images/load?tag="+url.QueryEscape(ref),
		&importProgressReader{r: f, total: total, ctx: a.ctx})
	if err != nil {
		return ImageInfo{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.ContentLength = total

	client := &http.Client{Timeout: 60 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return ImageInfo{}, fmt.Errorf("导入中断: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return ImageInfo{}, fmt.Errorf("导入失败: %s", msg)
	}

	var raw struct {
		Digest string      `json:"digest"`
		Tag    string      `json:"tag"`
		Images []ImageInfo `json:"images"`
	}
	_ = json.Unmarshal(body, &raw)
	if len(raw.Images) > 0 {
		raw.Digest = raw.Images[0].Digest
		raw.Tag = raw.Images[0].Tag
	}

	name, tag := ref, ""
	if i := strings.LastIndex(ref, ":"); i > 0 {
		name, tag = ref[:i], ref[i+1:]
	}
	if strings.TrimSpace(raw.Tag) != "" {
		tag = strings.TrimSpace(raw.Tag)
	}
	return ImageInfo{Name: name, Tag: tag, Digest: raw.Digest, Size: total}, nil
}

// ensureBundledImageImported 在目标 daemon 中重新导入包内镜像。
// full 安装每次都按内嵌清单校验并上传，固定使用默认 containerImg；返回 true 表示本次完成导入。
func (a *App) ensureBundledImageImported(srcDir, addr, token string) (bool, error) {
	path := bundledImagePath(srcDir)
	if path == "" {
		return false, fmt.Errorf("安装包里没有找到镜像文件（assets/*.oci.tar）")
	}
	if err := verifyBundledImage(path); err != nil {
		return false, err
	}
	if _, err := a.importImageFromAtRef(path, addr, token, containerImg); err != nil {
		return false, err
	}
	return true, nil
}

// ensureInstallBundledImage 兼容没有镜像 tar 的旧式 full payload。
// 只有发现包内镜像时才发 image 事件并访问 daemon；显式 ImportBundledImage 仍单独负责报错。
func (a *App) ensureInstallBundledImage(srcDir, addr, token string, emit func()) (bool, error) {
	if bundledImagePath(srcDir) == "" {
		return false, nil
	}
	if emit != nil {
		emit()
	}
	return a.ensureBundledImageImported(srcDir, addr, token)
}

// importProgressReader 按 300ms 节流上报进度，避免逐块事件把前端淹了。
type importProgressReader struct {
	r     io.Reader
	total int64
	read  int64
	ctx   context.Context
	last  time.Time
}

func (p *importProgressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	now := time.Now()
	if p.ctx != nil && (now.Sub(p.last) >= 300*time.Millisecond || err == io.EOF) {
		p.last = now
		pct := 0
		if p.total > 0 {
			pct = int(p.read * 100 / p.total)
		}
		runtime.EventsEmit(p.ctx, "pwnbox:import", map[string]any{
			"read": p.read, "total": p.total, "percent": pct, "done": err == io.EOF,
		})
	}
	return n, err
}

// StartSandbox 确保 VM 与做题容器处于运行状态，并广播 pwnbox:boot 启动进度。
// 只用于「用户可见的启动流程」（前端 boot()/reconnect()）。
func (a *App) StartSandbox() error {
	return a.ensureSandbox(true)
}

var errSandboxInitStopped = errors.New("初始化已停止")

func (a *App) initWasCancelled() bool {
	a.initMu.Lock()
	defer a.initMu.Unlock()
	return a.initCancelled
}

// mapInitError 把用户停止/取消导致的错误归一成 errSandboxInitStopped，前端据此保留「已停止」界面而不是弹启动失败。
func (a *App) mapInitError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if a.initWasCancelled() || (ctx != nil && ctx.Err() != nil) {
		return errSandboxInitStopped
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "初始化已停止") || strings.Contains(msg, "context canceled") || strings.Contains(msg, "container create cancelled") {
		return errSandboxInitStopped
	}
	return err
}

// ContinueSandboxInit 确认继续等待超时提醒：不重置已用时间，daemon 侧 120s 后才会再次提醒。
func (a *App) ContinueSandboxInit() error {
	if _, err := a.doJSON(http.MethodPost, "/v1/init/ack", map[string]any{"vm": vmName}, 5*time.Second); err != nil {
		return fmt.Errorf("继续等待: %w", err)
	}
	return nil
}

// StopSandboxInit 用户主动停止当前初始化：取消本地等待，并让 daemon 取消 job、停止 VM。
func (a *App) StopSandboxInit() error {
	a.initMu.Lock()
	a.initCancelled = true
	cancel := a.initCancel
	a.initMu.Unlock()
	if cancel != nil {
		cancel()
	}
	// daemon 侧初始化 ctx 独立于 HTTP 请求，必须显式取消并停 VM（优雅关机最多约 6s）。
	if _, err := a.doJSON(http.MethodPost, "/v1/init/cancel", map[string]any{"vm": vmName}, 12*time.Second); err != nil {
		return fmt.Errorf("停止初始化: %w", err)
	}
	return nil
}

type appInitLogLine struct {
	Seq    int64  `json:"seq"`
	TS     int64  `json:"ts"`
	Stage  string `json:"stage,omitempty"`
	Source string `json:"source"`
	Level  string `json:"level,omitempty"`
	Key    string `json:"key,omitempty"`
	Text   string `json:"text"`
}

type appInitStatus struct {
	VM            string           `json:"vm"`
	Active        bool             `json:"active"`
	Phase         string           `json:"phase"`
	Stage         string           `json:"stage,omitempty"`
	ElapsedMS     int64            `json:"elapsed_ms"`
	ThresholdS    int              `json:"threshold_s"`
	ReminderDue   bool             `json:"reminder_due"`
	ReminderCount int              `json:"reminder_count"`
	Error         string           `json:"error,omitempty"`
	LastSeq       int64            `json:"last_seq"`
	Lines         []appInitLogLine `json:"lines"`
}

// pollInitStatus 在用户可见的初始化期间每 300ms 增量拉取 daemon 初始化日志与提醒状态，
// 通过 Wails 事件推给前端（pwnbox:init-log / pwnbox:init-state）。
func (a *App) pollInitStatus(stop <-chan struct{}) {
	var after int64
	client := &http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-stop:
			return
		default:
		}
		token, err := readAdminToken()
		if err == nil {
			statusURL := fmt.Sprintf("http://%s/v1/init/status?vm=%s&after=%d", daemonAddress(), url.QueryEscape(vmName), after)
			req, reqErr := http.NewRequest(http.MethodGet, statusURL, nil)
			if reqErr == nil {
				req.Header.Set("Authorization", "Bearer "+token)
				if resp, respErr := client.Do(req); respErr == nil {
					data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						var st appInitStatus
						if json.Unmarshal(data, &st) == nil {
							for _, line := range st.Lines {
								if line.Seq <= after {
									continue
								}
								after = line.Seq
								runtime.EventsEmit(a.ctx, "pwnbox:init-log", map[string]any{
									"seq":    line.Seq,
									"ts":     line.TS,
									"stage":  line.Stage,
									"source": line.Source,
									"level":  line.Level,
									"key":    line.Key,
									"text":   line.Text,
								})
							}
							runtime.EventsEmit(a.ctx, "pwnbox:init-state", map[string]any{
								"vm":             st.VM,
								"active":         st.Active,
								"phase":          st.Phase,
								"stage":          st.Stage,
								"elapsed_ms":     st.ElapsedMS,
								"threshold_s":    st.ThresholdS,
								"reminder_due":   st.ReminderDue,
								"reminder_count": st.ReminderCount,
								"error":          st.Error,
							})
						}
					}
				}
			}
		}
		select {
		case <-stop:
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// ensureSandbox 与 StartSandbox 等价，progress=false 时不广播 pwnbox:boot。
//
// RunCommand / ListFiles / AttachTerminal 都会顺带确保沙箱可用，它们并不属于启动流程：
// 文件树每 2 秒轮询一次 ListFiles，若也在那里广播 pwnbox:boot，前端就会每 2 秒重放一遍
// 「daemon → ready」进度——启动遮罩反复显示/隐藏（界面闪烁），状态栏永远停在「连接中」。
//
// Issue #25：交互式启动不再使用 180s/300s/120s 的 HTTP 硬超时——TCG 软件模拟下 VM 启动与
// 镜像解包可能远超这些阈值。初始化 ctx 独立可取消（用户点「停止初始化」才取消），
// 超时提醒由 daemon init hub 的 reminder_due 经轮询推给前端，不自动停止。
func (a *App) ensureSandbox(progress bool) error {
	bootStart := time.Now()
	emitBoot := func(stage string) {
		if !progress {
			return
		}
		runtime.EventsEmit(a.ctx, "pwnbox:boot", map[string]any{
			"stage":   stage,
			"elapsed": int(time.Since(bootStart).Seconds()),
		})
	}
	emitLog := func(source, level, text string) {
		if !progress {
			return
		}
		runtime.EventsEmit(a.ctx, "pwnbox:init-log", map[string]any{
			"ts":     time.Now().UnixMilli(),
			"source": source,
			"level":  level,
			"text":   text,
		})
	}
	emitWarn := func(text string) {
		emitLog("host", "warn", text)
	}

	ctx := context.Background()
	daemonReady := false
	needFinish := false
	if progress {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		a.initMu.Lock()
		a.initRunID++
		runID := a.initRunID
		a.initCancel = cancel
		a.initCancelled = false
		a.initMu.Unlock()
		stopPoll := make(chan struct{})
		go a.pollInitStatus(stopPoll)
		defer func() {
			close(stopPoll)
			if daemonReady {
				_, _ = a.doJSON(http.MethodPost, "/v1/init/finish", map[string]any{"vm": vmName}, 2*time.Second)
			}
			cancel()
			a.initMu.Lock()
			if a.initRunID == runID {
				a.initCancel = nil
			}
			a.initMu.Unlock()
		}()
	} else {
		// 非 boot 的按需确保：若真的触发了 VM 启动，也结束 daemon 侧初始化计时，避免旧状态残留。
		defer func() {
			if needFinish {
				_, _ = a.doJSON(http.MethodPost, "/v1/init/finish", map[string]any{"vm": vmName}, 2*time.Second)
			}
		}()
	}
	wrapErr := func(err error) error {
		if err == nil {
			return nil
		}
		if progress {
			return a.mapInitError(ctx, err)
		}
		return err
	}

	emitBoot("daemon")
	emitLog("host", "", "启动本地服务：runtime daemon")
	if err := a.ensureDaemon(); err != nil {
		emitWarn(fmt.Sprintf("本地服务启动失败：%v", err))
		return err
	}
	daemonReady = true
	emitLog("daemon", "ok", "本地服务就绪")
	// boot 里 StartSandbox 与 AttachTerminal 会连续调用，容器已在跑时直接返回，避免重复 ensure。
	if a.sandboxRunning() {
		emitBoot("ready")
		return nil
	}
	emitBoot("vm")
	emitLog("host", "", fmt.Sprintf("确保沙箱：开始启动虚拟机（%s · %s）", vmName, desktopVMArch))
	needFinish = true
	if _, err := a.doJSONCtx(ctx, http.MethodPost, "/v1/vm/ensure", map[string]any{
		"name": vmName, "arch": desktopVMArch,
	}); err != nil {
		mapped := wrapErr(fmt.Errorf("ensure VM: %w", err))
		if mapped != errSandboxInitStopped {
			emitWarn(mapped.Error())
		}
		return mapped
	}
	a.mu.Lock()
	image := a.image
	a.mu.Unlock()
	// 若旧容器存在但镜像不同（例如从 python:3.12-slim 切到 PWN 镜像），先重建。
	if state, err := a.doJSON(http.MethodGet, "/v1/containers/"+containerID, nil, 10*time.Second); err == nil {
		var existing struct {
			Image string `json:"image"`
		}
		if json.Unmarshal(state, &existing) == nil && existing.Image != "" && existing.Image != image {
			a.closeAllSessions()
			_, _ = a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/stop", nil, 30*time.Second)
			_, _ = a.doJSON(http.MethodDelete, "/v1/containers/"+containerID, nil, 30*time.Second)
		}
	}
	create := func() error {
		_, createErr := a.doJSONCtx(ctx, http.MethodPost, "/v1/containers/create", map[string]any{
			"id":      containerID,
			"name":    "pwnbox-shell",
			"image":   image,
			"command": []string{"/bin/sh", "-c", "sleep infinity"},
			"vm":      vmName,
			"arch":    desktopVMArch,
		})
		if createErr != nil && !strings.Contains(strings.ToLower(createErr.Error()), "already") {
			return fmt.Errorf("create container: %w", createErr)
		}
		return nil
	}
	start := func() error {
		if _, err := a.doJSONCtx(ctx, http.MethodPost, "/v1/containers/"+containerID+"/start", nil); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "already") {
				return fmt.Errorf("start container: %w", err)
			}
		}
		return nil
	}
	emitBoot("image")
	if err := create(); err != nil {
		mapped := wrapErr(err)
		if mapped != errSandboxInitStopped {
			emitWarn(mapped.Error())
		}
		return mapped
	}
	emitBoot("start")
	startErr := start()
	if startErr == nil {
		emitLog("done", "ok", fmt.Sprintf("沙箱就绪 · 总耗时 %.1fs", time.Since(bootStart).Seconds()))
		emitBoot("ready")
		return nil
	}
	if ctx.Err() != nil || a.initWasCancelled() {
		return errSandboxInitStopped
	}
	// start 失败通常意味着容器处于 stopped/dead（VM 重启后 containerd 任务已失效，daemon 会报 NotFound），
	// 此时 start 永远不可能成功，只能删除重建一次。
	a.closeAllSessions()
	_, _ = a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/stop", nil, 20*time.Second)
	if _, err := a.doJSON(http.MethodDelete, "/v1/containers/"+containerID, nil, 60*time.Second); err != nil {
		mapped := wrapErr(fmt.Errorf("recreate container: %w", err))
		if mapped != errSandboxInitStopped {
			emitWarn(mapped.Error())
		}
		return mapped
	}
	emitBoot("image")
	if err := create(); err != nil {
		mapped := wrapErr(err)
		if mapped != errSandboxInitStopped {
			emitWarn(mapped.Error())
		}
		return mapped
	}
	emitBoot("start")
	if err := start(); err != nil {
		mapped := wrapErr(err)
		if mapped != errSandboxInitStopped {
			emitWarn(mapped.Error())
		}
		return mapped
	}
	emitLog("done", "ok", fmt.Sprintf("沙箱就绪 · 总耗时 %.1fs", time.Since(bootStart).Seconds()))
	emitBoot("ready")
	a.readyMu.Lock()
	a.readyAt = time.Now()
	a.readyMu.Unlock()
	return nil
}

// daemonReadyRecently 判断最近是否已确认过 daemon 健康（5 秒内直接复用结论）。
func (a *App) daemonReadyRecently() bool {
	a.daemonMu.Lock()
	defer a.daemonMu.Unlock()
	return !a.daemonAt.IsZero() && time.Since(a.daemonAt) < 5*time.Second
}

func (a *App) markDaemonReady() {
	a.daemonMu.Lock()
	a.daemonAt = time.Now()
	a.daemonMu.Unlock()
}

// resetDaemonCache 丢掉「daemon 刚刚还健康 / 沙箱刚刚还就绪」的短期缓存。
// 切换数据目录、切换 daemon 地址、重装之后必须调用，否则会拿着旧结论继续用旧端口。
func (a *App) resetDaemonCache() {
	a.daemonMu.Lock()
	a.daemonAt = time.Time{}
	a.daemonMu.Unlock()
	a.readyMu.Lock()
	a.readyAt = time.Time{}
	a.readyMu.Unlock()
}

// sandboxRunning 判断做题容器是否真的可用，用于跳过重复的启动流程。
// 只看 daemon 的 host 记录不够：VM 重启后记录仍是 running，但来宾里的容器已不在运行态，
// 会直接导致列目录/执行报 “container is not running”。所以额外向来宾发一次极轻量 exec 探活。
func (a *App) sandboxRunning() bool {
	a.readyMu.Lock()
	if !a.readyAt.IsZero() && time.Since(a.readyAt) < 2*time.Second {
		a.readyMu.Unlock()
		return true
	}
	a.readyMu.Unlock()

	state, err := a.doJSON(http.MethodGet, "/v1/containers/"+containerID, nil, 8*time.Second)
	if err != nil {
		return false
	}
	var cur struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(state, &cur) != nil || cur.Status != "running" {
		return false
	}
	if _, err := a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/exec",
		map[string]any{"command": []string{"/bin/true"}}, 12*time.Second); err != nil {
		return false
	}
	a.readyMu.Lock()
	a.readyAt = time.Now()
	a.readyMu.Unlock()
	return true
}

// ResetSandbox 销毁并重建做题容器（文件改动会丢失）。
func (a *App) ResetSandbox() error {
	a.closeAllSessions()
	a.readyMu.Lock()
	a.readyAt = time.Time{}
	a.readyMu.Unlock()
	_, _ = a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/stop", nil, 30*time.Second)
	_, _ = a.doJSON(http.MethodDelete, "/v1/containers/"+containerID, nil, 30*time.Second)
	if err := a.ensureSandbox(false); err != nil {
		return err
	}
	return a.waitContainerReady(40)
}

// waitContainerReady 轮询到容器内能真正执行命令为止。
// 容器 start 返回不等于 guest 侧 shell 就绪，紧接着的 CreateDirectory / AttachTerminal
// 会撞上 "container is not running"，表现为重置后立即报错。
func (a *App) waitContainerReady(attempts int) error {
	var last error
	for i := 0; i < attempts; i++ {
		_, err := a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/exec",
			map[string]any{"command": []string{"/bin/sh", "-c", "true"}}, 6*time.Second)
		if err == nil {
			return nil
		}
		last = err
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("容器启动后未就绪: %w", last)
}

// DestroySandbox 停止并删除做题容器。
func (a *App) DestroySandbox() error {
	a.closeAllSessions()
	_, err := a.doJSON(http.MethodDelete, "/v1/containers/"+containerID, nil, 60*time.Second)
	return err
}

// AttachTerminal 建立一条真实 PTY 长连接，输出通过 Wails 事件推给前端。
// 保留旧签名供旧前端/调用方使用；新前端使用 AttachTerminalWithNonce 关联事件。
func (a *App) AttachTerminal(id, cwd string) error {
	return a.attachTerminal(id, cwd, "")
}

// AttachTerminalWithNonce 与 AttachTerminal 相同，但会把 nonce 原样带入终端事件。
func (a *App) AttachTerminalWithNonce(id, cwd, nonce string) error {
	return a.attachTerminal(id, cwd, nonce)
}

func (a *App) attachTerminal(id, cwd, nonce string) error {
	if id == "" {
		return fmt.Errorf("session id required")
	}
	nonce = strings.TrimSpace(nonce)
	if len(nonce) > 128 {
		return fmt.Errorf("session nonce too long")
	}
	if err := a.ensureSandbox(false); err != nil {
		return err
	}
	_ = a.TerminalClose(id)

	cwd = cleanGuestPath(cwd)
	inner := "exec /bin/bash -i"
	if cwd != "" && cwd != "/" {
		inner = fmt.Sprintf("cd %s 2>/dev/null || cd /root; exec /bin/bash -i", shQuote(cwd))
	}
	// 交互 exec 的 guest-agent 目前不接收 env/working_dir，用 /usr/bin/env 包一层，
	// 把 HOME/PATH/SHELL/TERM 显式带进去；否则 gdb 读不到 ~/.gdbinit、python3 也会落到系统解释器。
	shell := fmt.Sprintf(
		"exec /usr/bin/env HOME=/root SHELL=/bin/bash PATH=%s TERM=xterm-256color LANG=C.UTF-8 PROMPT_COMMAND=%s /bin/bash -c %s",
		shQuote(guestPathEnv), shQuote(osc7Prompt), shQuote(inner),
	)
	token, err := readAdminToken()
	if err != nil {
		return err
	}
	body, _ := jsonMarshal(map[string]any{
		"command": []string{"/bin/sh", "-c", shell}, "tty": true,
	})
	req := fmt.Sprintf(
		"POST /v1/containers/%s/exec/stream HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: Upgrade\r\n\r\n",
		containerID, daemonAddress(), token, len(body),
	)
	conn, err := net.DialTimeout("tcp", daemonAddress(), 10*time.Second)
	if err != nil {
		return fmt.Errorf("connect daemon: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		conn.Close()
		return err
	}
	if _, err := conn.Write(append([]byte(req), body...)); err != nil {
		conn.Close()
		return err
	}
	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		conn.Close()
		return fmt.Errorf("read upgrade response: %w", err)
	}
	if !strings.Contains(statusLine, "101") {
		conn.Close()
		return fmt.Errorf("upgrade failed: %s", strings.TrimSpace(statusLine))
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			conn.Close()
			return err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return err
	}

	sess := &termSession{id: id, cwd: cwd, nonce: nonce, conn: conn, done: make(chan struct{})}
	a.mu.Lock()
	a.sessions[id] = sess
	a.mu.Unlock()
	go a.pumpTerminal(sess, reader)
	return nil
}

// TerminalInput 把前端输入按 daemon framed PTY 协议写入来宾 shell。
func (a *App) TerminalInput(id, data string) error {
	a.mu.Lock()
	sess := a.sessions[id]
	a.mu.Unlock()
	if sess == nil {
		return fmt.Errorf("session %s not attached", id)
	}
	return writeFrame(sess.conn, frameStdin, []byte(data))
}

// TerminalClose 断开指定 PTY 流。
func (a *App) TerminalClose(id string) error {
	a.mu.Lock()
	sess := a.sessions[id]
	delete(a.sessions, id)
	a.mu.Unlock()
	if sess == nil {
		return nil
	}
	return sess.conn.Close()
}

func (a *App) closeAllSessions() {
	a.mu.Lock()
	sessions := a.sessions
	a.sessions = map[string]*termSession{}
	a.mu.Unlock()
	for _, s := range sessions {
		_ = s.conn.Close()
	}
}

// RunCommand 在容器里非交互执行一条 shell 命令。
func (a *App) RunCommand(script, cwd string) (ExecResult, error) {
	if err := a.ensureSandbox(false); err != nil {
		return ExecResult{}, err
	}
	payload := map[string]any{
		"command": []string{"/bin/sh", "-c", script},
		"env":     guestEnv(),
	}
	if c := cleanGuestPath(cwd); c != "" {
		payload["working_dir"] = c
	}
	body, err := a.doJSON(http.MethodPost, "/v1/containers/"+containerID+"/exec", payload, 120*time.Second)
	if err != nil {
		return ExecResult{}, err
	}
	var out ExecResult
	if err := json.Unmarshal(body, &out); err != nil {
		return ExecResult{}, err
	}
	if out.ExitCode != 0 && out.Stderr == "" {
		out.Stderr = fmt.Sprintf("exit code %d", out.ExitCode)
	}
	return out, nil
}

// ListFiles 列出容器中目录的直接子项。
func (a *App) ListFiles(dir string) ([]FileEntry, error) {
	dir = cleanGuestPath(dir)
	if dir == "" {
		dir = workspaceDir
	}
	res, err := a.RunCommand("find "+shQuote(dir)+" -maxdepth 1 -mindepth 1 -printf '%y\\t%f\\t%s\\n' 2>/dev/null", dir)
	if err != nil {
		return nil, err
	}
	kinds := map[string]string{"d": "dir", "f": "file", "l": "link"}
	entries := []FileEntry{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 || parts[1] == "" {
			continue
		}
		var size int64
		_, _ = fmt.Sscan(parts[2], &size)
		kind := kinds[parts[0]]
		if kind == "" {
			continue
		}
		entries = append(entries, FileEntry{
			Name: parts[1], Kind: kind, Size: size,
			Path: guestJoin(dir, parts[1]),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		if (entries[i].Kind == "dir") != (entries[j].Kind == "dir") {
			return entries[i].Kind == "dir"
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// ReadTextFile 读取容器中的 UTF-8 文件（上限 3 MiB）。
func (a *App) ReadTextFile(path string) (string, error) {
	path = cleanGuestPath(path)
	if path == "" {
		return "", fmt.Errorf("path required")
	}
	res, err := a.RunCommand("base64 -w0 -- "+shQuote(path), guestDir(path))
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
	}
	raw := strings.TrimSpace(res.Stdout)
	if len(raw) > 4*1024*1024 {
		return "", fmt.Errorf("文件过大（超过 4 MiB），请改用终端查看")
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// WriteTextFile 在容器中写入 UTF-8 文件。
func (a *App) WriteTextFile(path, content string) error {
	return a.upload(path, []byte(content))
}

// UploadFile 接收 base64 数据并写入容器，用于脚本和题目文件传输。
func (a *App) UploadFile(path, dataBase64 string) error {
	data, err := base64.StdEncoding.DecodeString(dataBase64)
	if err != nil {
		return err
	}
	return a.upload(path, data)
}

func (a *App) upload(path string, data []byte) error {
	path = cleanGuestPath(path)
	if path == "" {
		return fmt.Errorf("path required")
	}
	const chunk = 180 * 1024
	first := true
	for len(data) > 0 {
		n := chunk
		if len(data) < n {
			n = len(data)
		}
		part := base64.StdEncoding.EncodeToString(data[:n])
		op := ">"
		if !first {
			op = ">>"
		}
		res, err := a.RunCommand("printf %s "+shQuote(part)+" | base64 -d "+op+" "+shQuote(path), guestDir(path))
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
		}
		data = data[n:]
		first = false
	}
	if first {
		res, err := a.RunCommand(": > "+shQuote(path), guestDir(path))
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
		}
	}
	a.emitFS(path)
	return nil
}

// CreateFile 创建空文件。
func (a *App) CreateFile(path string) error {
	path = cleanGuestPath(path)
	if path == "" {
		return fmt.Errorf("path required")
	}
	return a.runOK("mkdir -p -- "+shQuote(guestDir(path))+" && : > "+shQuote(path), guestDir(path))
}

// CreateDirectory 创建目录。
func (a *App) CreateDirectory(path string) error {
	path = cleanGuestPath(path)
	if path == "" {
		return fmt.Errorf("path required")
	}
	return a.runOK("mkdir -p -- "+shQuote(path), guestDir(path))
}

// DeletePath 删除文件或目录。
func (a *App) DeletePath(path string) error {
	path = cleanGuestPath(path)
	if path == "" || path == workspaceDir {
		return fmt.Errorf("refusing to delete workspace root")
	}
	return a.runOK("rm -rf -- "+shQuote(path), guestDir(path))
}

// RenamePath 重命名文件或目录。
func (a *App) RenamePath(oldPath, newPath string) error {
	oldPath, newPath = cleanGuestPath(oldPath), cleanGuestPath(newPath)
	if oldPath == "" || newPath == "" {
		return fmt.Errorf("paths required")
	}
	return a.runOK("mv -- "+shQuote(oldPath)+" "+shQuote(newPath), guestDir(oldPath))
}

// RunScript 在容器里运行脚本；输出一次性返回给前端。
func (a *App) RunScript(path, cwd string) (ExecResult, error) {
	path = cleanGuestPath(path)
	if path == "" {
		return ExecResult{}, fmt.Errorf("path required")
	}
	var script string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".py":
		script = "/opt/pwn-venv/bin/python " + shQuote(path)
	case ".sh":
		script = "/bin/sh " + shQuote(path)
	case ".c":
		script = "gcc " + shQuote(path) + " -o /tmp/pwnbox-run && /tmp/pwnbox-run"
	default:
		script = shQuote(path)
	}
	script += " 2>&1"
	if c := cleanGuestPath(cwd); c != "" {
		script = "cd " + shQuote(c) + " && " + script
	}
	res, err := a.RunCommand(script, cwd)
	if err == nil {
		a.emitFS("")
	}
	return res, err
}

func (a *App) runOK(script, cwd string) error {
	res, err := a.RunCommand(script, cwd)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s", strings.TrimSpace(res.Stderr))
	}
	a.emitFS("")
	return nil
}

// emitFS 通知前端文件树重载；RAW 静默写入也能立刻出现在侧栏。
func (a *App) emitFS(path string) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "pwnbox:fs", path)
	}
}

// RawControlEnabled 报告当前进程是否已在本机开放 RAW 控制端点。
// 注意只看本进程持有的 server，不探测端口——端口可能被上一次的僵尸实例占用。
func (a *App) RawControlEnabled() bool {
	a.rawMu.Lock()
	defer a.rawMu.Unlock()
	return a.rawServer != nil
}

// OpenRawControl 在当前进程内开放 RAW 控制端点（幂等），不再重启应用。
// 之前的实现会拉起一个带 CREATE_NO_WINDOW 的新实例并 Quit 当前窗口，
// 用户看到的就是「点 RAW 闪退」，而且多次点击会留下多个无窗口僵尸进程抢 9222。
func (a *App) OpenRawControl() error {
	return a.startRawServer()
}

// ToggleRawControl 切换 RAW 控制端点：已开放则关闭，未开放则开启。
// 返回切换后的状态，供前端同步按钮文案。
func (a *App) ToggleRawControl() (bool, error) {
	a.rawMu.Lock()
	on := a.rawServer != nil
	a.rawMu.Unlock()
	if on {
		a.stopRawServer()
		return false, nil
	}
	if err := a.startRawServer(); err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) startRawServer() error {
	a.rawMu.Lock()
	if a.rawServer != nil {
		a.rawMu.Unlock()
		return nil
	}
	a.rawMu.Unlock()
	mux := http.NewServeMux()
	// RAW 端点地址同样改为可解析（默认仍是 127.0.0.1:9222），避免多实例抢同一个端口。
	rawAddr := rawAddress()
	mux.HandleFunc("/raw/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		mode := a.AITakeoverMode()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "endpoint": "http://" + rawAddr + "/raw", "mode": "raw",
			"ai_mode": mode, "ai_policy": aiPolicy(mode),
			"actions": []string{"click", "type", "key", "terminal-write", "new-terminal",
				"open-file", "run-file", "upload", "screen", "exec-visible"},
		})
	})
	mux.HandleFunc("/raw/result", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var res struct {
			RequestID string `json:"request_id"`
			OK        bool   `json:"ok"`
			Detail    string `json:"detail"`
			Output    string `json:"output"`
		}
		if err := json.NewDecoder(r.Body).Decode(&res); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.rawWaitMu.Lock()
		ch := a.rawWait[res.RequestID]
		a.rawWaitMu.Unlock()
		if ch != nil {
			select {
			case ch <- rawResult{OK: res.OK, Detail: res.Detail, Output: res.Output}:
			default:
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("/raw", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		var cmd rawCommand
		if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if cmd.Action == "" {
			http.Error(w, "action required", http.StatusBadRequest)
			return
		}
		// visible 模式是硬约束：不允许绕过界面终端静默执行。
		if mode := a.AITakeoverMode(); mode == "visible" {
			if cmd.Action == "run-file" {
				http.Error(w, "visible 模式禁止 run-file：请用 exec-visible 在界面终端运行", http.StatusForbidden)
				return
			}
			if cmd.Action == "eval" && rawEvalWrites(cmd.Code) {
				http.Error(w, "visible 模式禁止 eval 写操作：请用 type/exec-visible", http.StatusForbidden)
				return
			}
		}
		a.appendRawLog(cmd)
		runtime.EventsEmit(a.ctx, "pwnbox:raw", map[string]string{
			"action": cmd.Action, "selector": cmd.Selector, "text": cmd.Text,
			"code": cmd.Code, "key": cmd.Key, "session": cmd.Session,
			"path": cmd.Path, "cwd": cmd.Cwd, "request_id": cmd.RequestID,
		})
		if cmd.RequestID == "" || cmd.WaitMS <= 0 {
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			return
		}
		ch := make(chan rawResult, 1)
		a.rawWaitMu.Lock()
		a.rawWait[cmd.RequestID] = ch
		a.rawWaitMu.Unlock()
		defer func() {
			a.rawWaitMu.Lock()
			delete(a.rawWait, cmd.RequestID)
			a.rawWaitMu.Unlock()
		}()
		wait := time.Duration(cmd.WaitMS) * time.Millisecond
		if wait > 120*time.Second {
			wait = 120 * time.Second
		}
		select {
		case res := <-ch:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": res})
		case <-time.After(wait):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "timeout": true})
		}
	})

	// 同步绑定端口：失败立刻返回给前端（旧实现在 goroutine 里 ListenAndServe，
	// 端口被占用时前端毫无感知，只看到「闪退」）。
	ln, err := net.Listen("tcp", rawAddr)
	if err != nil {
		return fmt.Errorf("RAW 端点 %s 绑定失败（可能残留旧实例）：%w", rawAddr, err)
	}
	srv := &http.Server{Handler: mux}
	a.rawMu.Lock()
	a.rawServer = srv
	a.rawMu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			runtime.EventsEmit(a.ctx, "pwnbox:raw-error", err.Error())
		}
	}()
	return nil
}

// rawEvalWrites 判断 eval 代码是否在调用会改变沙箱状态的绑定。
// visible 模式下这些调用必须改走界面终端（type / exec-visible）。
func rawEvalWrites(code string) bool {
	for _, k := range []string{
		"RunCommand", "RunScript", "UploadFile", "WriteTextFile",
		"CreateFile", "CreateDirectory", "DeletePath", "RenamePath",
		"SetAITakeoverMode", "DestroySandbox", "ResetSandbox",
	} {
		if strings.Contains(code, k) {
			return true
		}
	}
	return false
}

// rawLogPath 是 RAW 操作日志位置，跟随数据目录；daemon.log 也在同一 run/ 下。
func rawLogPath() string {
	return filepath.Join(currentDataDir(), "run", "pwnbox-raw.log")
}

const rawLogMaxBytes = 2 << 20 // 单文件上限 2 MiB，超出后保留后半段滚动

// appendRawLog 把每条 RAW 指令落盘。格式：时间 | action | 参数摘要。
// eval 的 JS / type 的文本截断到 120 字符，避免单条撑爆日志。
func (a *App) appendRawLog(cmd rawCommand) error {
	var b strings.Builder
	b.WriteString(time.Now().Format("2006-01-02 15:04:05"))
	b.WriteString(" | ")
	b.WriteString(cmd.Action)
	detail := cmd.Selector
	if detail == "" {
		detail = cmd.Path
	}
	if detail == "" {
		detail = cmd.Key
	}
	if detail == "" {
		detail = cmd.Session
	}
	if detail == "" && cmd.Text != "" {
		t := cmd.Text
		if len(t) > 120 {
			t = t[:120] + "…"
		}
		detail = "text=" + t
	}
	if detail == "" && cmd.Code != "" {
		c := cmd.Code
		if len(c) > 120 {
			c = c[:120] + "…"
		}
		detail = "code=" + c
	}
	if detail != "" {
		b.WriteString(" | " + detail)
	}
	b.WriteByte('\n')
	line := b.String()

	a.rawLogMu.Lock()
	defer a.rawLogMu.Unlock()
	path := rawLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(path); err == nil && st.Size()+int64(len(line)) > rawLogMaxBytes {
		data, _ := os.ReadFile(path)
		cut := len(data) / 2
		if cut < len(data) && data[cut] != '\n' {
			if i := bytes.IndexByte(data[cut:], '\n'); i >= 0 {
				cut += i + 1
			}
		}
		_ = os.WriteFile(path, data[cut:], 0o600)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line)
	return err
}

// RawLogPath 返回 RAW 操作日志文件路径。
func (a *App) RawLogPath() string { return rawLogPath() }

// ReadRawLog 返回 RAW 操作日志全文（设置页预览用）。
func (a *App) ReadRawLog() (string, error) {
	a.rawLogMu.Lock()
	defer a.rawLogMu.Unlock()
	data, err := os.ReadFile(rawLogPath())
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(data), err
}

// ClearRawLog 清空 RAW 操作日志。
func (a *App) ClearRawLog() error {
	a.rawLogMu.Lock()
	defer a.rawLogMu.Unlock()
	_ = os.WriteFile(rawLogPath(), nil, 0o600)
	return nil
}

// OpenRawLog 用系统默认程序打开 RAW 日志（找不到文件时先建一个空的）。
func (a *App) OpenRawLog() error {
	path := rawLogPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = f.Close()
	return openPathWithDefaultApp(path)
}

func (a *App) stopRawServer() {
	a.rawMu.Lock()
	srv := a.rawServer
	a.rawServer = nil
	a.rawMu.Unlock()
	if srv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

func (a *App) pumpTerminal(sess *termSession, r io.Reader) {
	defer func() {
		_ = sess.conn.Close()
		a.mu.Lock()
		if a.sessions[sess.id] == sess {
			delete(a.sessions, sess.id)
		}
		a.mu.Unlock()
		close(sess.done)
		runtime.EventsEmit(a.ctx, "pwnbox:terminal-closed", map[string]string{
			"session": sess.id, "nonce": sess.nonce,
		})
	}()
	for {
		frameType, payload, err := readFrame(r)
		if err != nil {
			runtime.EventsEmit(a.ctx, "pwnbox:terminal-error", map[string]string{
				"session": sess.id, "nonce": sess.nonce, "data": err.Error(),
			})
			return
		}
		kind := map[byte]string{
			frameStdout: "stdout", frameStderr: "stderr", frameExit: "exit", frameError: "error",
		}[frameType]
		if kind == "" {
			continue
		}
		runtime.EventsEmit(a.ctx, "pwnbox:terminal", map[string]string{
			"session": sess.id, "nonce": sess.nonce, "type": kind, "data": string(payload),
		})
		if frameType == frameExit || frameType == frameError {
			return
		}
	}
}

func (a *App) ensureDaemon() error {
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()
	return a.ensureDaemonLocked()
}

func (a *App) ensureDaemonLocked() error {
	return a.ensureDaemonAtLocked(currentDataDir(), daemonAddress())
}

func (a *App) ensureDaemonAtLocked(home, addr string) error {
	// 组件安装期间不许自动拉起本地服务：刚停掉又被健康检查拉回来，文件依旧被占用。
	if sandboxHeld.Load() {
		return errors.New("本地服务正在更新组件，请稍候")
	}
	home = strings.TrimSpace(home)
	addr = strings.TrimSpace(addr)
	if home == "" || addr == "" {
		return errors.New("daemon home 或地址为空")
	}
	current := samePath(home, currentDataDir())
	// 刚确认过 daemon 健康就不再重复探测：health 含 WHPX 探针，频繁调用本身就是卡顿源。
	if current && a.daemonReadyRecently() {
		return nil
	}
	token, err := readAdminTokenAt(home)
	if err == nil && daemonHealthyAtHome(addr, token, home) {
		if current {
			a.markDaemonReady()
		}
		return nil
	}
	// 端口上若是另一个 PWNBOX_HOME 的实例，直接连过去只会串台；这里先问清占用者是谁。
	if owner := daemonHomeAt(addr); owner != "" && !samePath(owner, home) {
		if free := pickFreeDaemonAddr(); free != "" {
			addr = free
			persistDaemonAddrAt(home, addr)
		}
	} else if owner == "" && daemonAddrInUseAt(addr) {
		// 端口被非 pwnbox 程序占用时直接切换端口，避免在此等待超时。
		if free := pickFreeDaemonAddr(); free != "" {
			addr = free
			persistDaemonAddrAt(home, addr)
		}
	}
	if err := startDaemonProcessAtHome(home, addr); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if token, err := readAdminTokenAt(home); err == nil && daemonHealthyAtHome(addr, token, home) {
			if current {
				a.markDaemonReady()
			}
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become ready at %s", addr)
}

func shutdownDaemon(token string) {
	shutdownDaemonAt(daemonAddress(), token)
}

func shutdownDaemonAt(addr, token string) {
	if strings.TrimSpace(addr) == "" {
		return
	}
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/shutdown", nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 5 * time.Second}
	if resp, err := client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func daemonHealthy(token string) bool {
	return daemonHealthyAt(daemonAddress(), token)
}

func daemonHealthyAt(addr, token string) bool {
	return daemonHealthyAtHome(addr, token, currentDataDir())
}

func daemonHealthyAtHome(addr, token, home string) bool {
	if strings.TrimSpace(addr) == "" || strings.TrimSpace(home) == "" {
		return false
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/health", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	// 健康检查里含 WHPX 探针等重活，2s 容易误判超时 → 误以为 daemon 挂了 → 反复拉起并轮询，
	// 表现为列目录/切镜像要等十几秒。放宽到 8s，并由 ensureDaemon 侧做成功缓存。
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK {
		return false
	}
	var health struct {
		Home   string `json:"home"`
		Socket string `json:"socket"`
	}
	if json.Unmarshal(data, &health) != nil {
		return false
	}
	owner := strings.TrimSpace(health.Home)
	if owner == "" && strings.TrimSpace(health.Socket) != "" {
		owner = filepath.Dir(filepath.Dir(strings.TrimSpace(health.Socket)))
	}
	return owner != "" && samePath(owner, home)
}

func startDaemonProcess() error {
	return startDaemonProcessAt(daemonAddress())
}

// startDaemonProcessAt 用指定的监听地址拉起当前 home 的 daemon。
func startDaemonProcessAt(addr string) error {
	return startDaemonProcessAtHome(currentDataDir(), addr)
}

func startDaemonProcessAtHome(home, addr string) error {
	path, err := runtimePath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "daemon", "start")
	cmd.Env = runtimeEnvFor(map[string]string{"PWNBOX_HOME": home, "PWNBOX_ADDR": addr})
	cmd.SysProcAttr = procAttrs(true)
	// daemon start 自身会 daemonize 并立即返回 0，因此这里可以安全等待其结束以拿到失败原因。
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("start daemon 超时：%w", ctx.Err())
	}
	if err != nil && !strings.Contains(string(out), "already running") {
		return fmt.Errorf("start daemon: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runtimePath() (string, error) {
	if p := strings.TrimSpace(os.Getenv("PWNBOX_RUNTIME")); p != "" {
		if isExecutableFile(p) {
			return filepath.Clean(p), nil
		}
		return "", fmt.Errorf("PWNBOX_RUNTIME 指向的运行时不存在或不可执行：%s", p)
	}
	settings := loadSettings()
	// settings.runtimePath 是用户级覆盖（自定义安装位置/多版本共存时用），优先级仅次于环境变量。
	if p := strings.TrimSpace(settings.RuntimePath); p != "" {
		if isExecutableFile(p) {
			return filepath.Clean(p), nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	// 同级（分发包形态）优先；在线安装已写入目标 InstallDir 时，当前进程尚未重启
	// 也要能立即找到新目录里的 runtime。随后再向上找开发态目录。
	candidates := []string{}
	if appBundlePath() == "" && strings.TrimSpace(settings.InstallDir) != "" {
		candidates = append(candidates, filepath.Join(settings.InstallDir, runtimeFileName()))
	}
	candidates = append(candidates, filepath.Join(dir, runtimeFileName()))
	for up := 1; up <= 4; up++ {
		prefix := dir
		for i := 0; i < up; i++ {
			prefix = filepath.Join(prefix, "..")
		}
		candidates = append(candidates,
			filepath.Join(prefix, "runtime", runtimeFileName()),
			filepath.Join(prefix, runtimeFileName()),
		)
	}
	for _, p := range candidates {
		if isExecutableFile(p) {
			return filepath.Clean(p), nil
		}
	}
	return "", fmt.Errorf("未找到运行时组件，请确认它与主程序在同一目录，或设置 PWNBOX_RUNTIME")
}

func readAdminToken() (string, error) {
	return readAdminTokenAt(currentDataDir())
}

func readAdminTokenAt(home string) (string, error) {
	path := filepath.Join(home, "run", "admin.token")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("empty daemon token")
	}
	return token, nil
}

// dataDirName 是安装位置下的数据子目录名：数据始终跟着安装位置走，为 <安装位置>\data。
const dataDirName = "data"

// pwnboxHomeDir 是应用在用户目录下的根：<用户目录>\.helloctf。
func pwnboxHomeDir() string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".helloctf")
	}
	return ""
}

// defaultInstallDir 是默认安装位置：<用户目录>\.helloctf\pwnbox。
// 程序自己装自己也是装到这里，而不是装进「下载目录」或单文件包解压出来的临时目录。
// macOS 的 .app 形态例外：安装位置就是 .app 所在目录（通常是 /Applications）。
func defaultInstallDir() string {
	if bundle := appBundlePath(); bundle != "" {
		return filepath.Dir(bundle)
	}
	if base := pwnboxHomeDir(); base != "" {
		return filepath.Join(base, "pwnbox")
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "pwnbox")
	}
	return filepath.Join(os.TempDir(), "pwnbox")
}

// defaultDataDir 是默认数据目录。macOS .app 包内和 /Applications 都不适合作为
// 可变数据目录，因此 bundle 形态固定使用 ~/Library/Application Support/pwnbox/data。
func defaultDataDir() string {
	if exe, err := os.Executable(); err == nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			if dir, ok := appSupportDataDirFor(goruntime.GOOS, exe, home); ok {
				return dir
			}
		}
	}
	return filepath.Join(defaultInstallDir(), dataDirName)
}

// derivedDataDir 是向导里「只选一次安装位置」时的跟随规则：数据恒为 <安装位置>\data。
func derivedDataDir(installDir string) string {
	installDir = strings.TrimSpace(installDir)
	if installDir == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(installDir), dataDirName)
}

// PortableDataDir 返回默认数据目录（全新安装时使用）。
//
// Windows/绿色版：exe 同目录下的 data，拷走即用。
// macOS 的应用包内不能写（会破坏签名，也不随应用更新保留），
// 所以 .app 形态固定落到 ~/Library/Application Support/pwnbox/data。
func PortableDataDir() string {
	if exe, err := os.Executable(); err == nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			if dir, ok := appSupportDataDirFor(goruntime.GOOS, exe, home); ok {
				return dir
			}
		}
		return filepath.Join(filepath.Dir(exe), dataDirName)
	}
	return filepath.Join(os.TempDir(), "pwnbox-data")
}

// legacyDataDir 是 v0.1.2 及更早版本用过的数据目录（~/.helloctf 本身），
// 只用于读旧偏好文件，不再写入。
func legacyDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	return filepath.Join(home, ".helloctf")
}

// currentDataDir 决定 runtime 的 PWNBOX_HOME：
//
//	显式配置 / Windows 注册表 fallback > exe 同级 data\（便携包已铺好）> <默认安装位置>\data
func currentDataDir() string {
	if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
		return filepath.Clean(s.DataDir)
	}
	if dir := PortableDataDir(); dataDirLooksPrepared(dir) {
		return dir
	}
	return filepath.Clean(defaultDataDir())
}

// dataDirLooksPrepared 判断候选目录是否已经是 setup 脚本铺好的运行时环境。
// 有 initramfs 或 daemon token 任一即视为"已铺好"，避免把用户目录里的半成品误判。
func dataDirLooksPrepared(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "initramfs")); err == nil && st.IsDir() {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, "run", "admin.token")); err == nil {
		return true
	}
	return false
}

// ---------- 安装：环境自检 + 首次运行向导 ----------

// EnvStatus 是首次运行向导要显示的四项关键依赖状态。
type EnvStatus struct {
	RuntimeOK   bool   `json:"runtime_ok"`
	RuntimePath string `json:"runtime_path"`
	// RuntimeNote 说明「找到的运行时和清单不是同一份构建」这类非阻塞信息，
	// 避免首页只写「已找到」而组件页同时报不一致。
	RuntimeNote string `json:"runtime_note"`
	QemuOK      bool   `json:"qemu_ok"`
	QemuPath    string `json:"qemu_path"`
	AssetsOK    bool   `json:"assets_ok"`
	AssetsNote  string `json:"assets_note"`
	ImageOK     bool   `json:"image_ok"`
	ImageTag    string `json:"image_tag"`
	DataDir     string `json:"data_dir"`
	// DefaultDataDir 是「没做任何自定义时的数据目录」；Windows/Linux 跟随默认安装位置，
	// macOS .app 使用 ~/Library/Application Support/pwnbox/data。前端不自行猜 home 路径。
	DefaultDataDir string `json:"default_data_dir"`
	InstallDir     string `json:"install_dir"`
	// PayloadOK 表示 canonical payload 根目录带着可释放的 qemu/ 与 assets/，或存在 SFX 内嵌 payload。
	PayloadOK  bool   `json:"payload_ok"`
	PayloadDir string `json:"payload_dir"`
	// BundleImage 是随包携带的镜像 tar 路径（分发包里的 assets/*.oci.tar）。
	// 非空时向导第一步就能"用内置镜像"，不用让学员去文件对话框里翻目录。
	BundleImage string `json:"bundle_image"`
	// Ready 四项全绿时才算"装好了"。
	Ready bool `json:"ready"`
}

// EnvStatus 探测当前环境，供向导与设置页使用。全部是只读操作。
//
// 关键约定：这里**不允许**出现写死的版本号/文件名。
// 之前 initramfs-6.12-lts-amd64.img、ubuntu24.json、C:\Program Files\qemu 都写死过，
// 结果是内核升级、镜像换 tag、或系统装在 D 盘之后，自检永远飘红。
// 现在统一由 kernelTagIn / initramfsPathIn / imageManifestPathIn 动态解析。
func (a *App) EnvStatus() EnvStatus {
	st := EnvStatus{DataDir: currentDataDir(), DefaultDataDir: defaultDataDir()}
	exe, _ := os.Executable()
	payloadDir := bundledPayloadRootFor(goruntime.GOOS, exe)
	if exe != "" {
		st.PayloadDir = payloadDir
		// 默认安装位置是 ~/.helloctf\pwnbox；settings 或 Windows 注册表已经
		// 解析出有效安装位置时显示该环境，即使当前运行的是别处的瘦 exe。
		st.InstallDir = defaultInstallDir()
		if s := loadSettings(); strings.TrimSpace(s.InstallDir) != "" {
			st.InstallDir = filepath.Clean(s.InstallDir)
		}
	}

	if p, err := runtimePath(); err == nil {
		st.RuntimeOK = true
		st.RuntimePath = p
		st.RuntimeNote = runtimeDiffNote(p)
	}

	// QEMU：与 runtime 侧完全一致的搜索顺序（pkg/paths），不再另写一套候选。
	if p := findQEMUBinary(exe); p != "" {
		st.QemuOK = true
		st.QemuPath = p
	}

	// 启动资产：桌面端固定请求 amd64 客户机，不能把仅有 arm64 的资产误判为就绪。
	if note := assetProblemForArch(st.DataDir, desktopVMArch); note != "" {
		st.AssetsNote = note
	} else {
		st.AssetsOK = true
		st.AssetsNote = "initramfs 与内核就绪（" + kernelTagIn(st.DataDir) + "）"
	}

	// 可释放的 payload：macOS .app 位于 Contents/Resources/payload，Windows/Linux 位于 exe 同级。
	if exe != "" {
		st.PayloadOK = hasBundledPayloadAt(payloadDir) || hasEmbeddedPayload()
		st.BundleImage = bundledImagePath(payloadDir)
	}

	// 镜像：先看磁盘上的 manifest，不依赖 daemon 是否在跑。
	// 否则首次启动（daemon 尚未起来）会把"镜像已导入"误判成"没有镜像"，
	// 每次开应用都弹一次导入向导。
	if p := imageManifestPathIn(st.DataDir); p != "" {
		st.ImageOK = true
		st.ImageTag = containerImg
	}
	// 磁盘上没有 manifest 时，再问一次在跑的 daemon（覆盖非标准 tag 的情况）
	if !st.ImageOK {
		if token, err := readAdminToken(); err == nil && daemonHealthy(token) {
			if body, err := a.doJSON(http.MethodGet, "/v1/images", nil, 6*time.Second); err == nil {
				var raw []struct {
					Name string `json:"name"`
					Tag  string `json:"tag"`
				}
				if json.Unmarshal(body, &raw) == nil {
					for _, im := range raw {
						if strings.Contains(im.Name, "pwnbox/pwn") || strings.Contains(im.Tag, "ubuntu24") {
							st.ImageOK = true
							st.ImageTag = strings.TrimPrefix(im.Name+":"+im.Tag, ":")
							break
						}
					}
				}
			}
		}
	}

	if !st.ImageOK {
		st.ImageTag = containerImg
	}

	// 单文件安装包：运行时与 QEMU 还在 payload 里，安装后才会落到目标目录，
	// 自检时按"随安装包提供"处理，否则向导第一步永远是红的。
	if (!st.RuntimeOK || !st.QemuOK) && st.PayloadOK && hasEmbeddedPayload() {
		if !st.RuntimeOK {
			st.RuntimeOK = true
			st.RuntimePath = "（随安装包提供）"
		}
		if !st.QemuOK {
			st.QemuOK = true
			st.QemuPath = "（随安装包提供）"
		}
	}

	st.Ready = st.RuntimeOK && st.QemuOK && st.AssetsOK && st.ImageOK
	return st
}

// PickFolder 通用目录选择（安装位置 / 数据目录共用）。
// existingDir 把可能尚不存在的路径上溯到最近存在的父目录。
// Wails/Windows 的目录对话框会先 os.Stat 初始目录，不存在就直接返回错误、
// 对话框根本不弹出（表现为"点选择没反应"）。首次安装时的 <安装位置>\data 正属此列。
func existingDir(dir string) string {
	dir = strings.TrimSpace(dir)
	for dir != "" {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir { // 已到盘符根
			break
		}
		dir = parent
	}
	return ""
}

// PickFolder 弹出目录选择框，def 只作为初始位置（允许尚不存在）。
func (a *App) PickFolder(title, def string) (string, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title:                title,
		DefaultDirectory:     existingDir(def),
		CanCreateDirectories: true,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(dir), nil
}

func installProgressDone(total, done int64, hasImage bool, phase string) int64 {
	if !hasImage || phase == "done" || total <= 0 {
		return done
	}
	limit := total * 9 / 10
	if done > limit {
		return limit
	}
	return done
}

var macOpenCombinedOutput = func(cmd *exec.Cmd) ([]byte, error) {
	return cmd.CombinedOutput()
}

// startInstalledApp 启动安装后的新实例。macOS 必须等 open 返回并检查状态，
// 这样 open 失败时旧进程仍可继续运行；裸程序保持异步 Start。
func combinedOutputAndCancel(ctx context.Context, cancel context.CancelFunc, cmd *exec.Cmd) ([]byte, error, error) {
	out, runErr := cmd.CombinedOutput()
	contextErr := ctx.Err()
	cancel()
	return out, runErr, contextErr
}

func startInstalledApp(bundle, destSelf, launchExe, installDir string, pid int) error {
	if bundle != "" {
		cmd := exec.Command("/usr/bin/open", "-n", destSelf, "--args", fmt.Sprintf("--after-update=%d", pid))
		cmd.Dir = installDir
		out, err := macOpenCombinedOutput(cmd)
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				return fmt.Errorf("macOS open 失败: %w: %s", err, msg)
			}
			return fmt.Errorf("macOS open 失败: %w", err)
		}
		return nil
	}
	cmd := exec.Command(launchExe, fmt.Sprintf("--after-update=%d", pid))
	cmd.Dir = installDir
	cmd.SysProcAttr = procAttrs(false)
	return cmd.Start()
}

func installerAppSourceFor(goos, bundle, currentExe, srcDir string) (string, error) {
	if strings.TrimSpace(bundle) != "" {
		return filepath.Clean(bundle), nil
	}
	if normalizeGOOS(goos) == "windows" {
		source := filepath.Join(srcDir, appExeNameFor(goos))
		if !isExecutableFileFor(goos, source) {
			return "", fmt.Errorf("安装包内缺少瘦 %s", appExeNameFor(goos))
		}
		return source, nil
	}
	return filepath.Clean(currentExe), nil
}

func installerNeedsRestart(goos, currentExe, destSelf, source string) bool {
	if normalizeGOOS(goos) == "windows" && samePathFor(goos, currentExe, destSelf) && hasEmbeddedPayloadMarkerAt(destSelf) {
		return true
	}
	return !samePathFor(goos, source, destSelf)
}

func installerDocumentNamesFor(goos string) []string {
	if normalizeGOOS(goos) == "windows" {
		return []string{"LICENSE", "NOTICE"}
	}
	return nil
}

// InstallTo 把完整分发包中的运行文件与启动资产释放到目标目录，
// 并在目标 daemon 就绪后校验、导入包内 OCI 镜像（旧 payload 没有镜像时跳过）。
func (a *App) InstallTo(installDir, dataDir string) (err error) {
	defer func() { err = componentInstallBusyError(err) }()
	installDir = strings.TrimSpace(installDir)
	dataDir = strings.TrimSpace(dataDir)
	if installDir == "" || dataDir == "" {
		return fmt.Errorf("安装位置与数据目录都必须填写")
	}
	recoveryHome := currentDataDir()
	recoveryAddr := daemonAddress()
	return a.withSandboxLifecycleControl("install", componentInstallNeedsSandboxStop(), recoveryHome, recoveryAddr, func(control *sandboxLifecycleControl) error {
		return a.installToWithLifecycle(installDir, dataDir, control)
	})
}

func (a *App) installTo(installDir, dataDir string) error {
	return a.installToWithLifecycle(installDir, dataDir, nil)
}

func (a *App) installToWithLifecycle(installDir, dataDir string, control *sandboxLifecycleControl) (err error) {
	installDir = strings.TrimSpace(installDir)
	dataDir = strings.TrimSpace(dataDir)
	if installDir == "" || dataDir == "" {
		return fmt.Errorf("安装位置与数据目录都必须填写")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// 选目录阶段就拦掉「带逗号 / 不可写 / 空间不够」——这些装到最后一步才炸，最难解释。
	if err := validateSetupPaths(installDir, dataDir); err != nil {
		return err
	}
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return fmt.Errorf("创建安装目录失败: %w", err)
	}
	for _, sub := range []string{"initramfs", "kernels", "images", "run"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o755); err != nil {
			return fmt.Errorf("创建数据目录失败: %w", err)
		}
	}

	// payload 源：macOS 用 Contents/Resources/payload，Windows/Linux 用 exe 同级；单文件包先展开到临时目录。
	srcDir, tempPayload, err := payloadRoot(func(done, total int64) {
		runtime.EventsEmit(a.ctx, "pwnbox:install", map[string]any{
			"phase": "unpack", "done": done, "total": total,
		})
	})
	if err != nil {
		return err
	}
	if tempPayload {
		defer func() { _ = os.RemoveAll(srcDir) }()
	}

	// 统计“实际会复制”的字节数：原地安装时 runtime/qemu 不复制就不计入；
	// assets 里的镜像 tar 由 daemon 直接读取，也不计入文件释放进度。
	// 注意分母与分子必须用同一份清单：之前 runtime 计进了 total 却没累加进 done，
	// 进度条永远到不了 100%，最后会停在 90% 让人以为卡死。
	assetsSrc := filepath.Join(srcDir, "assets")
	hasBundledImage := bundledImagePath(srcDir) != ""
	// 资产清单按「已知名 -> 通配兜底」解析：内核升版本后不必再回来改这里。
	setupAssets := setupAssetFiles(assetsSrc)
	if len(setupAssets) == 0 {
		return fmt.Errorf("安装包里缺少启动资产（assets 目录下没有 initramfs/vmlinuz）")
	}
	bundle := appBundlePath()
	selfSrc, err := installerAppSourceFor(goruntime.GOOS, bundle, exe, srcDir)
	if err != nil {
		return err
	}
	destSelf := filepath.Join(installDir, appExeName())
	launchExe := destSelf
	runtimeSrc := filepath.Join(srcDir, runtimeFileName())
	runtimeDst := filepath.Join(installDir, runtimeFileName())
	qemuSrc := filepath.Join(srcDir, "qemu")
	// 组件清单把 QEMU 归为 data 组件；full installer 必须写入同一 canonical 根，
	// 否则在线升级 data/qemu 后 runtime 仍会优先使用旧的 install/qemu。
	qemuDst := fullInstallerQEMUDestination(dataDir, false, "")
	copyRuntime := !samePath(runtimeSrc, runtimeDst)
	copyQemu := !samePath(qemuSrc, qemuDst)
	if bundle != "" {
		destSelf = filepath.Join(installDir, filepath.Base(bundle))
		launchExe = filepath.Join(destSelf, "Contents", "MacOS", appExeName())
		runtimeDst = filepath.Join(destSelf, "Contents", "MacOS", runtimeFileName())
		qemuDst = fullInstallerQEMUDestination(dataDir, true, destSelf)
		// runtime 与 QEMU 已包含在整包内，随 bundle 一起复制，避免破坏签名结构。
		copyRuntime = false
		copyQemu = false
	}
	needRestart := installerNeedsRestart(goruntime.GOOS, exe, destSelf, selfSrc)
	documents := make([]string, 0, 2)
	for _, name := range installerDocumentNamesFor(goruntime.GOOS) {
		source := filepath.Join(srcDir, name)
		if fileSize(source) <= 0 {
			return fmt.Errorf("安装包内缺少 %s", name)
		}
		if !samePath(source, filepath.Join(installDir, name)) {
			documents = append(documents, source)
		}
	}
	total := int64(0)
	if copyRuntime {
		total += fileSize(runtimeSrc)
	}
	if copyQemu {
		total += dirSize(qemuSrc)
	}
	for _, f := range setupAssets {
		total += fileSize(filepath.Join(assetsSrc, f))
	}
	for _, document := range documents {
		total += fileSize(document)
	}
	if needRestart {
		if bundle != "" {
			total += dirSize(bundle)
		} else {
			total += fileSize(selfSrc)
		}
	}
	if total <= 0 {
		total = 1
	}
	emit := func(phase string, done int64) {
		reportedDone := installProgressDone(total, done, hasBundledImage, phase)
		runtime.EventsEmit(a.ctx, "pwnbox:install", map[string]any{
			"phase": phase, "done": reportedDone, "total": total,
		})
	}
	var done int64
	emit("start", 0)

	installTx := &pathTransaction{}
	installCommitted := false
	previousImage := a.CurrentImage()
	targetHome := filepath.Clean(dataDir)
	targetAddr := daemonAddressForHome(targetHome)
	targetWasRunning := sandboxHomeProcessesRunning(targetHome, targetAddr)
	targetManaged := true
	defer func() {
		if installCommitted {
			return
		}
		a.mu.Lock()
		a.image = previousImage
		a.mu.Unlock()
		var cleanupErr error
		if targetManaged {
			cleanupErr = stopSandboxProcessesAt(targetHome, targetAddr)
		}
		if restoreErr := installTx.rollback(); restoreErr != nil {
			if cleanupErr != nil {
				cleanupErr = fmt.Errorf("%v；回滚失败：%w", cleanupErr, restoreErr)
			} else {
				cleanupErr = fmt.Errorf("回滚失败：%w", restoreErr)
			}
		}
		if targetWasRunning && (control == nil || !samePath(targetHome, control.recoveryHome)) {
			targetRestoreErr := func() (restoreErr error) {
				holdState := sandboxHeld.Load()
				sandboxHeld.Store(false)
				defer func() {
					sandboxHeld.Store(holdState)
					if panicValue := recover(); panicValue != nil {
						restoreErr = fmt.Errorf("恢复 target daemon panic: %v", panicValue)
					}
				}()
				return ensureDaemonAtAfterInstall(a, targetHome, targetAddr)
			}()
			if targetRestoreErr != nil {
				if cleanupErr != nil {
					cleanupErr = fmt.Errorf("%v；恢复 target daemon 失败：%w", cleanupErr, targetRestoreErr)
				} else {
					cleanupErr = fmt.Errorf("恢复 target daemon 失败：%w", targetRestoreErr)
				}
			}
		}
		if cleanupErr != nil {
			if err == nil {
				err = cleanupErr
			} else {
				err = fmt.Errorf("%v；%w", err, cleanupErr)
			}
		}
	}()
	if sandboxHomeProcessesRunning(targetHome, targetAddr) {
		if err := stopSandboxProcessesAt(targetHome, targetAddr); err != nil {
			return fmt.Errorf("停止目标数据目录的 daemon/QEMU 失败：%w", err)
		}
	}

	// 1) 运行时与前端可执行文件
	if copyRuntime {
		if err := ensureResolvedPathWithin(installDir, runtimeDst); err != nil {
			return fmt.Errorf("runtime 目标路径无效: %w", err)
		}
		if err := installTx.backupPath(runtimeDst); err != nil {
			return fmt.Errorf("备份旧 runtime 失败: %w", err)
		}
		if err := copyFileProgress(runtimeSrc, runtimeDst, "runtime", &done, emit); err != nil {
			return fmt.Errorf("释放 runtime 失败: %w", err)
		}
	}
	emit("runtime", done)

	// 2) QEMU（包内便携版）：system provider 的宽搜索不能代替包内组件完整性。
	if _, ok := bundledQEMUFilesIn(
		bundledQEMUDirsFor(srcDir, goruntime.GOOS, goruntime.GOARCH), nil, goruntime.GOOS,
	); !ok {
		return fmt.Errorf("安装包内的 QEMU 不完整：需要 qemu-system-x86_64、qemu-img 与 x86 BIOS")
	}
	if copyQemu {
		if err := ensureResolvedPathWithin(dataDir, qemuDst); err != nil {
			return fmt.Errorf("QEMU 目标路径无效: %w", err)
		}
		if err := installTx.backupPath(qemuDst); err != nil {
			return fmt.Errorf("备份旧 QEMU 失败: %w", err)
		}
		if err := copyTreeProgress(qemuSrc, qemuDst, "qemu", &done, emit); err != nil {
			return fmt.Errorf("释放 QEMU 失败: %w", err)
		}
	}
	emit("qemu", done)

	// 3) 启动资产 → 数据目录（走分块进度，45MB 的 initramfs 不再是一刀切的空转）
	//    initramfs-* 落 initramfs/，vmlinuz-* 落 kernels/，路由由文件名前缀决定而非硬编码清单。
	for _, f := range setupAssets {
		sub := "kernels"
		if strings.HasPrefix(f, "initramfs-") {
			sub = "initramfs"
		}
		destination := filepath.Join(dataDir, sub, f)
		if err := installTx.backupPath(destination); err != nil {
			return fmt.Errorf("备份 %s 失败: %w", f, err)
		}
		if err := copyFileProgress(filepath.Join(assetsSrc, f), destination, "assets", &done, emit); err != nil {
			return fmt.Errorf("释放 %s 失败: %w", f, err)
		}
	}
	emit("assets", done)
	// kernels/current 由实际释放的 vmlinuz 文件名推导，避免「装了 6.18 却仍指向 6.12」
	if tag := kernelTagFromAssets(setupAssets); tag != "" {
		currentKernel := filepath.Join(dataDir, "kernels", "current")
		if err := installTx.backupPath(currentKernel); err != nil {
			return fmt.Errorf("备份 kernels/current 失败: %w", err)
		}
		if err := os.WriteFile(currentKernel, []byte(tag), 0o644); err != nil {
			return err
		}
	}

	// 4) daemon 配置（不存在才写，不覆盖已有的）
	cfgPath := filepath.Join(dataDir, "config.json")
	if _, statErr := os.Stat(cfgPath); statErr != nil {
		if !os.IsNotExist(statErr) {
			return statErr
		}
		if err := installTx.backupPath(cfgPath); err != nil {
			return fmt.Errorf("备份 config.json 失败: %w", err)
		}
		cfg := defaultRuntimeConfig
		if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
			return err
		}
	}

	// 5) 记住数据目录：只更新目标安装目录的两个字段。读取、备份、写入
	//    都在同一把 settingsMu 下完成，保留代理/高级设置并支持事务回滚。
	if err := updateSettingsInWithBackup(installDir, installTx, func(next *appSettings) error {
		next.InstallDir = filepath.Clean(installDir)
		next.DataDir = filepath.Clean(dataDir)
		return nil
	}); err != nil {
		return fmt.Errorf("写入设置失败: %w", err)
	}
	// 6) 若安装到别处，复制 payload 内的瘦程序或完整 .app，下次从新位置启动。
	if needRestart {
		if err := installTx.backupPath(destSelf); err != nil {
			return fmt.Errorf("备份目标程序失败: %w", err)
		}
		if bundle != "" {
			if err := copyTreeProgress(bundle, destSelf, "exe", &done, emit); err != nil {
				return fmt.Errorf("释放 %s 失败: %w", filepath.Base(bundle), err)
			}
		} else if err := copyFileProgress(selfSrc, destSelf, "exe", &done, emit); err != nil {
			return fmt.Errorf("释放 %s 失败: %w", appExeName(), err)
		}
	}
	emit("exe", done)

	// 7) Windows full payload 中的发布许可文件随程序一起保留。
	for _, source := range documents {
		destination := filepath.Join(installDir, filepath.Base(source))
		if err := installTx.backupPath(destination); err != nil {
			return fmt.Errorf("备份 %s 失败: %w", filepath.Base(source), err)
		}
		if err := copyFileProgress(source, destination, "documents", &done, emit); err != nil {
			return fmt.Errorf("释放 %s 失败: %w", filepath.Base(source), err)
		}
	}
	emit("documents", done)

	// 启动服务这段可能等几十秒；有包内镜像时 emit 会把进度限制在 90%，
	// 为后续 pwnbox:import 的 90→100 尾段留出空间。
	emit("daemon", total)

	// 8) 启动 daemon 并等它就绪
	rt := runtimeDst
	if !isExecutableFile(rt) {
		rt, _ = runtimePath()
	}
	tokenPath := filepath.Join(dataDir, "run", "admin.token")
	for _, transientPath := range []string{tokenPath, filepath.Join(dataDir, "run", "daemon.addr")} {
		if err := installTx.backupPath(transientPath); err != nil {
			return fmt.Errorf("备份 daemon 状态失败: %w", err)
		}
	}
	// 目标数据目录里的 daemon 地址：已有记录就沿用它，否则用默认端口，
	// 默认端口被别的实例/别的程序占用时自动换一个可用端口并落盘。
	addr := targetAddr
	// 本数据目录已经有可用的 daemon 就直接复用（重复点安装不会把自己卡住）
	var token string
	if data, err := os.ReadFile(tokenPath); err == nil {
		token = strings.TrimSpace(string(data))
		if token != "" && !daemonHealthyAtHome(addr, token, dataDir) {
			token = ""
		}
	}
	if token == "" {
		if daemonAddrInUseAt(addr) {
			// 端口被占了：先看是不是「另一个 PWNBOX_HOME」的 pwnbox，
			// 是就换个端口自己起，不是就明确告诉用户是谁挡着 —— 无论如何都不该白等 60 秒。
			owner := daemonHomeAt(addr)
			switch {
			case owner == "":
				return fmt.Errorf("端口 %s 已被其他程序占用，请先释放该端口，或在设置里指定新的 daemon 地址", addr)
			case samePath(owner, dataDir):
				if err := stopDaemonUsingRuntime(dataDir, addr); err != nil {
					return fmt.Errorf("停止目标数据目录的旧 daemon 失败：%w", err)
				}
				for i := 0; i < 40 && daemonAddrInUseAt(addr); i++ {
					time.Sleep(250 * time.Millisecond)
				}
			default:
				if free := pickFreeDaemonAddr(); free != "" {
					addr = free
					_ = os.MkdirAll(filepath.Join(dataDir, "run"), 0o755)
					_ = os.WriteFile(filepath.Join(dataDir, "run", "daemon.addr"), []byte(addr), 0o644)
				}
			}
		}
		targetAddr = addr
		targetManaged = true
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, rt, "daemon", "start")
		envOverrides := map[string]string{"PWNBOX_ADDR": addr, "PWNBOX_HOME": dataDir}
		if strings.TrimSpace(os.Getenv("PWNBOX_QEMU_DIR")) == "" && strings.TrimSpace(loadSettings().QemuDir) == "" {
			if qemuDir, qemuBIOS, ok := runtimeQEMUEnv(dataDir, launchExe); ok {
				envOverrides["PWNBOX_QEMU_DIR"] = qemuDir
				if qemuBIOS != "" && strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")) == "" && strings.TrimSpace(loadSettings().QemuBios) == "" {
					envOverrides["PWNBOX_QEMU_BIOS"] = qemuBIOS
				}
			}
		}
		cmd.Env = runtimeEnvFor(envOverrides)
		cmd.SysProcAttr = procAttrs(true)
		out, runErr, contextErr := combinedOutputAndCancel(ctx, cancel, cmd)
		if contextErr != nil {
			return fmt.Errorf("本地服务启动超时（端口 %s）：%w", addr, contextErr)
		}
		if runErr != nil && !strings.Contains(string(out), "already running") {
			return fmt.Errorf("本地服务启动失败（端口 %s 可能被占用）：%v %s", addr, runErr, strings.TrimSpace(string(out)))
		}
		for i := 0; i < 240; i++ {
			if data, err := os.ReadFile(tokenPath); err == nil {
				token = strings.TrimSpace(string(data))
				if token != "" && daemonHealthyAtHome(addr, token, dataDir) {
					break
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	if token == "" {
		return fmt.Errorf("daemon 未生成 admin.token：请检查 %s 是否可写，或先退出其他 pwnbox 实例后重试", filepath.Join(dataDir, "run"))
	}

	// 9) daemon 就绪后按目标地址重新导入包内镜像；旧 payload 没有镜像时跳过。
	imported, err := a.ensureInstallBundledImage(srcDir, addr, token, func() {
		emit("image", total)
	})
	if err != nil {
		return fmt.Errorf("校验并导入包内镜像失败: %w", err)
	}
	if imported {
		if err := installTx.backupPath(filepath.Join(dataDir, "pwnbox-image")); err != nil {
			return fmt.Errorf("备份目标镜像偏好失败: %w", err)
		}
		if err := a.setImagePreferenceIn(dataDir, containerImg); err != nil {
			return fmt.Errorf("写入目标镜像偏好失败: %w", err)
		}
	}

	// 10) daemon 与镜像都成功后才写注册表和当前用户快捷方式。新实例启动失败时
	// 恢复旧登记/链接；首次安装则删除刚创建的登记，避免留下指向回滚文件的过期入口。
	integration, err := beginInstallIntegration(installDir, dataDir)
	if err != nil {
		return err
	}
	integrationCommitted := false
	defer func() {
		if integrationCommitted {
			return
		}
		if rollbackErr := integration.rollback(); rollbackErr != nil {
			if err == nil {
				err = fmt.Errorf("Windows 安装集成回滚失败：%w", rollbackErr)
			} else {
				err = fmt.Errorf("%v；Windows 安装集成回滚失败：%w", err, rollbackErr)
			}
		}
	}()
	if err := integration.apply(); err != nil {
		return err
	}

	if needRestart {
		// 带上旧进程 PID：新实例会先等这里退出再初始化（单实例锁才不会把自己挡掉），
		// 同时避开「旧 daemon 还没释放端口，新实例已开始探测」的竞态。
		if err := startInstalledApp(bundle, destSelf, launchExe, installDir, os.Getpid()); err != nil {
			return fmt.Errorf("安装完成，但从新位置启动失败: %w", err)
		}
	}

	// daemon、镜像、偏好、Windows 集成和新实例启动都成功后，才丢弃旧文件备份。
	integration.commit()
	integrationCommitted = true
	installTx.commit()
	installCommitted = true
	if control != nil {
		// 目标 daemon 已经是最终实例；外层 defer 只需清除 hold，不应再按旧 home ensure。
		control.resume = false
	}
	emit("done", total)
	if needRestart {
		runtime.Quit(a.ctx)
	}
	return nil
}

// defaultRuntimeConfig 是首次安装写入的默认运行时配置。
const defaultRuntimeConfig = `{
  "default_kernel": "6.12-lts",
  "default_memory": 4096,
  "default_cpus": 4,
  "agent_base_port": 19090,
  "vms": {
    "default-amd64": {
      "kernel": "6.12-lts",
      "memory": 4096,
      "cpus": 4,
      "port": 19093,
      "disk_size": "8G"
    }
  }
}
`

// DataDir 返回当前生效的数据目录。
func (a *App) DataDir() string {
	return currentDataDir()
}

// DefaultDataDir 返回当前平台的默认数据目录，设置页「恢复默认位置」用。
func (a *App) DefaultDataDir() string {
	return defaultDataDir()
}

// PickDataDir 让用户选择数据目录。
func (a *App) PickDataDir() (string, error) {
	dir, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title:                "选择数据目录（虚拟机磁盘与镜像将存放在这里）",
		DefaultDirectory:     existingDir(currentDataDir()),
		CanCreateDirectories: true,
	})
	if err != nil || strings.TrimSpace(dir) == "" {
		return "", err
	}
	return dir, nil
}

// OpenDataDir 在资源管理器中打开数据目录。
func (a *App) OpenDataDir() error {
	dir := currentDataDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return openInFileManager(dir)
}

// SetDataDir 持久化新的数据目录；迁移时把镜像、内核、initramfs、QEMU 与 VM 磁盘一并搬过去。
//
// 三件事以前是缺的，缺一件就会出「数据看着还在、其实已经分裂」的事故：
//  1. 迁移前先优雅停掉旧目录的 daemon —— 带锁文件/磁盘镜像边跑边复制会复制出损坏的盘；
//  2. 全量走流式复制（copyTree），不依赖 os.Rename —— 跨盘符 rename 会直接 EXDEV 失败；
//  3. 迁移后同步刷新卸载脚本里记录的数据目录 —— 否则卸载时删的是旧目录（甚至误删别人）。
func (a *App) SetDataDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("目录不能为空")
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if err := validateSetupPaths("", dir); err != nil {
		return err
	}
	return a.switchDataDir(dir)
}

func dataDirPathsOverlap(oldDir, newDir string) bool {
	return !samePath(oldDir, newDir) && (isInside(oldDir, newDir) || isInside(newDir, oldDir))
}

func (a *App) switchDataDir(dir string) error {
	dataDirMigrationMu.Lock()
	defer dataDirMigrationMu.Unlock()
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()

	old := currentDataDir()
	if samePath(old, dir) {
		return updateSettings(func(s *appSettings) error {
			s.DataDir = dir
			return nil
		})
	}
	if dataDirPathsOverlap(old, dir) {
		return fmt.Errorf("新旧数据目录不能互相包含：%s ↔ %s", old, dir)
	}

	// 1) 先让旧 daemon 收尾（保留 token 文件，方便失败时回退）。
	oldAddr := daemonAddress()
	if _, err := os.Stat(filepath.Join(old, "run", "admin.token")); err == nil {
		if err := stopDaemonUsingRuntime(old, oldAddr); err != nil {
			logAppError("迁移前停止旧 daemon 失败：" + err.Error())
		}
		for i := 0; i < 40 && daemonAddrInUseAt(oldAddr); i++ {
			time.Sleep(250 * time.Millisecond)
		}
	}

	// 2) 复制能搬的数据（跨盘符靠流式复制，不靠 rename）。run/ 中是锁、token
	// 与地址等瞬态文件，不迁移；虚拟机磁盘 vms/ 与启动资产 initramfs/ 必须迁移。
	for _, sub := range []string{"images", "kernels", "initramfs", "qemu", "incoming", "vms"} {
		src := filepath.Join(old, sub)
		dst := filepath.Join(dir, sub)
		if st, err := os.Stat(src); err != nil || !st.IsDir() {
			continue
		}
		if st, err := os.Stat(dst); err == nil && st.IsDir() {
			if entries, _ := os.ReadDir(dst); len(entries) > 0 {
				continue // 目标已有完整数据时保留，不静默覆盖
			}
		}
		_ = os.RemoveAll(dst)
		if err := copyTree(src, dst); err != nil {
			_ = os.RemoveAll(dst)
			return fmt.Errorf("复制 %s 失败: %w", sub, err)
		}
	}
	for _, name := range []string{"config.json", "registry-auth.json"} {
		src := filepath.Join(old, name)
		if st, err := os.Stat(src); err != nil || !st.Mode().IsRegular() {
			continue
		}
		dst := filepath.Join(dir, name)
		if err := ensureResolvedPathWithin(dir, dst); err != nil {
			return err
		}
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		mode := os.FileMode(0o600)
		if st, err := os.Stat(src); err == nil {
			mode = st.Mode().Perm()
		}
		if err := copyFile(src, dst, mode); err != nil {
			return fmt.Errorf("复制 %s 失败: %w", name, err)
		}
	}

	if err := updateSettings(func(s *appSettings) error {
		s.DataDir = dir
		return nil
	}); err != nil {
		return err
	}
	// 新目录没有自己的 daemon.addr，清掉内存里的健康缓存重新探测
	a.resetDaemonCache()

	// 3) 注册表卸载记录里的数据目录跟着走（卸载只认这一处）
	syncInstallRegistration(installDir(), dir)
	return nil
}

func copyTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if err := ensureResolvedPathWithin(dst, target); err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			return os.Symlink(linkTarget, target)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			in.Close()
			return err
		}
		if err := out.Chmod(info.Mode().Perm()); err != nil {
			in.Close()
			out.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		inErr := in.Close()
		outErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if inErr != nil {
			return inErr
		}
		return outErr
	})
}

// dirSize 统计目录占用的字节数（不含符号链接）。
func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

type diskUsage struct {
	DataDir      string `json:"dataDir"`
	VMBytes      int64  `json:"vmBytes"`
	ImagesBytes  int64  `json:"imagesBytes"`
	KernelsBytes int64  `json:"kernelsBytes"`
	TotalBytes   int64  `json:"totalBytes"`
	DiskFree     int64  `json:"diskFree"`
	DiskTotal    int64  `json:"diskTotal"`
	HostFree     int64  `json:"hostFree"`
	HostTotal    int64  `json:"hostTotal"`
}

// DiskUsage 汇总数据目录占用与所在磁盘/宿主机的可用空间。
func (a *App) DiskUsage() diskUsage {
	dir := currentDataDir()
	usage := diskUsage{DataDir: dir}
	usage.VMBytes = dirSize(filepath.Join(dir, "vms"))
	usage.ImagesBytes = dirSize(filepath.Join(dir, "images"))
	usage.KernelsBytes = dirSize(filepath.Join(dir, "kernels"))
	usage.TotalBytes = dirSize(dir)
	usage.DiskFree, usage.DiskTotal = diskSpace(dir)
	if home, err := os.UserHomeDir(); err == nil {
		usage.HostFree, usage.HostTotal = diskSpace(home)
	}
	return usage
}

// 界面偏好（选中的镜像、关闭行为、AI 接管方式）写在数据目录里，跟着数据目录一起走。
// 早期版本硬编码在 ~/.helloctf，读不到时回退旧位置，升级用户不必重新设一遍。
func prefPath(name string) string {
	return filepath.Join(currentDataDir(), name)
}

// legacyPrefPath 指向历史数据目录（~/.helloctf）；只读不写，仅用于升级用户不必重设偏好。
func legacyPrefPath(name string) string {
	dir := legacyDataDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, name)
}

func readPref(name string) (string, error) {
	data, err := os.ReadFile(prefPath(name))
	if err == nil {
		return strings.TrimSpace(string(data)), nil
	}
	if legacy := legacyPrefPath(name); legacy != "" && !samePath(legacy, prefPath(name)) {
		if b, e2 := os.ReadFile(legacy); e2 == nil {
			return strings.TrimSpace(string(b)), nil
		}
	}
	return "", err
}

func writePrefAt(dir, name, value string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("偏好目录为空")
	}
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(value), 0o644)
}

func writePref(name, value string) error {
	return writePrefAt(currentDataDir(), name, value)
}

func (a *App) setImagePreferenceIn(dataDir, ref string) error {
	if err := writePrefAt(dataDir, "pwnbox-image", ref); err != nil {
		return err
	}
	a.mu.Lock()
	a.image = ref
	a.mu.Unlock()
	return nil
}

func readImagePreference() string {
	value, err := readPref("pwnbox-image")
	if err != nil {
		return ""
	}
	return value
}

// doJSONCtx 发请求到本地 daemon，生命周期完全由 ctx 控制（不设额外硬超时）。
// 用于交互式初始化：TCG 慢启动可能数分钟，客户端不能因超时自行断开。
func (a *App) doJSONCtx(ctx context.Context, method, path string, payload any) ([]byte, error) {
	token, err := readAdminToken()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	if payload != nil {
		buf, err := jsonMarshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+daemonAddress()+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%s", strings.TrimSpace(string(data)))
	}
	return data, nil
}

// doJSON 带超时的 daemon 请求；timeout<=0 表示不设超时（等价 doJSONCtx(context.Background())）。
func (a *App) doJSON(method, path string, payload any, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		return a.doJSONCtx(context.Background(), method, path, payload)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return a.doJSONCtx(ctx, method, path, payload)
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

func fullTag(im ImageInfo) string {
	if im.Tag == "" {
		return im.Name
	}
	return im.Name + ":" + im.Tag
}

func cleanGuestPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return workspaceDir
	}
	if !strings.HasPrefix(p, "/") {
		p = filepath.ToSlash(filepath.Join(workspaceDir, p))
	}
	cleaned := pathClean(p)
	if cleaned != workspaceDir && !strings.HasPrefix(cleaned, workspaceDir+"/") {
		return workspaceDir
	}
	return cleaned
}

func pathClean(p string) string {
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, seg)
		}
	}
	return "/" + strings.Join(parts, "/")
}

func guestDir(p string) string {
	d := pathClean(p)
	if d == "/" {
		return workspaceDir
	}
	parent := d[:strings.LastIndex(d, "/")]
	if parent == "" {
		return workspaceDir
	}
	return parent
}

func guestJoin(dir, name string) string {
	if dir == "/" {
		return pathClean("/" + name)
	}
	return pathClean(dir + "/" + name)
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func readFrame(r io.Reader) (byte, []byte, error) {
	header := make([]byte, 5)
	if _, err := io.ReadFull(r, header); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > 1<<20 {
		return 0, nil, fmt.Errorf("exec frame too large")
	}
	payload := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return header[0], payload, nil
}

func writeFrame(w io.Writer, frameType byte, payload []byte) error {
	if len(payload) > 1<<20 {
		return fmt.Errorf("exec frame too large")
	}
	header := make([]byte, 5)
	header[0] = frameType
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	if _, err := w.Write(header); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ---------- 安装用文件操作小工具 ----------

func fileSize(p string) int64 {
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return fi.Size()
	}
	return 0
}

func copyFileSimple(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// copyTreeProgress 递归复制目录，按 4MB 分块累计并使用调用方指定的阶段上报进度。
func copyTreeProgress(src, dst, phase string, done *int64, emit func(string, int64)) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, path)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if err := ensureResolvedPathWithin(dst, target); err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			_ = os.RemoveAll(target)
			return os.Symlink(linkTarget, target)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileProgress(path, target, phase, done, emit)
	})
}

func copyFileProgress(src, dst, phase string, done *int64, emit func(string, int64)) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := os.FileMode(0o644)
	if st, serr := in.Stat(); serr == nil {
		mode = st.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if err := out.Chmod(mode); err != nil {
		out.Close()
		return err
	}
	buf := make([]byte, 4<<20)
	var last time.Time
	for {
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				out.Close()
				return werr
			}
			*done += int64(n)
			if time.Since(last) > 200*time.Millisecond {
				last = time.Now()
				emit(phase, *done)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			return rerr
		}
	}
	return out.Close()
}

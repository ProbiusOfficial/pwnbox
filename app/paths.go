package main

// 这个文件是 app 侧「路径 / 端口的唯一真源」。
//
// 背景（2026-05 那次排查）：配置写在一处、读在另一处；安装时把 settings 写进了下载目录；
// ~/.helloctf 作为静默兜底抢端口；自更新在 Program Files 里必然失败 —— 这些都不是
// 「某个函数写错了」，而是同一份契约被复制成了好几份。下面把契约收敛成几个单点：
//
//	appSettings            所有可覆盖项集中在一个结构里（全部可选，留空走默认推导）
//	settingsCandidates()   loadSettings / saveSettings 共用同一套设置文件探测列表
//	registered fallback    Windows 设置缺失/失效时补全有效安装/数据目录
//	BuildRuntimeEnv()      app → runtime 子进程环境的唯一构造器
//	daemonAddress()        daemon 端口从「常量」变成「可落盘、可探测的事实」

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"
)

const (
	// defaultDaemonAddr 只是首选端口；实际地址由 daemonAddress() 解析。
	defaultDaemonAddr = "127.0.0.1:19735"
	defaultRawAddr    = "127.0.0.1:9222"
)

// appSettings 是全部可覆盖的安装/运行参数。
// 以前只有 DataDir，于是每加一个自定义路径都要在调用点手拼环境变量；现在统一放这里，
// 由 BuildRuntimeEnv() 一次注入，漏传不会再发生。
type appSettings struct {
	DataDir       string `json:"dataDir,omitempty"`
	InstallDir    string `json:"installDir,omitempty"`
	RuntimePath   string `json:"runtimePath,omitempty"` // 覆盖 runtime 可执行文件
	QemuDir       string `json:"qemuDir,omitempty"`     // 覆盖 QEMU 目录
	QemuBios      string `json:"qemuBios,omitempty"`    // 覆盖 -L 固件目录
	ProxyBind     string `json:"proxyBind,omitempty"`   // 覆盖端口代理绑定地址
	DaemonAddr    string `json:"daemonAddr,omitempty"`  // 覆盖 daemon 监听地址
	RawAddr       string `json:"rawAddr,omitempty"`     // 覆盖 RAW 控制端点地址
	ProxyMode     string `json:"proxyMode,omitempty"`   // auto | direct | manual
	ProxyScheme   string `json:"proxyScheme,omitempty"` // http | socks5
	ProxyType     string `json:"proxyType,omitempty"`   // ProxyScheme 的兼容别名
	ProxyHost     string `json:"proxyHost,omitempty"`
	ProxyPort     string `json:"proxyPort,omitempty"`
	ProxyUsername string `json:"proxyUsername,omitempty"`
	ProxyUser     string `json:"proxyUser,omitempty"` // ProxyUsername 的兼容别名
	ProxyPassword string `json:"proxyPassword,omitempty"`
}

// ---------- 配置文件定位 ----------

// portableSettingsPath 是「便携模式」的配置文件：跟 exe 同目录，U 盘拷走即生效。
func portableSettingsPath() string {
	if exe, err := os.Executable(); err == nil {
		if appBundlePath() != "" {
			return ""
		}
		return filepath.Join(filepath.Dir(exe), "pwnbox-settings.json")
	}
	return ""
}

// userSettingsPath 是「常规安装」的配置文件：装在 Program Files 这类只读目录时用它。
func userSettingsPath() string {
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pwnbox", "settings.json")
	}
	return ""
}

// settingsCandidates 返回读取顺序：便携优先，其次用户配置目录。
// loadSettings / saveSettings 必须共用它 —— 读写分裂就是「装在 Program Files 后配置丢失」的根因。
func settingsCandidates() []string {
	out := make([]string, 0, 2)
	if p := portableSettingsPath(); p != "" {
		out = append(out, p)
	}
	if p := userSettingsPath(); p != "" {
		out = append(out, p)
	}
	return out
}

// dirWritable 通过「建一个临时文件再删掉」判断目录可写，比看权限位可靠（受 UAC 虚拟化影响）。
func dirWritable(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".pwnbox-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// settingsMu 保护设置文件的读写以及 read-modify-write，避免代理请求在保存期间读到半截 JSON。
var settingsMu sync.RWMutex

// loadSettings 按 settingsCandidates 读配置。
//
// 两个位置都可能存在（例如管理员预置了便携配置、用户又在 %AppData% 里改过），
// 取 mtime 最新的那份，让「最后写的赢」。Windows 再用有效注册表记录补全缺失或失效目录。
func loadSettings() appSettings {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	return loadSettingsUnlocked()
}

func loadSettingsUnlocked() appSettings {
	return applyRegisteredSettingsFallback(loadSettingsFrom(settingsCandidates()))
}

func loadSettingsFrom(paths []string) appSettings {
	var best appSettings
	var bestAt time.Time
	found := false
	for _, path := range paths {
		data, err := readFileConsistent(path)
		if err != nil {
			continue
		}
		var s appSettings
		if err := json.Unmarshal(data, &s); err != nil {
			continue
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !found || st.ModTime().After(bestAt) {
			best, bestAt, found = s, st.ModTime(), true
		}
	}
	return best
}

func settingsWithInstallDirs(s appSettings, installDir, dataDir string) appSettings {
	s.InstallDir = filepath.Clean(strings.TrimSpace(installDir))
	s.DataDir = filepath.Clean(strings.TrimSpace(dataDir))
	return s
}

func settingsForInstallUnlocked(installDir string) appSettings {
	paths := append([]string{}, settingsCandidates()...)
	if strings.TrimSpace(installDir) != "" {
		paths = append(paths, filepath.Join(installDir, "pwnbox-settings.json"))
	}
	return applyRegisteredSettingsFallback(loadSettingsFrom(paths))
}

// settingsForInstall 保留现有高级设置，只替换本次安装选择的两个目录。
// 目标目录的便携设置也加入候选，覆盖从另一目录中的瘦 exe 发起重装的场景。
// 新调用方应使用 updateSettingsIn，避免读和写之间释放 settingsMu。
func settingsForInstall(installDir, dataDir string) appSettings {
	settingsMu.RLock()
	defer settingsMu.RUnlock()
	loaded := settingsForInstallUnlocked(installDir)
	return settingsWithInstallDirs(loaded, installDir, dataDir)
}

// updateSettings 在一个锁内完成读取、修改和保存，供需要立即生效的设置使用。
func updateSettings(update func(*appSettings) error) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	next := loadSettingsUnlocked()
	if strings.TrimSpace(next.InstallDir) != "" {
		// 外部 slim exe 的当前候选可能没有目标安装目录的便携设置；
		// 在同一锁内把它纳入 RMW，避免高级/代理字段被旧用户配置覆盖。
		next = settingsForInstallUnlocked(next.InstallDir)
	}
	if err := update(&next); err != nil {
		return err
	}
	return saveSettingsUnlocked(next)
}

// updateSettingsIn 在目标安装目录的上下文里原子完成 read-modify-write。
// 它会读取当前候选设置和目标目录的便携设置，避免从外部 slim exe 安装时
// 用旧的全量 appSettings 覆盖刚刚保存的代理/高级字段。
func updateSettingsIn(installDir string, update func(*appSettings) error) error {
	return updateSettingsInWithBackup(installDir, nil, update)
}

// updateSettingsInWithBackup 与 updateSettingsIn 相同，但把设置文件的备份也
// 放进同一把 settingsMu，供完整安装事务在写盘失败时恢复旧设置。
func updateSettingsInWithBackup(installDir string, tx *pathTransaction, update func(*appSettings) error) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	next := settingsForInstallUnlocked(installDir)
	if err := update(&next); err != nil {
		return err
	}
	if tx != nil {
		seen := make(map[string]bool, 2)
		for _, path := range []string{filepath.Join(installDir, "pwnbox-settings.json"), userSettingsPath()} {
			if strings.TrimSpace(path) == "" || seen[filepath.Clean(path)] {
				continue
			}
			seen[filepath.Clean(path)] = true
			if err := tx.backupPath(path); err != nil {
				return fmt.Errorf("备份设置失败: %w", err)
			}
		}
	}
	return saveSettingsInUnlocked(installDir, next)
}

// saveSettings 写到「读取时会先命中的那个位置」，保证读写同一份：
//  1. 已存在便携配置 → 继续写便携（失败再退用户目录）
//  2. 已存在用户配置 → 继续写用户配置（手工装的 Program Files 场景）
//  3. 都不存在 → exe 目录可写就唱便携，否则用户目录
func saveSettings(s appSettings) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	return saveSettingsUnlocked(s)
}

func saveSettingsUnlocked(s appSettings) error {
	portable := portableSettingsPath()
	user := userSettingsPath()
	targets := []string{}
	if portable != "" {
		if _, err := os.Stat(portable); err == nil {
			targets = append(targets, portable)
		}
	}
	if user != "" {
		if _, err := os.Stat(user); err == nil {
			targets = append(targets, user)
		}
	}
	if len(targets) == 0 {
		if portable != "" && dirWritable(filepath.Dir(portable)) {
			targets = append(targets, portable)
		} else if user != "" {
			targets = append(targets, user)
		} else if portable != "" {
			targets = append(targets, portable)
		}
	} else {
		// 便携优先命中；两个位置都存在时一起更新，避免旧文件的 mtime
		// 让 loadSettings 在保存后仍选到过期内容。
		if portable != "" && !containsPath(targets, portable) {
			targets = append(targets, portable)
		}
		if user != "" && !containsPath(targets, user) {
			targets = append(targets, user)
		}
	}
	var firstErr error
	wrote := false
	for _, path := range targets {
		if err := writeSettingsFileUnlocked(path, s); err == nil {
			wrote = true
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if wrote {
		return nil
	}
	return firstErr
}

// saveSettingsIn 把配置写到指定安装目录，并镜像到用户配置目录。
// 当前进程仍从旧位置运行，只有用户配置会立即进入 settingsCandidates；目标目录的
// 便携配置则保证重启到新位置后仍能读取。绝不写当前 Downloads 目录。
func saveSettingsIn(dir string, s appSettings) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	return saveSettingsInUnlocked(dir, s)
}

func saveSettingsInUnlocked(dir string, s appSettings) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("安装目录为空")
	}
	if appBundlePath() != "" {
		if p := userSettingsPath(); p != "" {
			return writeSettingsFileUnlocked(p, s)
		}
	}
	wrotePortable := false
	if dirWritable(dir) {
		if err := writeSettingsFileUnlocked(filepath.Join(dir, "pwnbox-settings.json"), s); err == nil {
			wrotePortable = true
		}
	}
	if p := userSettingsPath(); p != "" {
		if err := writeSettingsFileUnlocked(p, s); err == nil {
			return nil
		} else if !wrotePortable {
			return err
		}
	}
	if wrotePortable {
		return nil
	}
	return fmt.Errorf("安装目录与用户配置目录都不可写：%s", dir)
}

func configuredInstallDir() string {
	// macOS runtime 必须留在 .app/Contents/MacOS 才能随 bundle 一起签名；
	// 其他平台在线安装时优先使用向导已经保存的目标目录。
	if appBundlePath() != "" {
		return runtimeInstallDir()
	}
	if dir := strings.TrimSpace(loadSettings().InstallDir); dir != "" {
		return filepath.Clean(dir)
	}
	return installDir()
}

func writeSettingsFile(path string, s appSettings) error {
	settingsMu.Lock()
	defer settingsMu.Unlock()
	return writeSettingsFileUnlocked(path, s)
}

func writeSettingsFileUnlocked(path string, s appSettings) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pwnbox-settings-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(buf); err != nil {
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
	// 同目录原子替换正式文件，读者不会看到 truncate 到一半的内容。
	if err := replaceFileAtomic(tmpName, path); err != nil {
		return err
	}
	return nil
}

func containsPath(list []string, p string) bool {
	for _, v := range list {
		if samePath(v, p) {
			return true
		}
	}
	return false
}

// ---------- app → runtime 环境契约 ----------

func canonicalQEMURoot(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(filepath.Clean(dataDir), "qemu")
}

func fullInstallerQEMUDestination(dataDir string, macBundle bool, destSelf string) string {
	if macBundle {
		return filepath.Join(destSelf, "Contents", "MacOS", "qemu")
	}
	return canonicalQEMURoot(dataDir)
}

func runtimeQEMURoots(home, exe string) []string {
	roots := []string{home, configuredInstallDir()}
	if strings.TrimSpace(exe) != "" {
		roots = append(roots, filepath.Dir(exe))
	}
	roots = append(roots, bundledPayloadRootForCurrent(exe))
	seen := map[string]bool{}
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" || seen[filepath.Clean(root)] {
			continue
		}
		seen[filepath.Clean(root)] = true
		out = append(out, root)
	}
	return out
}

// runtimeQEMUEnv 按 runtime 实际使用的优先级寻找 QEMU 可执行文件目录。
// 只要求 qemu-system 存在；完整包校验另行检查 qemu-img 与 BIOS。
func runtimeQEMUEnv(home, exe string) (dir, bios string, ok bool) {
	for _, root := range runtimeQEMURoots(home, exe) {
		for _, candidate := range bundledQEMUDirsFor(root, goruntime.GOOS, goruntime.GOARCH) {
			system := filepath.Join(candidate, qemuBinaryName())
			if !isExecutableFile(system) {
				continue
			}
			for _, biosCandidate := range []string{
				filepath.Join(candidate, "..", "share", "qemu"),
				filepath.Join(candidate, "..", "share"),
				filepath.Join(candidate, "share"),
			} {
				if isX86BIOSDir(biosCandidate) {
					return candidate, filepath.Clean(biosCandidate), true
				}
			}
			return candidate, "", true
		}
	}
	return "", "", false
}

// runtimeBundledQEMUFiles 按同一优先级寻找完整便携 QEMU，供 full payload 校验使用。
func runtimeBundledQEMUFiles(home, exe string) (bundledQEMUFiles, bool) {
	for _, root := range runtimeQEMURoots(home, exe) {
		if files, ok := bundledQEMUFilesIn(
			bundledQEMUDirsFor(root, goruntime.GOOS, goruntime.GOARCH), nil, goruntime.GOOS,
		); ok {
			return files, true
		}
	}
	return bundledQEMUFiles{}, false
}

func buildRuntimeEnvFor(home, addr string, s appSettings, exe string, env []string) []string {
	env = append([]string{}, env...)
	env = setEnv(env, "PWNBOX_HOME", home)
	env = setEnv(env, "PWNBOX_ADDR", addr)
	// 桌面发行版始终启动 amd64 客户机；宿主架构只决定加速器，不能影响 QEMU/启动资产选择。
	env = setEnv(env, "PWNBOX_GUEST_ARCH", desktopVMArch)
	if v := strings.TrimSpace(s.RuntimePath); v != "" {
		env = setEnv(env, "PWNBOX_RUNTIME", v)
	}

	explicitQEMU := strings.TrimSpace(os.Getenv("PWNBOX_QEMU_DIR"))
	if v := strings.TrimSpace(s.QemuDir); v != "" {
		env = setEnv(env, "PWNBOX_QEMU_DIR", v)
	} else if explicitQEMU == "" {
		if qemuDir, qemuBIOS, ok := runtimeQEMUEnv(home, exe); ok {
			env = setEnv(env, "PWNBOX_QEMU_DIR", qemuDir)
			if qemuBIOS != "" && strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")) == "" && strings.TrimSpace(s.QemuBios) == "" {
				env = setEnv(env, "PWNBOX_QEMU_BIOS", qemuBIOS)
			}
		}
	}
	if v := strings.TrimSpace(s.QemuBios); v != "" {
		env = setEnv(env, "PWNBOX_QEMU_BIOS", v)
	}
	if v := strings.TrimSpace(s.ProxyBind); v != "" {
		env = setEnv(env, "PWNBOX_PROXY_BIND", v)
	}
	return env
}

// BuildRuntimeEnv 是 app 调 runtime 时唯一的环境构造器。
// startDaemonProcess / releaseSandbox / InstallTo 全部走它；完整包的 canonical QEMU
// 也在这里注入 PWNBOX_QEMU_DIR，避免 runtime 仍只搜索包内旧目录。
func BuildRuntimeEnv() []string {
	exe, _ := os.Executable()
	return buildRuntimeEnvFor(currentDataDir(), daemonAddress(), loadSettings(), exe, os.Environ())
}

// runtimeEnvFor 在 BuildRuntimeEnv 之上覆盖若干变量（安装到新目录、启动新实例时用）。
func runtimeEnvFor(overrides map[string]string) []string {
	env := BuildRuntimeEnv()
	for k, v := range overrides {
		env = setEnv(env, k, v)
	}
	if home, ok := overrides["PWNBOX_HOME"]; ok {
		if _, explicitDir := overrides["PWNBOX_QEMU_DIR"]; !explicitDir &&
			strings.TrimSpace(os.Getenv("PWNBOX_QEMU_DIR")) == "" && strings.TrimSpace(loadSettings().QemuDir) == "" {
			if exe, err := os.Executable(); err == nil {
				if qemuDir, qemuBIOS, found := runtimeQEMUEnv(home, exe); found {
					env = setEnv(env, "PWNBOX_QEMU_DIR", qemuDir)
					if _, explicitBIOS := overrides["PWNBOX_QEMU_BIOS"]; !explicitBIOS && qemuBIOS != "" &&
						strings.TrimSpace(os.Getenv("PWNBOX_QEMU_BIOS")) == "" && strings.TrimSpace(loadSettings().QemuBios) == "" {
						env = setEnv(env, "PWNBOX_QEMU_BIOS", qemuBIOS)
					}
				}
			}
		}
	}
	return env
}

// RuntimeEnv 供设置页/自检展示当前真正会传给 runtime 的环境。
// 另外附带 PWNBOX_RAW，让前端「外部接口」面板显示真实端点，而不是写死 127.0.0.1:9222。
func (a *App) RuntimeEnv() map[string]string {
	return map[string]string{
		"PWNBOX_HOME": currentDataDir(),
		"PWNBOX_ADDR": daemonAddress(),
		"PWNBOX_RAW":  rawAddress(),
	}
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// ---------- daemon / RAW 地址 ----------

// daemonAddrFile 记录当前数据目录里 daemon 实际监听的地址。
// 以前端口写死 127.0.0.1:19735，两份安装/便携版会互相串台或静默卡死。
func daemonAddrFile() string {
	return daemonAddrFileAt(currentDataDir())
}

func daemonAddrFileAt(home string) string {
	return filepath.Join(home, "run", "daemon.addr")
}

func readDaemonAddrFile() string {
	return readDaemonAddrFileAt(currentDataDir())
}

func readDaemonAddrFileAt(home string) string {
	data, err := os.ReadFile(daemonAddrFileAt(home))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func persistDaemonAddr(addr string) {
	persistDaemonAddrAt(currentDataDir(), addr)
}

func persistDaemonAddrAt(home, addr string) {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(addr) == "" {
		return
	}
	path := daemonAddrFileAt(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(addr), 0o644)
}

// daemonAddress 解析 daemon 地址：显式配置 > 数据目录内 daemon.addr > 默认端口。
func daemonAddress() string {
	if s := loadSettings(); strings.TrimSpace(s.DaemonAddr) != "" {
		return strings.TrimSpace(s.DaemonAddr)
	}
	if addr := readDaemonAddrFile(); addr != "" {
		return addr
	}
	return defaultDaemonAddr
}

func daemonAddressForHome(home string) string {
	if samePath(home, currentDataDir()) {
		return daemonAddress()
	}
	if addr := readDaemonAddrFileAt(home); addr != "" {
		return addr
	}
	if s := loadSettings(); strings.TrimSpace(s.DaemonAddr) != "" {
		return strings.TrimSpace(s.DaemonAddr)
	}
	return defaultDaemonAddr
}

// rawAddress 解析 RAW 控制端点地址（端口同样不再写死）。
func rawAddress() string {
	if s := loadSettings(); strings.TrimSpace(s.RawAddr) != "" {
		return strings.TrimSpace(s.RawAddr)
	}
	return defaultRawAddr
}

// daemonHomeAt 询问某个地址上的 daemon「你的 PWNBOX_HOME 是哪个」。
// /v1/health 免鉴权（仅供探活），返回体里带 home，因此无需 token 就能识别占用者。
func daemonHomeAt(addr string) string {
	if strings.TrimSpace(addr) == "" {
		return ""
	}
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get("http://" + addr + "/v1/health")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var body struct {
		Home   string `json:"home"`
		Socket string `json:"socket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return ""
	}
	if home := strings.TrimSpace(body.Home); home != "" {
		return filepath.Clean(home)
	}
	// 老版本 daemon 只回 socket=<home>/run/pwnbox.sock，向上两级反推 home
	if sock := strings.TrimSpace(body.Socket); sock != "" {
		return filepath.Clean(filepath.Dir(filepath.Dir(sock)))
	}
	return ""
}

// pickFreeDaemonAddr 在本机回环上要一个可用端口，用于「默认端口被别的实例占了」的自愈。
func pickFreeDaemonAddr() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return ""
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// daemonAddrInUseAt 判断指定地址上是否已有服务在监听（不区分是不是自己人）。
func daemonAddrInUseAt(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// ---------- 资产与版本（动态解析，不再写死文件名） ----------

// kernelTagIn 读 <dataDir>/kernels/current；缺失时回退 config.json 的 default_kernel。
// 内核从 6.12 升到 6.18 只需改一个文本文件，不用改代码。
func kernelTagIn(dataDir string) string {
	if data, err := os.ReadFile(filepath.Join(dataDir, "kernels", "current")); err == nil {
		if tag := strings.TrimSpace(string(data)); tag != "" {
			return tag
		}
	}
	if data, err := os.ReadFile(filepath.Join(dataDir, "config.json")); err == nil {
		var cfg struct {
			DefaultKernel string `json:"default_kernel"`
		}
		if json.Unmarshal(data, &cfg) == nil && strings.TrimSpace(cfg.DefaultKernel) != "" {
			return strings.TrimSpace(cfg.DefaultKernel)
		}
	}
	return ""
}

// assetProblem 判定启动资产（initramfs + 内核）是否就绪，返回缺失说明。
// 文件名按 kernels/current 动态拼，并在版本号变更时按通配兜底：
// 之前写死 initramfs-6.12-lts-amd64.img，内核一升级自检就永远飘红。
func assetProblem(dataDir string) string {
	return assetProblemForArch(dataDir, "")
}

func assetProblemForArch(dataDir, arch string) string {
	initrd, kernel := initramfsPathInForArch(dataDir, arch), kernelPathInForArch(dataDir, arch)
	if initrd == "" {
		return "缺少 initramfs"
	}
	if kernel == "" {
		return "缺少内核"
	}
	return ""
}

func initramfsPathIn(dataDir string) string {
	return initramfsPathInForArch(dataDir, "")
}

func initramfsPathInForArch(dataDir, arch string) string {
	tag := kernelTagIn(dataDir)
	dir := filepath.Join(dataDir, "initramfs")
	if tag != "" {
		arches := []string{"amd64", "arm64"}
		if arch != "" {
			arches = []string{arch}
		}
		for _, candidateArch := range arches {
			p := filepath.Join(dir, "initramfs-"+tag+"-"+candidateArch+".img")
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "*.img")); len(matches) > 0 {
		for _, match := range matches {
			if arch == "" || strings.HasSuffix(filepath.Base(match), "-"+arch+".img") {
				return match
			}
		}
	}
	return ""
}

func kernelPathIn(dataDir string) string {
	return kernelPathInForArch(dataDir, "")
}

func kernelPathInForArch(dataDir, arch string) string {
	tag := kernelTagIn(dataDir)
	dir := filepath.Join(dataDir, "kernels")
	if tag != "" {
		names := []string{"vmlinuz-" + tag, "vmlinuz-" + tag + "-amd64", "vmlinuz-" + tag + "-arm64"}
		if arch != "" {
			names = []string{"vmlinuz-" + tag + "-" + arch}
		}
		for _, name := range names {
			p := filepath.Join(dir, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "vmlinuz-*")); len(matches) > 0 {
		for _, match := range matches {
			if strings.HasSuffix(match, ".info") {
				continue
			}
			if arch == "" || strings.HasSuffix(filepath.Base(match), "-"+arch) {
				return match
			}
		}
	}
	return ""
}

// imageManifestPathIn 找已导入镜像的 manifest。
// 以前写死 pwnbox/pwn/ubuntu24.json，镜像 tag 一换就误判成「没导入」。
func imageManifestPathIn(dataDir string) string {
	root := filepath.Join(dataDir, "images", "manifests")
	pattern := filepath.Join(root, "*", "*", "*.json")
	if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
		// 目录 mtime 决定不了新旧，优先取最深层且文件名排序稳定的一个
		return matches[0]
	}
	if st, err := os.Stat(root); err == nil && !st.IsDir() {
		return ""
	}
	return ""
}

// setupAssetFiles 列出安装包里要释放的启动资产（initramfs + 内核，含侧车元数据文件）。
//
// 先按当前已知命名取，取不到再按通配兜底：内核从 6.12-lts 升到别的版本时，
// 这里不需要跟着改（以前 initramfs-6.12-lts-amd64.img 是写死在复制逻辑里的）。
func setupAssetFiles(assetsSrc string) []string {
	known := []string{
		"initramfs-6.12-lts-amd64.img",
		"initramfs-6.12-lts-amd64.img.build-version",
		"vmlinuz-6.12-lts-amd64",
		"vmlinuz-6.12-lts.info",
	}
	out := make([]string, 0, 4)
	for _, f := range known {
		if fileSize(filepath.Join(assetsSrc, f)) > 0 {
			out = append(out, f)
		}
	}
	if len(out) > 0 {
		return out
	}
	seen := make(map[string]bool, 4)
	for _, pattern := range []string{"initramfs-*.img", "initramfs-*.build-version", "vmlinuz-*", "vmlinuz-*.info"} {
		matches, _ := filepath.Glob(filepath.Join(assetsSrc, pattern))
		for _, m := range matches {
			name := filepath.Base(m)
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// kernelTagFromAssets 从 vmlinuz-<tag>-<arch> 推导 kernels/current 的值。
func kernelTagFromAssets(files []string) string {
	for _, f := range files {
		if !strings.HasPrefix(f, "vmlinuz-") || strings.HasSuffix(f, ".info") {
			continue
		}
		tag := strings.TrimPrefix(f, "vmlinuz-")
		for _, arch := range []string{"-amd64", "-arm64"} {
			tag = strings.TrimSuffix(tag, arch)
		}
		return tag
	}
	return ""
}

// qemuSearchDirs 与 runtime/pkg/paths 的 QEMUDirs() 保持相同顺序，
// 确保桌面端自检结果与 runtime 实际解析结果一致。应用包层使用 canonical payload 根：
// macOS 为 Contents/Resources/payload，Windows/Linux 为 exe 同级目录。
// 系统位置一律通过 ProgramFiles 等环境变量获取，不硬编码 C:\。
func qemuSearchDirs(exe string) []string {
	s := loadSettings()
	seen := map[string]struct{}{}
	out := []string{}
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
		out = append(out, clean)
	}
	add(os.Getenv("PWNBOX_QEMU_DIR"))
	add(s.QemuDir)
	home := currentDataDir()
	for _, dir := range bundledQEMUDirs(home) {
		add(dir)
	}
	for _, dir := range bundledQEMUDirs(bundledPayloadRootForCurrent(exe)) {
		add(dir)
	}
	for _, d := range systemQEMUDirs() {
		add(d)
	}
	return out
}

func findQEMUBinary(exe string) string {
	qemuName := qemuBinaryName()
	for _, dir := range qemuSearchDirs(exe) {
		p := filepath.Join(dir, qemuName)
		if isExecutableFile(p) {
			return p
		}
	}
	return ""
}

// ---------- 路径合法性 ----------
// validateSetupPaths 在向导选择目录阶段前置校验，避免安装完成后才暴露不可用配置。
//
//   - 逗号/引号：QEMU 的 -drive/-fsdev 以逗号分隔子选项，路径含逗号会被解析为无效参数；
//   - 可写性：Program Files 这类受控目录若当前用户不可写，后续组件落盘/自更新全部会失败；
//   - 剩余空间：数据目录至少要放得下内核 + initramfs + 镜像（约 1.5GB）。
func validateSetupPaths(installDir, dataDir string) error {
	for _, p := range []string{installDir, dataDir} {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if strings.ContainsAny(p, ",\"") {
			return fmt.Errorf("路径里不能包含英文逗号或双引号（QEMU 参数解析会失败）：%s\n请换一个目录，例如 %s", p, setupPathExample())
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			return fmt.Errorf("无法创建目录 %s：%w", p, err)
		}
		if !dirWritable(p) {
			return fmt.Errorf("目录不可写：%s\n如果装在受保护位置，请用管理员身份运行，或改到用户目录下（例如 %s）", p, setupPathExample())
		}
	}
	if free, total := diskSpace(dataDir); total > 0 {
		const need = 1500 << 20
		if free < need {
			return fmt.Errorf("数据目录所在磁盘可用空间不足：需要约 1.5 GB，当前可用 %s", humanMB(free))
		}
	}
	return nil
}

// dataDirMigrationMu 串行化数据目录迁移，避免两次点击同时复制。
var dataDirMigrationMu sync.Mutex

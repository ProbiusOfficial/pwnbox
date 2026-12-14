package main

// 「专业设置」：将 qemuDir / qemuBios / proxyBind / daemonAddr 这几项覆盖配置暴露给用户。
//
// 设计取舍：这些参数直接决定 QEMU 命令行与本地服务端口，配置错误将导致沙箱无法启动或
// 无法连接本地服务，因此不置于常规设置页，而是收进需先确认风险的独立弹窗，常规设置页仅保留入口。
// 后端职责有三项：返回「覆盖值与实际生效值」（留空时用户亦可判断实际行为）、
// 保存前执行硬校验、daemon 地址变更时切换实例（失败自动回滚）。

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// AdvancedSettingsView 是专业设置弹窗的数据模型：
// 前四个是用户可编辑的覆盖项，其余是只读的「实际生效值」与路径信息。
type AdvancedSettingsView struct {
	QemuDir    string `json:"qemuDir"`
	QemuBios   string `json:"qemuBios"`
	ProxyBind  string `json:"proxyBind"`
	DaemonAddr string `json:"daemonAddr"`

	EffectiveQemu   string `json:"effectiveQemu"`
	EffectiveBios   string `json:"effectiveBios"`
	EffectiveProxy  string `json:"effectiveProxy"`
	EffectiveDaemon string `json:"effectiveDaemon"`
	DataDir         string `json:"dataDir"`
	InstallDir      string `json:"installDir"`
	SettingsPath    string `json:"settingsPath"`
}

// AdvancedSettings 读取当前覆盖值 + 实际生效值。只读。
func (a *App) AdvancedSettings() AdvancedSettingsView {
	s := loadSettings()
	exe, _ := os.Executable()
	v := AdvancedSettingsView{
		QemuDir:         s.QemuDir,
		QemuBios:        s.QemuBios,
		ProxyBind:       s.ProxyBind,
		DaemonAddr:      s.DaemonAddr,
		EffectiveProxy:  strings.TrimSpace(s.ProxyBind),
		EffectiveDaemon: daemonAddress(),
		DataDir:         currentDataDir(),
	}
	if exe != "" {
		v.InstallDir = defaultInstallDir()
	}
	if v.EffectiveProxy == "" {
		v.EffectiveProxy = "127.0.0.1"
	}
	for _, path := range settingsCandidates() {
		if _, err := os.Stat(path); err == nil {
			v.SettingsPath = path
			break
		}
	}
	// 生效 QEMU：先从候选目录里找可执行文件，再找固件目录（与 runtime/pkg/paths 同序）
	if dir := qemuExecutableDir(exe); dir != "" {
		v.EffectiveQemu = dir
	}
	v.EffectiveBios = qemuBiosDir(exe)
	return v
}

// SaveAdvancedSettings 校验并保存；改了 daemon 地址就顺带把 daemon 切过去。
func (a *App) SaveAdvancedSettings(in AdvancedSettingsView) error {
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()

	qemuDir := strings.TrimSpace(in.QemuDir)
	qemuBios := strings.TrimSpace(in.QemuBios)
	proxyBind := strings.TrimSpace(in.ProxyBind)
	daemonAddr := strings.TrimSpace(in.DaemonAddr)

	if err := validateQemuDir(qemuDir); err != nil {
		return err
	}
	if err := validateQemuBios(qemuBios); err != nil {
		return err
	}
	if err := validateProxyBind(proxyBind); err != nil {
		return err
	}
	if err := validateDaemonAddr(daemonAddr); err != nil {
		return err
	}

	var prev appSettings
	if err := updateSettings(func(next *appSettings) error {
		prev = *next
		next.QemuDir = qemuDir
		next.QemuBios = qemuBios
		next.ProxyBind = proxyBind
		next.DaemonAddr = daemonAddr
		return nil
	}); err != nil {
		return fmt.Errorf("写入设置失败：%w", err)
	}

	// QEMU 相关项在下一次启动虚拟机时生效（runtime 每次启动都会重新解析），此处仅作提示。
	// daemon 地址不同：地址变更后仍连接旧实例，会导致界面显示与实际运行不一致，
	// 因此必须立即切换；切换失败则回滚配置，避免留下「已保存但无法连接」的状态。
	if prev.DaemonAddr == daemonAddr {
		return nil
	}
	oldAddr := effectiveDaemonAddrWith(prev)
	if _, err := os.Stat(filepath.Join(currentDataDir(), "run", "admin.token")); err == nil {
		if err := stopDaemonUsingRuntime(currentDataDir(), oldAddr); err != nil {
			logAppError("切换 daemon 地址前停止旧 daemon 失败：" + err.Error())
		}
		for i := 0; i < 20 && daemonAddrInUseAt(oldAddr); i++ {
			time.Sleep(200 * time.Millisecond)
		}
	}
	a.resetDaemonCache()
	if err := a.ensureDaemonLocked(); err != nil {
		_ = updateSettings(func(next *appSettings) error {
			next.QemuDir = prev.QemuDir
			next.QemuBios = prev.QemuBios
			next.ProxyBind = prev.ProxyBind
			next.DaemonAddr = prev.DaemonAddr
			return nil
		})
		a.resetDaemonCache()
		_ = a.ensureDaemonLocked()
		return fmt.Errorf("新地址 %s 启动失败，已回滚到原来的设置：%w", daemonAddress(), err)
	}
	return nil
}

// ResetAdvancedSettings 清空全部覆盖项（回到自动探测）。
func (a *App) ResetAdvancedSettings() error {
	return a.SaveAdvancedSettings(AdvancedSettingsView{})
}

// effectiveDaemonAddrWith 按「给定配置」推导 daemon 地址，用于回滚前先拿到旧地址。
func effectiveDaemonAddrWith(s appSettings) string {
	if v := strings.TrimSpace(s.DaemonAddr); v != "" {
		return v
	}
	if addr := readDaemonAddrFile(); addr != "" {
		return addr
	}
	return defaultDaemonAddr
}

// ---------- 校验 ----------

func validateQemuDir(dir string) error {
	if dir == "" {
		return nil
	}
	if err := rejectQemuHostilePath(dir, "QEMU 目录"); err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("QEMU 目录不存在或不是目录：%s", dir)
	}
	if found := qemuExecutableDirIn(dir); found == "" {
		return fmt.Errorf("这个目录里没有 %s：%s\n请选 QEMU 安装目录下的 bin（或包含可执行文件的目录）", qemuExecutableGlob(), dir)
	}
	return nil
}

func validateQemuBios(dir string) error {
	if dir == "" {
		return nil
	}
	if err := rejectQemuHostilePath(dir, "固件目录"); err != nil {
		return err
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("固件目录不存在或不是目录：%s", dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "bios-256k.bin")); err != nil {
		return fmt.Errorf("所选目录缺少 bios-256k.bin：%s\n该文件通常位于 QEMU 安装目录下的 share（或 share\\qemu）", dir)
	}
	return nil
}

// rejectQemuHostilePath QEMU 以逗号分隔 -drive/-fsdev 子选项，含逗号或双引号的路径会被解析为无效参数，
// 因此在保存配置前提前拒绝。
func rejectQemuHostilePath(p, what string) error {
	if strings.ContainsAny(p, ",\"") {
		return fmt.Errorf("%s 不能包含英文逗号或双引号（QEMU 参数解析会失败）：%s", what, p)
	}
	return nil
}

func validateProxyBind(value string) error {
	if value == "" {
		return nil
	}
	if net.ParseIP(value) == nil {
		return fmt.Errorf("代理绑定地址必须是 IP（如 127.0.0.1 或 0.0.0.0）：%s", value)
	}
	return nil
}

// validateDaemonAddr 与 runtime 侧 validateLoopbackTCPAddr 保持一致：只允许回环地址。
func validateDaemonAddr(addr string) error {
	if addr == "" {
		return nil
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("地址要写成 IP:端口（如 127.0.0.1:19735）：%s", addr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("地址里的主机必须是 IP，不能用主机名：%s", addr)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("daemon 只允许监听回环地址（127.0.0.1 / ::1），否则本机会被局域网访问：%s", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return fmt.Errorf("端口不合法：%s", addr)
	}
	return nil
}

// ---------- 生效值探测（与 runtime/pkg/paths 同序，只用于展示） ----------

func qemuExecutableDir(exe string) string {
	for _, dir := range qemuSearchDirs(exe) {
		if qemuExecutableDirIn(dir) != "" {
			return dir
		}
	}
	return ""
}

func qemuExecutableDirIn(dir string) string {
	for _, name := range qemuExecutableNames() {
		if isExecutableFile(filepath.Join(dir, name)) {
			return dir
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, qemuExecutableGlob())); len(matches) > 0 {
		for _, match := range matches {
			if isExecutableFile(match) {
				return dir
			}
		}
	}
	return ""
}

// qemuBiosDir 返回实际会被 -L 使用的固件目录。
func qemuBiosDir(exe string) string {
	s := loadSettings()
	if v := strings.TrimSpace(s.QemuBios); v != "" {
		if _, err := os.Stat(filepath.Join(v, "bios-256k.bin")); err == nil {
			return v
		}
	}
	for _, dir := range qemuSearchDirs(exe) {
		for _, cand := range []string{
			filepath.Join(dir, "..", "share", "qemu"),
			filepath.Join(dir, "..", "share"),
			filepath.Join(dir, "share"),
		} {
			clean := filepath.Clean(cand)
			if _, err := os.Stat(filepath.Join(clean, "bios-256k.bin")); err == nil {
				return clean
			}
		}
	}
	return ""
}

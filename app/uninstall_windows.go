//go:build windows

package main

// Windows 卸载实现。
//
// 按 Windows 安装器的通行做法来，不自己发明协议：
//
//  1. 唯一真源是注册表卸载项（HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox）。
//     「设置 → 应用 → 已安装的应用」读的就是这里；InstallLocation 与数据目录都记在这份记录里，
//     不再靠扫描/猜 5 个候选路径。
//  2. UninstallString 指向程序自身：pwnbox.exe --uninstall。NSIS、Inno Setup、MSI 也都是一个
//     exe（uninst.exe / unins000.exe / msiexec），没人靠现写 .cmd 卸载 —— 批处理在 chcp、
//     含空格/中文路径、UAC、杀软眼里都是麻烦，而且没法给用户一个正常的确认界面。
//  3. 程序无法删除自身（运行中的镜像被锁定），故清理由 %TEMP% 中的自我副本执行：父进程
//     退出后由该副本删除目录；副本本身按安装器惯例保留在 %TEMP%，下次启动时清理。
//
// 数据目录只在「注册表没有记录」时才让用户指定，且指定后仍要能验证是 pwnbox 的数据目录。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var uninstallRegKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox`

const (
	// regValueDataDir 是卸载项里的自定义值：记录「当前」数据目录。
	// 装在 Program Files 这类不可写目录、或用户后来迁移过数据目录时，
	// 卸载程序只认这一处记录，不猜路径。
	regValueDataDir = "PwnboxDataDir"
	// dataDirMarker 放在数据目录里，用来验证「这个目录确实是 pwnbox 的」。
	// 只在用户手工指定目录、或记录过期时才需要 —— 删除前多一道确认，代价极小。
	dataDirMarker = ".pwnbox-data"
	// legacy* are leftovers from v0.1.2 (a generated batch file plus sidecar text records).
	// This build never writes .cmd files: the uninstaller is the exe itself.
	// If a .cmd ever has to be emitted again, keep its CONTENT pure ASCII -- mixing
	// non-ASCII text into a batch file makes cmd.exe desync its buffer after chcp,
	// printing "not recognized as an internal or external command" and silently
	// skipping lines. All localized text belongs in the app UI, not in the script.
	legacyUninstallScript = "uninstall.cmd"
	legacyInstallSidecar  = "pwnbox-data-dir.txt"
	legacyRoamingInstall  = "install-dir.txt"
	legacyRoamingData     = "data-dir.txt"
)

// userConfigDir 抽成变量：测试里要指到临时目录，否则跑一次单测就在真实的
// %APPDATA%\pwnbox 里留下垃圾。
var userConfigDir = os.UserConfigDir

// ---------- 注册（安装 / 迁移后同步） ----------

// registerInstall 同步注册表卸载项 + 数据目录标记，并清掉旧版遗留的脚本/记录文件。
// 安装/迁移时走完整版（顺带算一次占用体积）。
func registerInstall(dir, dataDir string) error {
	return registerInstallEx(dir, dataDir, true)
}

// syncInstallRegistration 是「每次启动刷新记录」用的轻量版：不算体积。
func syncInstallRegistration(dir, dataDir string) {
	_ = registerInstallEx(dir, dataDir, false)
}

func registerInstallEx(dir, dataDir string, withSize bool) error {
	dir = resolveInstallDir(dir)
	if dir == "" {
		return errors.New("无法定位安装目录")
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = currentDataDir()
	}
	dataDir = filepath.Clean(dataDir)

	cleanupLegacyUninstallArtifacts(dir)
	if dataDir != "" {
		writeOwnershipMarker(dir, dataDir)
	}
	return writeUninstallEntry(dir, dataDir, withSize)
}

// cleanupLegacyUninstallArtifacts 删除旧版本生成的 uninstall.cmd 与几处 sidecar 文本记录。
// 只删我们自己造的文件名，不碰目录里其它东西。
func cleanupLegacyUninstallArtifacts(dir string) {
	for _, p := range []string{
		filepath.Join(dir, legacyUninstallScript),
		filepath.Join(dir, legacyInstallSidecar),
	} {
		_ = os.Remove(p)
	}
	if base := userPwnboxDir(); base != "" {
		_ = os.Remove(filepath.Join(base, legacyRoamingInstall))
		_ = os.Remove(filepath.Join(base, legacyRoamingData))
	}
}

// writeOwnershipMarker 在数据目录里落一个归属标记。
// 它不是卸载时找目录的线索（线索在注册表），只是删除前「这里真是我的」的证据。
func writeOwnershipMarker(dir, dataDir string) {
	if dataDir == "" {
		return
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return
	}
	marker := fmt.Sprintf(`{"marker":"pwnbox-data","version":%q,"dataDir":%q,"installDir":%q,"updated":%q}`+"\n",
		appVersion, dataDir, dir, time.Now().Format(time.RFC3339))
	_ = os.WriteFile(filepath.Join(dataDir, dataDirMarker), []byte(marker), 0o644)
}

// writeUninstallEntry 写「设置 → 应用」里的那一条。
// 数值名与含义全部按 Windows 的约定来，不自造字段（自定义值只多一个 PwnboxDataDir）。
func writeUninstallEntry(dir, dataDir string, withSize bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	exe := filepath.Join(dir, appExeName())
	values := map[string]string{
		"DisplayName":     "pwnbox",
		"DisplayVersion":  appVersion,
		"Publisher":       "探姬",
		"DisplayIcon":     exe + ",0",
		"InstallLocation": dir,
		// 卸载由程序自身完成，和 NSIS/Inno 的 uninst.exe 是同一思路。
		"UninstallString":      `"` + exe + `" --uninstall`,
		"QuietUninstallString": `"` + exe + `" --uninstall --quiet`,
		regValueDataDir:        dataDir,
	}
	for name, val := range values {
		if err := k.SetStringValue(name, val); err != nil {
			return err
		}
	}
	if dataDir == "" {
		_ = k.DeleteValue(regValueDataDir)
	}
	for _, dw := range []string{"NoModify", "NoRepair"} {
		if err := k.SetDWordValue(dw, 1); err != nil {
			return err
		}
	}
	// 估算占用体积，Windows 会显示在应用列表里（单位 KB）。
	// 只在安装/升级时扫一次：启动时刷新记录若也扫，每次开应用都要遍历 545MB 的镜像。
	if withSize {
		if size := dirSize(dir); size > 0 {
			_ = k.SetDWordValue("EstimatedSize", uint32(size/1024))
		}
	}
	return nil
}

// removeUninstallEntry 删除「设置 → 应用」里的那一条。
func removeUninstallEntry() error {
	return registry.DeleteKey(registry.CURRENT_USER, uninstallRegKey)
}

// registeredState 读注册表记录。exists 为 false 表示这台机器上没登记过
// （便携运行 / 从未通过安装向导部署），此时卸载只能靠用户指定数据目录。
func registeredState() (installDir, dataDir string, exists bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, uninstallRegKey, registry.QUERY_VALUE)
	if err != nil {
		return "", "", false
	}
	defer k.Close()
	if v, _, err := k.GetStringValue("InstallLocation"); err == nil && strings.TrimSpace(v) != "" {
		installDir = filepath.Clean(strings.TrimSpace(v))
	}
	if v, _, err := k.GetStringValue(regValueDataDir); err == nil && strings.TrimSpace(v) != "" {
		dataDir = filepath.Clean(strings.TrimSpace(v))
	}
	return installDir, dataDir, true
}

func uninstallEntryExists() bool {
	_, _, ok := registeredState()
	return ok
}

// refreshRegistrationIfInstalled 在应用启动时把记录刷一遍：
// 老版本留下的 UninstallString 还指向 .cmd，升级后第一次启动就该被纠正；
// 数据目录若在别处被改过，这里也会重新对齐。
func refreshRegistrationIfInstalled() {
	inst, data, exists := registeredState()
	if !exists {
		return // 便携运行：不往「已安装的应用」里塞条目
	}
	cur := installDir()
	if cur == "" || !samePath(inst, cur) {
		return // 记录指向另一个安装位置，别替别人改
	}
	if data == "" {
		data = currentDataDir()
	}
	syncInstallRegistration(cur, data)
}

// ---------- 卸载计划（结构定义见 uninstall_plan.go） ----------

// looksLikePwnboxData 判断目录是否确实是 pwnbox 的数据目录。
// 两个证据任选其一：有效的归属标记、initramfs 子目录。删目录前的最后一道闸。
func looksLikePwnboxData(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	if validOwnershipMarker(filepath.Join(dir, dataDirMarker)) {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "initramfs")); err == nil && st.IsDir() {
		return true
	}
	return false
}

// validOwnershipMarker 校验 .pwnbox-data 是归属标记文件本身，
// 而不是同名目录、空文件或指向别处的符号链接。
func validOwnershipMarker(path string) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > 64<<10 {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var m struct {
		Marker string `json:"marker"`
	}
	if json.Unmarshal(raw, &m) == nil && m.Marker == "pwnbox-data" {
		return true
	}
	// 兼容跨平台共享数据目录时由 Unix 端写入的 "install=<dir>" 标记。
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "install=")
}

// validatePurgeTarget 是递归删除前的硬安全闸：拒绝空路径、相对路径、卷根目录，
// 以及 Windows 系统目录、Program Files/ProgramData 根、用户配置根等关键目录。
func validatePurgeTarget(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("路径为空")
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) || clean == "." {
		return fmt.Errorf("拒绝操作非绝对路径: %s", path)
	}
	if filepath.Dir(clean) == clean {
		return fmt.Errorf("拒绝删除磁盘根目录: %s", clean)
	}
	if isProtectedDir(clean) {
		return fmt.Errorf("拒绝删除系统或用户根目录: %s", clean)
	}
	return nil
}

func isProtectedDir(clean string) bool {
	for _, env := range []string{
		"SystemRoot", "windir", "ProgramFiles", "ProgramFiles(x86)",
		"ProgramData", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP",
	} {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" && samePath(clean, v) {
			return true
		}
	}
	if v := strings.TrimSpace(os.Getenv("USERPROFILE")); v != "" && samePath(clean, filepath.Dir(v)) {
		return true // C:\Users
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" && samePath(clean, home) {
		return true
	}
	if configDir, err := userConfigDir(); err == nil && strings.TrimSpace(configDir) != "" && samePath(clean, configDir) {
		return true
	}
	if base := userPwnboxDir(); base != "" && samePath(clean, base) {
		return true
	}
	if winDir := strings.TrimSpace(os.Getenv("SystemRoot")); winDir != "" && isInside(winDir, clean) {
		return true
	}
	return false
}

func userPwnboxDir() string {
	if dir, err := userConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pwnbox")
	}
	return ""
}

// resolveInstallDir 兜底：调用方没给安装目录时用当前 exe 所在目录。
func resolveInstallDir(dir string) string {
	if strings.TrimSpace(dir) != "" {
		return filepath.Clean(dir)
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return ""
}

// UninstallPlan 给界面看的卸载预检结果。数据目录只有一个来源：注册表记录；
// 记录缺失时回落到设置文件（老版本没写注册表），再没有就交给用户指定。
func (a *App) UninstallPlan() UninstallPlan {
	inst, data, exists := registeredState()
	plan := UninstallPlan{InstallDir: installDir(), Portable: !exists}
	if plan.InstallDir == "" {
		plan.InstallDir = inst
	}
	switch {
	case data != "":
		plan.DataDir, plan.Source = data, "注册表卸载记录"
	case !exists:
		if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
			plan.DataDir, plan.Source = filepath.Clean(s.DataDir), "设置文件（旧版本未写注册表）"
		} else {
			plan.Source = "没有卸载记录（便携运行），数据目录需要你指定"
		}
	default:
		// 注册表项存在但缺 PwnboxDataDir（如旧版写入或记录损坏）：回落到设置文件。
		if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
			plan.DataDir, plan.Source = filepath.Clean(s.DataDir), "设置文件（注册表未记录数据目录）"
		} else {
			plan.Source = "卸载记录里没有数据目录"
		}
	}
	if plan.DataDir != "" {
		plan.Verified = looksLikePwnboxData(plan.DataDir)
		plan.Trusted = plan.Verified && validatePurgeTarget(plan.DataDir) == nil
		plan.DataInsideInstall = isInside(plan.InstallDir, plan.DataDir)
	}
	return plan
}

// isInside 判断 child 是否在 parent 里面（含相等）。
func isInside(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")
}

// PickUninstallDataDir 让用户手动指定数据目录（没有记录时的兜底）。
func (a *App) PickUninstallDataDir() (string, error) {
	dir, err := wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:                "选择 pwnbox 数据目录（包含 initramfs、run、images 子目录）",
		DefaultDirectory:     existingDir(currentDataDir()),
		CanCreateDirectories: false,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(dir), nil
}

// RunUninstaller 从设置页发起卸载：校验目录 → 拉起 %TEMP% 的清理副本 → 退出应用。
// dataDir 为空表示只删程序、保留数据。
func (a *App) RunUninstaller(dataDir string) error {
	dir := installDir()
	if dir == "" {
		return errors.New("无法定位安装目录")
	}
	dataDir = strings.TrimSpace(dataDir)
	purgeData := false
	if dataDir != "" {
		clean := filepath.Clean(dataDir)
		if err := validatePurgeTarget(clean); err != nil {
			return err
		}
		if !looksLikePwnboxData(clean) {
			return fmt.Errorf("未在该目录检测到 pwnbox 标记（%s 或 initramfs\\），已中止：%s\n如确认该目录为数据目录，请选择包含 initramfs\\ 的层级", dataDirMarker, clean)
		}
		if samePath(clean, dir) {
			return errors.New("数据目录与安装目录是同一个，请留空（只删程序）或分别指定")
		}
		purgeData, dataDir = true, clean
	}
	// 先优雅停容器与 VM（避免强杀 QEMU 写坏要保留的 qcow2），剩余占锁进程由清理副本兜底结束。
	gracefulReleaseSandbox(20 * time.Second)
	if err := spawnPurgeHelper(dir, dataDir, purgeData, os.Getpid(), false); err != nil {
		return err
	}
	// 让前端把提示显示完再退出：这个进程不退出，安装目录里的 exe 就删不掉。
	go func() {
		time.Sleep(800 * time.Millisecond)
		wailsRuntime.Quit(a.ctx)
	}()
	return nil
}

// ---------- 命令行入口 ----------
//
// 三种身份共用同一个 exe：
//
//	pwnbox.exe --uninstall [--quiet]                 用户在「设置 → 应用」里点卸载
//	pwnbox.exe --uninstall --data=<dir> --yes        设置页里已确认过，不再重复弹窗
//	pwnbox.exe --purge --install=<dir> --data=<dir> --wait=<pid>   %TEMP% 里的清理副本

// handleUninstallArgs 在 Wails 初始化前处理卸载相关命令行，返回 (是否已处理, 退出码)。
func handleUninstallArgs(args []string) (bool, int) {
	if hasFlag(args, "purge") {
		return true, runPurge(args)
	}
	if hasFlag(args, "uninstall") {
		return true, runUninstallCommand(args)
	}
	return false, 0
}

// runUninstallCommand 是 UninstallString 的入口：用系统对话框确认一次，然后交给清理副本。
func runUninstallCommand(args []string) int {
	quiet := hasFlag(args, "quiet")
	dir := parseFlagValue(args, "install")
	if dir == "" {
		dir = resolveInstallDir("")
	}
	if dir == "" {
		if !quiet {
			messageBox("卸载 pwnbox", "无法定位程序目录，卸载已中止。", mbOK|mbIconError)
		}
		return 2
	}
	if err := validatePurgeTarget(dir); err != nil {
		if !quiet {
			messageBox("卸载 pwnbox", err.Error(), mbOK|mbIconError)
		}
		return 2
	}

	_, data, exists := registeredState()
	trusted := looksLikePwnboxData(data) && validatePurgeTarget(data) == nil
	purgeData := false

	// 已经确认过的路径（设置页传下来的、或管理员脚本）直接照做，不再问一遍，
	// 但仍须通过路径安全闸与归属校验，防止 --data= / 相对路径 / 系统目录被当成数据目录删除。
	if explicit := parseFlagValue(args, "data"); explicit != "" && hasFlag(args, "yes") {
		if err := validatePurgeTarget(explicit); err != nil {
			if !quiet {
				messageBox("卸载 pwnbox", err.Error(), mbOK|mbIconError)
			}
			return 2
		}
		if samePath(explicit, dir) {
			if !quiet {
				messageBox("卸载 pwnbox", "数据目录不能与程序目录相同，已中止。", mbOK|mbIconError)
			}
			return 2
		}
		if st, err := os.Stat(explicit); err == nil && (!st.IsDir() || !looksLikePwnboxData(explicit)) {
			if !quiet {
				messageBox("卸载 pwnbox", "指定目录未通过 pwnbox 数据目录校验，已中止："+explicit, mbOK|mbIconError)
			}
			return 2
		}
		data, purgeData = explicit, true
		quiet = true
	}

	if !quiet {
		if !exists {
			answer := messageBox("卸载 pwnbox",
				fmt.Sprintf("没有找到安装记录（可能是便携运行）。\n\n将只删除程序目录：\n%s\n\n如果还有数据目录，请稍后手动删除。\n\n继续卸载？", dir),
				mbYesNo|mbIconWarning|mbTopMost|mbSetForeground)
			if answer != idYes {
				return 1
			}
		} else if data == "" {
			answer := messageBox("卸载 pwnbox",
				fmt.Sprintf("将删除程序目录：\n%s\n\n没有记录数据目录，数据需要你稍后手动删除。\n\n继续卸载？", dir),
				mbYesNo|mbIconWarning|mbTopMost|mbSetForeground)
			if answer != idYes {
				return 1
			}
		} else {
			note := ""
			if !trusted {
				note = "\n\n（未在该目录检测到 pwnbox 标记，记录可能已过期；如不确定，建议选择「否」以保留数据）"
			}
			answer := messageBox("卸载 pwnbox",
				fmt.Sprintf("程序目录：\n%s\n\n数据目录：\n%s%s\n\n「是」= 连数据一起删（虚拟机磁盘、已导入镜像、做题文件，不可恢复）\n「否」= 保留数据，只删程序\n「取消」= 什么都不做",
					dir, data, note),
				mbYesNoCancel|mbIconWarning|mbTopMost|mbSetForeground)
			switch answer {
			case idYes:
				if err := validatePurgeTarget(data); err != nil || samePath(data, dir) {
					msg := "数据目录未通过安全检查，已中止。"
					if err != nil {
						msg = err.Error()
					}
					messageBox("卸载 pwnbox", msg, mbOK|mbIconError)
					return 2
				}
				purgeData = true
			case idNo:
				purgeData = false
			default:
				return 1
			}
		}
	}

	gracefulReleaseSandbox(20 * time.Second)
	if err := spawnPurgeHelper(dir, data, purgeData, os.Getpid(), quiet); err != nil {
		if !quiet {
			messageBox("卸载失败", err.Error(), mbOK|mbIconError)
		}
		return 1
	}
	return 0
}

// gracefulReleaseSandbox 在限定时间内尝试优雅停止容器与 VM；守护进程卡死时不阻塞卸载。
func gracefulReleaseSandbox(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		(&App{}).releaseSandbox()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// runPurge 是清理副本的主体：等父进程退出 → 停沙箱进程 → 删程序目录 → 删数据目录（可选）→ 清记录。
func runPurge(args []string) int {
	dir := parseFlagValue(args, "install")
	data := parseFlagValue(args, "data")
	quiet := hasFlag(args, "quiet")
	waitPID, _ := strconv.ParseUint(parseFlagValue(args, "wait"), 10, 32)

	if dir == "" {
		if !quiet {
			messageBox("卸载失败", "缺少程序目录参数，卸载已中止。", mbOK|mbIconError)
		}
		return 2
	}
	if err := validatePurgeTarget(dir); err != nil {
		if !quiet {
			messageBox("卸载失败", err.Error(), mbOK|mbIconError)
		}
		return 2
	}
	if waitPID > 0 {
		waitPIDGoneOK(uint32(waitPID), 120*time.Second)
	}
	cleanStaleHelpers()
	// 无论入口是设置页、控制面板卸载还是直接 --purge，都在这里确保 runtime / 本应用 QEMU
	// 已退出，释放 runtime_windows_amd64.exe 与 vms\*.qcow2 的文件锁。
	stopSandboxProcesses()

	var problems []string
	deleted := []string{}

	// 先删程序目录：还开着另一个实例时它会失败，此时数据原封不动，
	// 用户能「退出应用后再试一次」，而不是「数据没了、程序还在」。
	installErr := removeDirWithRetry(dir, 90*time.Second)
	if installErr != nil {
		problems = append(problems, fmt.Sprintf("程序目录未删干净：%s\n  %v\n  （如果 pwnbox 还开着，请退出后再运行卸载）", dir, installErr))
	} else {
		deleted = append(deleted, dir)
		if err := removeInstallShortcuts(dir); err != nil {
			problems = append(problems, fmt.Sprintf("快捷方式未能完全清理：%v", err))
		}
	}

	// 程序目录删掉了，才轮到数据目录（数据在程序目录里面或已不存在时这里已经是空操作）。
	if data != "" && installErr == nil {
		switch {
		case samePath(data, dir):
			// 与程序目录相同，已随上面一并删除
		case dirNotExist(data):
			// 已不存在（例如位于程序目录内被连带删除），无需重复删除或误报校验失败
		case validatePurgeTarget(data) != nil || !looksLikePwnboxData(data):
			problems = append(problems, fmt.Sprintf("数据目录未通过归属/安全检查，已跳过（如确认无用请手动删除）：%s", data))
		default:
			if err := removeDirWithRetry(data, 60*time.Second); err != nil {
				problems = append(problems, fmt.Sprintf("数据目录未删干净：%s\n  %v", data, err))
			} else {
				deleted = append(deleted, data)
			}
		}
	} else if data != "" {
		problems = append(problems, fmt.Sprintf("程序目录没删掉，数据目录按约定保留未动：%s", data))
	}

	// 仅在卸载对象与登记记录一致时才清理注册表与 %APPDATA%\pwnbox，
	// 避免误删另一份安装的记录与配置（隔离目录中的卸载测试同样依赖此判断）。
	if regInstall, _, exists := registeredState(); exists && (regInstall == "" || samePath(regInstall, dir)) {
		if err := removeUninstallEntry(); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			problems = append(problems, "注册表卸载项未能删除")
		}
		if base := userPwnboxDir(); base != "" && strings.EqualFold(filepath.Base(base), "pwnbox") {
			_ = os.RemoveAll(base) // settings.json 与旧 sidecar 一起清掉
		}
	}

	if !quiet {
		msg := "pwnbox 已卸载。\n\n已删除：\n  " + strings.Join(deleted, "\n  ")
		if len(problems) > 0 {
			msg += "\n\n需要注意：\n  " + strings.Join(problems, "\n  ")
		}
		msg += "\n\n（卸载程序自身留在 %TEMP%，系统会定期清理；下次运行会自动删除旧副本。）"
		flags := uint32(mbOK | mbIconInformation | mbTopMost)
		if len(problems) > 0 {
			flags = mbOK | mbIconWarning | mbTopMost
		}
		messageBox("卸载 pwnbox", msg, flags)
	}
	if len(problems) > 0 {
		return 1
	}
	return 0
}

// spawnPurgeHelper 把自身复制到 %TEMP% 再拉起：运行中的 exe 删不掉自己，
// 这是安装器的通行做法（Inno 的 _iu*.tmp、NSIS 的 $TEMP 副本同理）。
func spawnPurgeHelper(dir, data string, purgeData bool, waitPID int, quiet bool) error {
	if err := validatePurgeTarget(dir); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	copyPath := filepath.Join(os.TempDir(), fmt.Sprintf("pwnbox-uninstall-%d.exe", time.Now().UnixNano()))
	if err := copyFile(self, copyPath, 0o755); err != nil {
		return fmt.Errorf("准备卸载组件失败: %w", err)
	}
	args := []string{
		"--purge",
		"--install=" + dir,
		"--wait=" + strconv.Itoa(waitPID),
	}
	if purgeData && data != "" {
		args = append(args, "--data="+data)
	}
	if quiet {
		args = append(args, "--quiet")
	}
	cmd := exec.Command(copyPath, args...)
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = procAttrs(true)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(copyPath)
		return fmt.Errorf("启动卸载组件失败: %w", err)
	}
	_ = cmd.Process.Release()
	return nil
}

// cleanStaleHelpers 清掉上一次留在 %TEMP% 的卸载副本（当前这份跳过）。
func cleanStaleHelpers() {
	self, _ := os.Executable()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "pwnbox-uninstall-*.exe"))
	if err != nil {
		return
	}
	for _, m := range matches {
		if self != "" && samePath(m, self) {
			continue
		}
		_ = os.Remove(m)
	}
}

func currentDaemonOwnedAndRunning() bool {
	return daemonOwnedAndRunningAt(currentDataDir())
}

func daemonOwnedAndRunningAt(home string) bool {
	_, ok := daemonPIDForHome(home)
	return ok
}

func currentDaemonPID() (int, bool) {
	return daemonPIDForHome(currentDataDir())
}

func daemonPIDForHome(home string) (int, bool) {
	home = strings.TrimSpace(home)
	if home == "" {
		return 0, false
	}
	pidPath := filepath.Join(home, "run", "pwnbox-daemon.pid")
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !daemonPIDProcessMatches(pid, pidPath) {
		return 0, false
	}
	return pid, true
}

func currentDaemonPIDMatches(pid int) bool {
	home := strings.TrimSpace(currentDataDir())
	if home == "" || pid <= 0 {
		return false
	}
	return daemonPIDProcessMatches(pid, filepath.Join(home, "run", "pwnbox-daemon.pid"))
}

func daemonPIDProcessMatches(pid int, pidPath string) bool {
	image, ok := processImagePathWindows(pid)
	if !ok || !strings.EqualFold(filepath.Base(image), runtimeFileName()) {
		return false
	}
	start, ok := processStartTimeWindows(pid)
	if !ok {
		return false
	}
	info, err := os.Stat(pidPath)
	if err != nil {
		return false
	}
	const tolerance = 15 * time.Second
	return !start.Before(info.ModTime().Add(-tolerance)) && !start.After(info.ModTime().Add(tolerance))
}

func daemonProcessSnapshotMatches(pid int, image string, started time.Time) bool {
	if pid <= 0 || image == "" || started.IsZero() {
		return false
	}
	currentImage, ok := processImagePathWindows(pid)
	if !ok || !samePath(currentImage, image) {
		return false
	}
	currentStart, ok := processStartTimeWindows(pid)
	return ok && currentStart.Equal(started)
}

// stopSandboxProcesses 只结束当前 PWNBOX_HOME 所属的 daemon/QEMU。
// 不再按 runtime 文件名全局 taskkill，也不把任意端口 listener 当成自己的实例。
func stopSandboxProcesses() error {
	return stopSandboxProcessesAt(currentDataDir(), daemonAddress())
}

func stopSandboxProcessesAt(home, addr string) error {
	qemuPIDs := pwnboxQEMUPIDsForHome(home)
	daemonPID, daemonOwned := daemonPIDForHome(home)
	var daemonImage string
	var daemonStarted time.Time
	if daemonOwned {
		daemonImage, _ = processImagePathWindows(daemonPID)
		daemonStarted, _ = processStartTimeWindows(daemonPID)
	}
	var firstErr error
	if err := stopDaemonUsingRuntime(home, addr); err != nil {
		firstErr = err
	}
	for _, pid := range qemuPIDs {
		if !isOwnedQEMUProcessForHome(pid, nil, "", home) {
			continue
		}
		if err := killWindowsPID(int(pid)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if daemonOwned && daemonProcessSnapshotMatches(daemonPID, daemonImage, daemonStarted) {
		if err := killWindowsPID(daemonPID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, pid := range pwnboxQEMUPIDsForHome(home) {
		if err := killWindowsPID(int(pid)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !sandboxProcessesRunningAt(home) {
			return firstErr
		}
		time.Sleep(200 * time.Millisecond)
	}
	if firstErr != nil {
		return fmt.Errorf("PWNBOX_HOME %s 的 daemon 或 QEMU 仍未退出：%w", home, firstErr)
	}
	return fmt.Errorf("PWNBOX_HOME %s 的 daemon 或 QEMU 仍未退出", home)
}

// stopDaemonUsingRuntime 复用 runtime daemon stop 的 PID 复用校验；命令有上下文超时。
func stopDaemonUsingRuntime(home, addr string) error {
	rt, err := runtimePath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rt, "daemon", "stop")
	cmd.Env = runtimeEnvFor(map[string]string{"PWNBOX_HOME": home, "PWNBOX_ADDR": addr})
	cmd.SysProcAttr = procAttrs(true)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("daemon stop 超时：%w", ctx.Err())
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(msg), "daemon not running") {
			return nil
		}
		if msg != "" {
			return fmt.Errorf("daemon stop: %w: %s", err, msg)
		}
		return fmt.Errorf("daemon stop: %w", err)
	}
	return nil
}

func pwnboxQEMUPIDs() []uint32 {
	return pwnboxQEMUPIDsForHome(currentDataDir())
}

func pwnboxQEMUPIDsForHome(home string) []uint32 {
	seen := map[uint32]bool{}
	for _, pid := range pwnboxStateQEMUPIDsForHome(home) {
		seen[pid] = true
	}
	for _, pid := range qemuPIDsByCommandLineForHome(home) {
		if isOwnedQEMUProcessForHome(pid, nil, "", home) {
			seen[pid] = true
		}
	}
	out := make([]uint32, 0, len(seen))
	for pid := range seen {
		out = append(out, pid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

type windowsVMState struct {
	PID        int       `json:"pid"`
	QEMUBinary string    `json:"qemu_binary"`
	DiskPath   string    `json:"disk_path"`
	StartedAt  time.Time `json:"started_at"`
}

// pwnboxStateQEMUPIDs 只读当前 home 的 vms/*.json，并对 PID 做 QEMU 身份、
// 启动时间及状态路径校验，防止 PID 复用后误杀其它实例。
func pwnboxStateQEMUPIDs() []uint32 {
	return pwnboxStateQEMUPIDsForHome(currentDataDir())
}

func pwnboxStateQEMUPIDsForHome(home string) []uint32 {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(home, "vms", "*.json"))
	var out []uint32
	seen := map[uint32]bool{}
	for _, statePath := range matches {
		raw, err := os.ReadFile(statePath)
		if err != nil {
			continue
		}
		var state windowsVMState
		if json.Unmarshal(raw, &state) != nil || state.PID <= 0 || state.PID > math.MaxUint32 {
			continue
		}
		pid := uint32(state.PID)
		if seen[pid] || !isOwnedQEMUProcessForHome(pid, &state, statePath, home) {
			continue
		}
		seen[pid] = true
		out = append(out, pid)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func isQEMUProcess(pid uint32) bool {
	image, ok := processImagePathWindows(int(pid))
	return ok && strings.HasPrefix(strings.ToLower(filepath.Base(image)), "qemu-system-")
}

func isOwnedQEMUProcess(pid uint32, state *windowsVMState, statePath string) bool {
	return isOwnedQEMUProcessForHome(pid, state, statePath, currentDataDir())
}

func isOwnedQEMUProcessForHome(pid uint32, state *windowsVMState, statePath, home string) bool {
	if !isQEMUProcess(pid) {
		return false
	}
	image, _ := processImagePathWindows(int(pid))
	if state != nil {
		if strings.TrimSpace(state.QEMUBinary) != "" && !samePath(image, state.QEMUBinary) {
			return false
		}
		start, ok := processStartTimeWindows(int(pid))
		if !ok {
			return false
		}
		if !state.StartedAt.IsZero() && start.Before(state.StartedAt.Add(-15*time.Second)) {
			return false
		}
		if info, err := os.Stat(statePath); err == nil && start.After(info.ModTime().Add(15*time.Second)) {
			return false
		}
	}
	cmdline, ok := qemuCommandLine(int(pid))
	if !ok || !commandLineContainsPath(cmdline, home) {
		return false
	}
	if state != nil && strings.TrimSpace(state.DiskPath) != "" &&
		!commandLineContainsPath(cmdline, state.DiskPath) && !commandLineContainsPath(cmdline, home) {
		return false
	}
	return true
}

func commandLineContainsPath(commandLine, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	commandLine = strings.ToLower(strings.ReplaceAll(commandLine, "/", "\\"))
	value = strings.ToLower(strings.ReplaceAll(filepath.Clean(value), "/", "\\"))
	for start := 0; start < len(commandLine); {
		idx := strings.Index(commandLine[start:], value)
		if idx < 0 {
			return false
		}
		idx += start
		end := idx + len(value)
		if end == len(commandLine) || strings.ContainsRune("\\/ ,\"'", rune(commandLine[end])) {
			return true
		}
		start = idx + 1
	}
	return false
}

func qemuCommandLine(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	script := fmt.Sprintf(`(Get-CimInstance Win32_Process -Filter "ProcessId = %d").CommandLine`, pid)
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = procAttrs(true)
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	line := strings.TrimSpace(string(out))
	return line, line != ""
}

func processImagePathWindows(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil || code != 259 {
		return "", false
	}
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return "", false
	}
	return windows.UTF16ToString(buf[:size]), true
}

func processStartTimeWindows(pid int) (time.Time, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, false
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, creation.Nanoseconds()), true
}

// qemuPIDsByCommandLine 只兜底寻找命令行明确包含当前 PWNBOX_HOME 的 QEMU；
// 不再使用所有实例共有的 gamebox/agent 特征。
func qemuPIDsByCommandLine() []uint32 {
	return qemuPIDsByCommandLineForHome(currentDataDir())
}

func qemuPIDsByCommandLineForHome(home string) []uint32 {
	home = strings.TrimSpace(home)
	if home == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	script := `Get-CimInstance Win32_Process -Filter "Name LIKE 'qemu-system-%'" | ` +
		`Where-Object { $_.CommandLine -and $_.CommandLine.IndexOf($env:PWNBOX_QEMU_HOME, [System.StringComparison]::OrdinalIgnoreCase) -ge 0 } | ` +
		`ForEach-Object { $_.ProcessId }`
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "PWNBOX_QEMU_HOME="+home)
	cmd.SysProcAttr = procAttrs(true)
	out, err := cmd.Output()
	if err != nil || ctx.Err() != nil {
		return nil
	}
	var pids []uint32
	for _, line := range strings.Split(string(out), "\n") {
		if pid, err := strconv.ParseUint(strings.TrimSpace(line), 10, 32); err == nil && pid > 0 {
			pids = append(pids, uint32(pid))
		}
	}
	return pids
}

func killWindowsPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	if _, ok := processImagePathWindows(pid); !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "taskkill", "/f", "/t", "/pid", strconv.Itoa(pid))
	cmd.SysProcAttr = procAttrs(true)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return fmt.Errorf("taskkill pid %d 超时：%w", pid, ctx.Err())
	}
	if err != nil {
		if _, alive := processImagePathWindows(pid); alive {
			return fmt.Errorf("taskkill pid %d: %w: %s", pid, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func dirNotExist(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// removeDirWithRetry 反复尝试删除：Windows 上文件句柄释放有延迟，
// 一次性 RemoveAll 失败很常见，重试到超时再报错。
func removeDirWithRetry(path string, timeout time.Duration) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	if err := validatePurgeTarget(path); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		// 目录已经不在了也算成功（可能被父目录连带删掉）
		if dirNotExist(path) {
			return nil
		}
		lastErr = os.RemoveAll(path)
		if lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(400 * time.Millisecond)
	}
}

// ---------- 参数与对话框 ----------

func hasFlag(args []string, name string) bool {
	prefix := "--" + strings.ToLower(name)
	for _, a := range args {
		a = strings.ToLower(unquoteOuter(a))
		if a == prefix {
			return true
		}
		// --name=值 形式也算带上这个开关（--purge=true 之类不常见，但别误判）
		if strings.HasPrefix(a, prefix+"=") {
			if v := strings.TrimPrefix(a, prefix+"="); v != "false" && v != "0" {
				return true
			}
		}
	}
	return false
}

// parseFlagValue 取 --name=值。路径里可能带空格、结尾反斜杠，
// Go 会按 CommandLineToArgvW 规则加引号，这里剥掉单层外层引号再取值。
// 注意：空值（--data=）必须返回 ""，不能经 filepath.Clean 变成 "." 误删当前目录。
func parseFlagValue(args []string, name string) string {
	prefix := "--" + strings.ToLower(name) + "="
	for _, a := range args {
		a = unquoteOuter(a)
		if len(a) < len(prefix) || !strings.EqualFold(a[:len(prefix)], prefix) {
			continue
		}
		v := unquoteOuter(a[len(prefix):])
		if v == "" {
			return ""
		}
		return filepath.Clean(v)
	}
	return ""
}

var (
	user32DLL       = syscall.NewLazyDLL("user32.dll")
	procMessageBoxW = user32DLL.NewProc("MessageBoxW")
)

// MessageBox 按钮/图标常量（WinUser.h）
const (
	mbOK              = 0x00000000
	mbYesNo           = 0x00000004
	mbYesNoCancel     = 0x00000003
	mbIconError       = 0x00000010
	mbIconWarning     = 0x00000030
	mbIconInformation = 0x00000040
	mbTopMost         = 0x00040000
	mbSetForeground   = 0x00010000

	idYes = 6
	idNo  = 7
)

// messageBox 弹一个系统对话框并返回用户的选择。
// 卸载程序不启动 Wails（那不是卸载该干的事），所以这里直接用 Win32。
func messageBox(title, text string, flags uint32) int {
	t, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return 0
	}
	m, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return 0
	}
	ret, _, _ := procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(t)),
		uintptr(flags),
	)
	return int(int32(ret))
}

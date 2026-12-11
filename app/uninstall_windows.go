//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows/registry"
)

// appVersion 显示在"应用和功能"里的版本号，也是增量更新比对版本的基准。
// 发版时由构建命令注入，别在这里改：
//
//	wails build -ldflags "-X main.appVersion=0.1.2"
//
// 源码里保留 -dev 后缀，避免把本地开发版误认成正式版（更新检查会因此判定"已是最新"）。
var appVersion = "0.1.2-dev"

const uninstallRegKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox`

const (
	// uninstallDataDirFile 记录「当前」数据目录，放在安装目录里（跟着安装走）。
	// 以前安装时把 dataDir 硬编码进 uninstall.cmd：用户后来迁移了数据目录，
	// 卸载脚本仍会去删旧路径（甚至误删旧目录里别人的东西）。
	uninstallDataDirFile = "pwnbox-data-dir.txt"
	// dataDirMarker 放在数据目录里，是「这里确实是 pwnbox 数据目录」的铁证。
	// 卸载时先靠它确认目标；确认不了就让用户自己指路 —— 绝不靠猜路径去 rd /s /q。
	dataDirMarker = ".pwnbox-data"
	// 用户级记录：安装目录可能不可写（Program Files 场景），这两个文件放 %APPDATA%\pwnbox，
	// 永远可写、卸载脚本也永远读得到。
	roamingInstallFile = "install-dir.txt"
	roamingDataFile    = "data-dir.txt"
)

// registerInstall 写卸载脚本 + 标记文件 + 注册 Windows 卸载项（当前用户级，无需管理员）。
func registerInstall(installDir, dataDir string) error {
	if err := writeUninstaller(installDir, dataDir); err != nil {
		return err
	}
	writeUninstallArtifacts(installDir, dataDir)
	return registerUninstallEntry(installDir)
}

// userConfigDir 只是把 os.UserConfigDir 抽成变量：测试里要指到临时目录，
// 否则跑一次单测就在真实的 %APPDATA%\pwnbox 里留下垃圾。
var userConfigDir = os.UserConfigDir

// writeUninstallArtifacts 写数据目录标记 + 用户级路径记录。
// 三处记录互为备份：脚本旁 sidecar（最贴近安装）、%APPDATA% 记录（不受安装目录权限影响）、
// 数据目录内 .pwnbox-data（用来验证「这个目录真是我的」）。
func writeUninstallArtifacts(installDir, dataDir string) {
	if dataDir == "" {
		return
	}
	_ = os.MkdirAll(dataDir, 0o755)
	marker := fmt.Sprintf(`{"marker":"pwnbox-data","version":%q,"dataDir":%q,"installDir":%q,"updated":%q}`+"\n",
		appVersion, dataDir, installDir, time.Now().Format(time.RFC3339))
	_ = os.WriteFile(filepath.Join(dataDir, dataDirMarker), []byte(marker), 0o644)

	if dir, err := userConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		base := filepath.Join(dir, "pwnbox")
		if err := os.MkdirAll(base, 0o755); err == nil {
			_ = os.WriteFile(filepath.Join(base, roamingInstallFile), []byte(installDir), 0o644)
			_ = os.WriteFile(filepath.Join(base, roamingDataFile), []byte(dataDir), 0o644)
		}
	}
}

// uninstallScriptTemplate 卸载脚本本体。
//
// 数据目录不再在安装时写死，而是运行期按
//
//	脚本旁 sidecar → %APPDATA% 记录 → 让用户手动输入
//
// 顺序解析，并且**验证过才删**（标记文件 / admin.token / initramfs 三者有其一）。
// 用 strings.NewReplacer 填值而不是 fmt.Sprintf：脚本里 %VAR% 太多，
// 走格式化字符串要成对写 %% ，极易漏。
const uninstallScriptTemplate = `@echo off
rem ASCII-only on purpose: mixing non-ASCII text into a .cmd makes the shell
rem desync its read buffer after a mid-file code page switch, which shows up as
rem a stray "not recognized as an internal or external command" and silently
rem skipped lines. All Chinese
rem interaction lives in the app UI; this script only has to be correct.
chcp 65001 >nul
setlocal EnableExtensions
title pwnbox uninstall

set "PWNBOX_INSTALL=%~dp0"
if "%PWNBOX_INSTALL:~-1%"=="\" set "PWNBOX_INSTALL=%PWNBOX_INSTALL:~0,-1%"

set "PWNBOX_DATA="
if exist "%~dp0{{DATA_FILE}}" set /p PWNBOX_DATA=<"%~dp0{{DATA_FILE}}"
if not defined PWNBOX_DATA if exist "%APPDATA%\pwnbox\{{ROAM_DATA}}" set /p PWNBOX_DATA=<"%APPDATA%\pwnbox\{{ROAM_DATA}}"

call :checkdata
if "%PWNBOX_DATA_OK%"=="0" goto prompt

:confirm
echo.
echo   [1] install dir : %PWNBOX_INSTALL%
echo   [2] data dir    : %PWNBOX_DATA%
echo       (VM disks, imported images and your files will be deleted - cannot be undone)
echo.
choice /c YN /m "Delete BOTH directories?"
if errorlevel 2 goto cancel
goto remove

:prompt
echo.
echo   No trusted data-dir record found (or it does not look like a pwnbox data dir).
echo   Type the full data dir path, e.g. D:\pwnbox\data. Press Enter to keep data.
set "PWNBOX_DATA="
set /p PWNBOX_DATA=Data dir: 
call :checkdata
if "%PWNBOX_DATA_OK%"=="0" goto skip_data
goto confirm

:remove
echo Stopping pwnbox processes...
taskkill /f /im pwnbox.exe >nul 2>&1
taskkill /f /im runtime_windows_amd64.exe >nul 2>&1
taskkill /f /im qemu-system-x86_64.exe >nul 2>&1
timeout /t 2 >nul

rem Deletion is handed to a delayed temp script: this exe is still locked by itself.
set "PWNBOX_TMPBAT=%TEMP%\pwnbox-uninstall-%RANDOM%.cmd"
> "%PWNBOX_TMPBAT%" echo @echo off
>>"%PWNBOX_TMPBAT%" echo timeout /t 2 ^>nul
if "%PWNBOX_DATA_OK%"=="1" >>"%PWNBOX_TMPBAT%" echo rd /s /q "%PWNBOX_DATA%"
>>"%PWNBOX_TMPBAT%" echo rd /s /q "%PWNBOX_INSTALL%"
>>"%PWNBOX_TMPBAT%" echo rd /s /q "%APPDATA%\pwnbox"
>>"%PWNBOX_TMPBAT%" echo reg delete "HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox" /f ^>nul 2^>^&1
start "" /min cmd /c "%PWNBOX_TMPBAT%"
echo Removing in background, this window will close.
timeout /t 3 >nul
exit /b 0

:skip_data
echo.
echo Data dir not verified - skipped (install dir is still removed).
echo Delete that directory manually if you find data left behind.
pause
exit /b 1

:cancel
echo Cancelled, nothing changed.
timeout /t 3 >nul
exit /b 1

:checkdata
rem Only trust paths that really look like a pwnbox data dir, so a stale record
rem can never rd /s /q somebody else's folder.
set "PWNBOX_DATA_OK=0"
if not defined PWNBOX_DATA goto :eof
if not exist "%PWNBOX_DATA%\" goto :eof
if exist "%PWNBOX_DATA%\{{MARKER}}" set "PWNBOX_DATA_OK=1"
if exist "%PWNBOX_DATA%\run\admin.token" set "PWNBOX_DATA_OK=1"
if exist "%PWNBOX_DATA%\initramfs" set "PWNBOX_DATA_OK=1"
goto :eof
`

// writeUninstaller 生成 uninstall.cmd + 安装目录旁的 data 记录。
func writeUninstaller(installDir, dataDir string) error {
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(installDir, uninstallDataDirFile), []byte(dataDir), 0o644); err != nil {
		return err
	}
	script := strings.NewReplacer(
		"{{DATA_FILE}}", uninstallDataDirFile,
		"{{ROAM_DATA}}", roamingDataFile,
		"{{MARKER}}", dataDirMarker,
	).Replace(uninstallScriptTemplate)
	return os.WriteFile(filepath.Join(installDir, "uninstall.cmd"), []byte(script), 0o644)
}

// updateUninstallerDataDir 在数据目录迁移后刷新全套卸载记录（脚本缺失时顺手补一份）。
func updateUninstallerDataDir(installDir, dataDir string) {
	installDir = resolveInstallDir(installDir)
	if installDir == "" || dataDir == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(installDir, "uninstall.cmd")); err != nil {
		_ = writeUninstaller(installDir, dataDir)
	} else {
		_ = os.WriteFile(filepath.Join(installDir, uninstallDataDirFile), []byte(dataDir), 0o644)
	}
	writeUninstallArtifacts(installDir, dataDir)
}

// resolveInstallDir 兜底：调用方没给安装目录时用当前 exe 所在目录。
func resolveInstallDir(dir string) string {
	if dir != "" {
		return dir
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return ""
}

// registerUninstallEntry 让 pwnbox 出现在 设置 → 应用 → 已安装的应用。
func registerUninstallEntry(installDir string) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	values := map[string]string{
		"DisplayName":     "pwnbox",
		"DisplayVersion":  appVersion,
		"Publisher":       "探姬",
		"DisplayIcon":     filepath.Join(installDir, "pwnbox.exe"),
		"InstallLocation": installDir,
		"UninstallString": `"` + filepath.Join(installDir, "uninstall.cmd") + `"`,
	}
	for name, val := range values {
		if err := k.SetStringValue(name, val); err != nil {
			return err
		}
	}
	for _, dw := range []string{"NoModify", "NoRepair"} {
		if err := k.SetDWordValue(dw, 1); err != nil {
			return err
		}
	}
	// 估算占用体积，Windows 会显示在应用列表里（单位 KB）
	if size := dirSize(installDir); size > 0 {
		_ = k.SetDWordValue("EstimatedSize", uint32(size/1024))
	}
	return nil
}

// OpenUninstaller 从设置页唤起卸载脚本（用户仍需在脚本里确认一次）。
func (a *App) OpenUninstaller() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(exe), "uninstall.cmd")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("未找到卸载脚本，可能不是通过安装向导部署的")
	}
	cmd := exec.Command("cmd", "/c", "start", "", path)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return cmd.Start()
}

// ---------- 卸载前的「有限寻找」 ----------
//
// 不扫盘、不猜路径：只在固定的几处记录里找数据目录，找到后还要用标记文件验证
// 「这里确实是 pwnbox 的数据目录」，验证不过就交给用户在界面里手动指路。
// 卸载脚本（Win 设置 → 应用 → 卸载）走同一套判断，规则写在 .cmd 的 :checkdata 里。

// UninstallCandidate 是一条候选记录（来源 + 是否通过验证）。
type UninstallCandidate struct {
	Path     string `json:"path"`
	Source   string `json:"source"`
	Verified bool   `json:"verified"`
}

// UninstallPlan 是卸载面板的数据：要删哪两个目录、数据目录是从哪找到的。
type UninstallPlan struct {
	InstallDir string               `json:"installDir"`
	DataDir    string               `json:"dataDir"`
	Source     string               `json:"source"`
	Verified   bool                 `json:"verified"`
	Candidates []UninstallCandidate `json:"candidates"`
}

// looksLikePwnboxData 判断目录是否真的是 pwnbox 数据目录。
// 三个证据任选其一：标记文件、daemon 令牌、initramfs 目录。
// 这是「能删」的唯一前提 —— 宁可让用户多点一次，也不能删错目录。
func looksLikePwnboxData(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	for _, probe := range []string{
		filepath.Join(dir, dataDirMarker),
		filepath.Join(dir, "run", "admin.token"),
		filepath.Join(dir, "initramfs"),
	} {
		if _, err := os.Stat(probe); err == nil {
			return true
		}
	}
	return false
}

func readTrimmedFile(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func userPwnboxDir() string {
	if dir, err := userConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pwnbox")
	}
	return ""
}

// uninstallCandidates 有限寻找：安装目录旁记录 → 用户级记录 → 设置文件 → 程序目录 data → 历史目录。
func uninstallCandidates(installDir string) []UninstallCandidate {
	type probe struct {
		path   string
		source string
	}
	var probes []probe
	if installDir != "" {
		probes = append(probes, probe{
			readTrimmedFile(filepath.Join(installDir, uninstallDataDirFile)), "安装目录记录"})
	}
	if dir := userPwnboxDir(); dir != "" {
		probes = append(probes, probe{readTrimmedFile(filepath.Join(dir, roamingDataFile)), "用户配置记录"})
	}
	if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
		probes = append(probes, probe{strings.TrimSpace(s.DataDir), "设置文件"})
	}
	probes = append(probes,
		probe{PortableDataDir(), "程序目录下的 data"},
		probe{legacyDataDir(), "历史目录 ~/.helloctf"},
	)

	seen := map[string]struct{}{}
	out := make([]UninstallCandidate, 0, len(probes))
	for _, p := range probes {
		path := strings.TrimSpace(p.path)
		if path == "" {
			continue
		}
		clean := filepath.Clean(path)
		if _, dup := seen[strings.ToLower(clean)]; dup {
			continue
		}
		seen[strings.ToLower(clean)] = struct{}{}
		out = append(out, UninstallCandidate{
			Path:     clean,
			Source:   p.source,
			Verified: looksLikePwnboxData(clean),
		})
	}
	return out
}

// UninstallPlan 给界面看的卸载预检结果。
func (a *App) UninstallPlan() UninstallPlan {
	idir := installDir()
	plan := UninstallPlan{InstallDir: idir, Candidates: uninstallCandidates(idir)}
	for _, c := range plan.Candidates {
		if c.Verified {
			plan.DataDir, plan.Source, plan.Verified = c.Path, c.Source, true
			break
		}
	}
	if !plan.Verified {
		plan.Source = "未找到可信记录，请手动指定"
	}
	return plan
}

// PickUninstallDataDir 让用户手动指定数据目录（找不到记录时的兜底）。
func (a *App) PickUninstallDataDir() (string, error) {
	dir, err := wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:                "选择 pwnbox 数据目录（含 initramfs / run / images 的那个目录）",
		DefaultDirectory:     existingDir(currentDataDir()),
		CanCreateDirectories: false,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(dir), nil
}

// RunUninstaller 用指定数据目录唤起卸载脚本。
// dataDir 为空表示「只删安装目录，保留数据」；非空但验证不过则拒绝执行。
func (a *App) RunUninstaller(dataDir string) error {
	idir := installDir()
	if idir == "" {
		return fmt.Errorf("无法定位安装目录")
	}
	dataDir = strings.TrimSpace(dataDir)
	if dataDir != "" {
		if !looksLikePwnboxData(dataDir) {
			return fmt.Errorf("这个目录不像 pwnbox 数据目录（缺 .pwnbox-data / admin.token / initramfs），已中止：%s", dataDir)
		}
		writeUninstallArtifacts(idir, dataDir)
	}
	return a.OpenUninstaller()
}

// AppVersion 供设置页显示，与卸载项里的版本号同源。
func (a *App) AppVersion() string { return appVersion }

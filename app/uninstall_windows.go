//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows/registry"
)

// appVersion 显示在"应用和功能"里的版本号，也是增量更新比对版本的基准。
// 发版时由构建命令注入，别在这里改：
//
//	wails build -ldflags "-X main.appVersion=0.1.1"
//
// 源码里保留 -dev 后缀，避免把本地开发版误认成正式版（更新检查会因此判定"已是最新"）。
var appVersion = "0.1.0-dev"

const uninstallRegKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox`

// uninstallDataDirFile 记录「当前」数据目录。
//
// 以前安装时把 dataDir 硬编码进 uninstall.cmd：用户后来在设置页迁移了数据目录，
// 卸载脚本仍会去删旧路径（甚至误删旧目录里别人的东西）。现在脚本运行时读这个文件，
// 迁移时只要刷新它，卸载目标永远跟着走。
const uninstallDataDirFile = "pwnbox-data-dir.txt"

// registerInstall 写卸载脚本 + 注册 Windows 卸载项（当前用户级，无需管理员）。
func registerInstall(installDir, dataDir string) error {
	if err := writeUninstaller(installDir, dataDir); err != nil {
		return err
	}
	return registerUninstallEntry(installDir)
}

// writeUninstaller 生成 uninstall.cmd + 数据目录记录文件。
// 安装目录写死（脚本就在里面），数据目录运行期从 sidecar 读，二者分离。
// 真正的删除交给一个临时 bat 延迟执行，否则删不掉正在被自己占用的 exe。
func writeUninstaller(installDir, dataDir string) error {
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(installDir, uninstallDataDirFile), []byte(dataDir), 0o644); err != nil {
		return err
	}

	bat := fmt.Sprintf(`@echo off
chcp 65001 >nul
title pwnbox 卸载
set "PWNBOX_DATA="
if exist "%%~dp0%s" set /p PWNBOX_DATA=<"%%~dp0%s"
if not defined PWNBOX_DATA set "PWNBOX_DATA=%s"
echo.
echo 即将卸载 pwnbox：
echo   安装目录  %s
echo   数据目录  %%PWNBOX_DATA%%
echo      （含虚拟机磁盘、已导入的镜像、做题文件，删除后不可恢复）
echo.
choice /c YN /m "确认删除以上两个目录"
if errorlevel 2 goto cancel

echo 正在停止相关进程...
taskkill /f /im pwnbox.exe >nul 2>&1
taskkill /f /im runtime_windows_amd64.exe >nul 2>&1
taskkill /f /im qemu-system-x86_64.exe >nul 2>&1
timeout /t 2 >nul

set "PWNBOX_TMPBAT=%%TEMP%%\pwnbox-uninstall-%%RANDOM%%.cmd"
> "%%PWNBOX_TMPBAT%%" echo @echo off
>>"%%PWNBOX_TMPBAT%%" echo timeout /t 2 ^>nul
>>"%%PWNBOX_TMPBAT%%" echo if not "%%PWNBOX_DATA%%"=="" rd /s /q "%%PWNBOX_DATA%%"
>>"%%PWNBOX_TMPBAT%%" echo rd /s /q "%s"
>>"%%PWNBOX_TMPBAT%%" echo reg delete "HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\pwnbox" /f ^>nul 2^>^&1
start "" /min cmd /c "%%PWNBOX_TMPBAT%%"
echo 正在后台删除，稍后自动关闭。
timeout /t 3 >nul
exit /b 0

:cancel
echo 已取消，未做任何改动。
timeout /t 3 >nul
exit /b 1
`, uninstallDataDirFile, uninstallDataDirFile, dataDir, installDir, installDir)
	return os.WriteFile(filepath.Join(installDir, "uninstall.cmd"), []byte(bat), 0o644)
}

// updateUninstallerDataDir 在数据目录迁移后刷新卸载记录（脚本缺失时顺手补一份）。
func updateUninstallerDataDir(installDir, dataDir string) {
	installDir = resolveInstallDir(installDir)
	if installDir == "" || dataDir == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(installDir, "uninstall.cmd")); err != nil {
		_ = writeUninstaller(installDir, dataDir)
		return
	}
	_ = os.WriteFile(filepath.Join(installDir, uninstallDataDirFile), []byte(dataDir), 0o644)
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

// AppVersion 供设置页显示，与卸载项里的版本号同源。
func (a *App) AppVersion() string { return appVersion }

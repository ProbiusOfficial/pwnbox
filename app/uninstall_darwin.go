//go:build darwin

package main

// macOS 卸载实现。
//
// Windows 用注册表记录安装位置与数据目录；macOS 没有等价物，也没有「应用和功能」列表。
// 这里按 macOS 的常规做法来：
//
//  1. 安装位置就是 .app 所在目录（用户在设置页选择的那个）。
//  2. 数据目录记在设置文件里；同时在数据目录写 .pwnbox-data 归属标记，
//     删除前用它（或 initramfs/）验证「这个目录确实是 pwnbox 的」。
//  3. .app 可以直接删（macOS 允许 unlink 正在运行的 bundle），
//     但为了让用户看到完整的进度提示，还是交给一个短命 shell 在退出后清理。

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const dataDirMarker = ".pwnbox-data"

var userConfigDir = os.UserConfigDir

// registerInstall 在 macOS 上没有注册表可写：把安装位置记进数据目录的归属标记，
// 设置文件里另有 installDir 一份。两者缺一不可，卸载预检靠它们判断可信路径。
func registerInstall(installDir, dataDir string) error {
	installDir = strings.TrimSpace(installDir)
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	marker := fmt.Sprintf("install=%s\n", installDir)
	return os.WriteFile(filepath.Join(dataDir, dataDirMarker), []byte(marker), 0o644)
}

// refreshRegistrationIfInstalled 是 Windows 专用的「修正旧卸载项」，macOS 无此概念。
func refreshRegistrationIfInstalled() {}

// syncInstallRegistration 在迁移数据目录后同步归属标记（对应 Windows 的注册表记录）。
func syncInstallRegistration(dir, dataDir string) {
	_ = registerInstall(dir, dataDir)
}

func uninstallEntryExists() bool { return false }

// looksLikePwnboxData 判断目录是否确实是 pwnbox 的数据目录。
// 两个证据任选其一：归属标记、initramfs 目录。删目录前的最后一道闸。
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
		filepath.Join(dir, "initramfs"),
	} {
		if _, err := os.Stat(probe); err == nil {
			return true
		}
	}
	return false
}

func userPwnboxDir() string {
	if dir, err := userConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pwnbox")
	}
	return ""
}

// resolveInstallDir 兜底：调用方没给安装目录时用当前 .app 所在目录。
func resolveInstallDir(dir string) string {
	if strings.TrimSpace(dir) != "" {
		return filepath.Clean(dir)
	}
	if dir := defaultInstallDir(); dir != "" {
		return dir
	}
	return ""
}

// UninstallPlan 给界面看的卸载预检结果。
func (a *App) UninstallPlan() UninstallPlan {
	plan := UninstallPlan{InstallDir: resolveInstallDir(""), Portable: true}
	if bundle := appBundlePath(); bundle != "" {
		plan.InstallDir = bundle
	}
	if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
		plan.DataDir = filepath.Clean(s.DataDir)
		plan.Source = "设置文件"
	} else {
		plan.Source = "没有记录（便携运行），数据目录需要你指定"
	}
	if plan.DataDir != "" {
		plan.Verified = looksLikePwnboxData(plan.DataDir)
		plan.Trusted = plan.Verified
		plan.Portable = false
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
		Title:                "选择 pwnbox 数据目录（含 initramfs / run / images 的那个目录）",
		DefaultDirectory:     existingDir(currentDataDir()),
		CanCreateDirectories: false,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(dir), nil
}

// RunUninstaller 从设置页发起卸载：停沙箱 → 删数据目录（可选）→ 删 .app → 退出。
// dataDir 为空表示只删程序、保留数据。
func (a *App) RunUninstaller(dataDir string) error {
	bundle := appBundlePath()
	dir := installDir()
	if bundle != "" {
		dir = filepath.Dir(bundle)
	}
	if dir == "" {
		return errors.New("无法定位安装目录")
	}

	dataDir = strings.TrimSpace(dataDir)
	purgeData := false
	if dataDir != "" {
		clean := filepath.Clean(dataDir)
		trusted := looksLikePwnboxData(clean)
		if !trusted {
			return fmt.Errorf("这个目录里没有 pwnbox 的标记（%s 或 initramfs/），已中止：%s", dataDirMarker, clean)
		}
		if samePath(clean, dir) {
			return errors.New("数据目录与安装目录是同一个，请留空（只删程序）或分别指定")
		}
		purgeData, dataDir = true, clean
	}

	// 先优雅停掉容器与 VM，否则删除数据目录时 qcow2 还在被 QEMU 占用。
	a.releaseSandbox()
	stopSandboxProcesses()
	if purgeData {
		if err := removeDirWithRetry(dataDir, 5*time.Second); err != nil {
			return fmt.Errorf("删除数据目录失败: %w", err)
		}
	}

	// 删 .app：交给独立 shell 在进程退出后执行，避免「边删自己边加载框架」的竞态。
	if bundle != "" {
		script := fmt.Sprintf("sleep 0.5; rm -rf %s", shQuote(bundle))
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.SysProcAttr = procAttrs(true)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("启动清理进程失败: %w", err)
		}
	}
	go func() {
		time.Sleep(800 * time.Millisecond)
		wailsRuntime.Quit(a.ctx)
	}()
	return nil
}

// AppVersion 供设置页显示。
func (a *App) AppVersion() string { return appVersion }

// handleUninstallArgs：macOS 不注册卸载命令，--uninstall 交给设置页完成。
func handleUninstallArgs(args []string) (bool, int) { return false, 0 }

// stopSandboxProcesses 只结束沙箱侧进程（runtime daemon 与 QEMU），不碰 pwnbox 自己。
func stopSandboxProcesses() {
	for _, pattern := range []string{
		runtimeFileName(),
		"qemu-system-",
	} {
		cmd := exec.Command("pkill", "-f", pattern)
		cmd.SysProcAttr = procAttrs(true)
		_ = cmd.Run()
	}
	time.Sleep(700 * time.Millisecond)
}

func removeDirWithRetry(path string, timeout time.Duration) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if _, err := os.Stat(path); err != nil && os.IsNotExist(err) {
			return nil
		}
		if lastErr = os.RemoveAll(path); lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(400 * time.Millisecond)
	}
}

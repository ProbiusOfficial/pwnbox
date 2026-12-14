//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	shortcutFileName = "pwnbox.lnk"

	createShortcutPowerShell = `$ErrorActionPreference = 'Stop'
$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($env:PWNBOX_SHORTCUT_PATH)
$shortcut.TargetPath = $env:PWNBOX_SHORTCUT_TARGET
$shortcut.WorkingDirectory = $env:PWNBOX_SHORTCUT_WORKDIR
$shortcut.IconLocation = $env:PWNBOX_SHORTCUT_ICON
$shortcut.Description = 'pwnbox'
$shortcut.Save()`

	matchShortcutTargetPowerShell = `$ErrorActionPreference = 'Stop'
$shell = New-Object -ComObject WScript.Shell
$shortcut = $shell.CreateShortcut($env:PWNBOX_SHORTCUT_PATH)
$actual = [string]$shortcut.TargetPath
$expected = [string]$env:PWNBOX_SHORTCUT_TARGET
if ([System.String]::Equals($actual, $expected, [System.StringComparison]::OrdinalIgnoreCase)) {
    [Console]::Out.Write('1')
} else {
    [Console]::Out.Write('0')
}`
)

type shortcutPowerShellRunner func(script string, values map[string]string) (string, error)

var currentUserShortcutPaths = defaultCurrentUserShortcutPaths
var runShortcutPowerShell shortcutPowerShellRunner = runShortcutPowerShellCommand

var uninstallStringValues = []string{
	"DisplayName",
	"DisplayVersion",
	"Publisher",
	"DisplayIcon",
	"InstallLocation",
	"UninstallString",
	"QuietUninstallString",
	regValueDataDir,
}

var uninstallDWordValues = []string{"NoModify", "NoRepair", "EstimatedSize"}

type registryStringSnapshot struct {
	present bool
	value   string
}

type registryDWordSnapshot struct {
	present bool
	value   uint32
}

type installRegistrationSnapshot struct {
	exists  bool
	strings map[string]registryStringSnapshot
	dwords  map[string]registryDWordSnapshot
}

func beginInstallIntegration(installDir, dataDir string) (_ *installIntegrationTransaction, retErr error) {
	installDir = filepath.Clean(strings.TrimSpace(installDir))
	dataDir = filepath.Clean(strings.TrimSpace(dataDir))
	target := filepath.Join(installDir, appExeName())
	if !isExecutableFile(target) {
		return nil, fmt.Errorf("安装后的主程序不存在：%s", target)
	}
	shortcutPaths, err := currentUserShortcutPaths()
	if err != nil {
		return nil, err
	}
	registration, err := snapshotInstallRegistration()
	if err != nil {
		return nil, fmt.Errorf("备份 Windows 安装登记失败：%w", err)
	}

	files := &pathTransaction{}
	defer func() {
		if retErr == nil {
			return
		}
		if rollbackErr := files.rollback(); rollbackErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("恢复 Windows 集成文件失败：%w", rollbackErr))
		}
	}()
	for _, path := range installIntegrationFilesystemPaths(installDir, dataDir, shortcutPaths) {
		if err := files.backupPath(path); err != nil {
			return nil, fmt.Errorf("备份 Windows 集成文件 %s 失败：%w", path, err)
		}
	}

	return &installIntegrationTransaction{
		applyFn: func() error {
			if err := registerInstall(installDir, dataDir); err != nil {
				return fmt.Errorf("写入 Windows 安装登记失败：%w", err)
			}
			if err := createInstallShortcuts(installDir, shortcutPaths); err != nil {
				return err
			}
			return nil
		},
		rollbackFn: func() error {
			return errors.Join(registration.restore(), files.rollback())
		},
		commitFn: files.commit,
	}, nil
}

func installIntegrationFilesystemPaths(installDir, dataDir string, shortcutPaths []string) []string {
	paths := []string{
		filepath.Join(dataDir, dataDirMarker),
		filepath.Join(installDir, legacyUninstallScript),
		filepath.Join(installDir, legacyInstallSidecar),
	}
	if base := userPwnboxDir(); base != "" {
		paths = append(paths,
			filepath.Join(base, legacyRoamingInstall),
			filepath.Join(base, legacyRoamingData),
		)
	}
	paths = append(paths, shortcutPaths...)
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if strings.TrimSpace(path) == "" || seen[filepath.Clean(path)] {
			continue
		}
		seen[filepath.Clean(path)] = true
		out = append(out, filepath.Clean(path))
	}
	return out
}

func snapshotInstallRegistration() (installRegistrationSnapshot, error) {
	snapshot := installRegistrationSnapshot{
		strings: map[string]registryStringSnapshot{},
		dwords:  map[string]registryDWordSnapshot{},
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, uninstallRegKey, registry.QUERY_VALUE)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, err
	}
	defer key.Close()
	snapshot.exists = true
	for _, name := range uninstallStringValues {
		value, _, err := key.GetStringValue(name)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return installRegistrationSnapshot{}, fmt.Errorf("读取 %s: %w", name, err)
		}
		snapshot.strings[name] = registryStringSnapshot{present: true, value: value}
	}
	for _, name := range uninstallDWordValues {
		value, _, err := key.GetIntegerValue(name)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return installRegistrationSnapshot{}, fmt.Errorf("读取 %s: %w", name, err)
		}
		if value > math.MaxUint32 {
			return installRegistrationSnapshot{}, fmt.Errorf("%s 不是 DWORD", name)
		}
		snapshot.dwords[name] = registryDWordSnapshot{present: true, value: uint32(value)}
	}
	return snapshot, nil
}

func (s installRegistrationSnapshot) restore() error {
	if !s.exists {
		if err := removeUninstallEntry(); err != nil && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return fmt.Errorf("删除回滚期间新建的 Windows 安装登记失败：%w", err)
		}
		return nil
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, uninstallRegKey, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("恢复 Windows 安装登记失败：%w", err)
	}
	defer key.Close()
	var restoreErr error
	for _, name := range uninstallStringValues {
		state := s.strings[name]
		if !state.present {
			if err := key.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("恢复 %s: %w", name, err))
			}
			continue
		}
		if err := key.SetStringValue(name, state.value); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("恢复 %s: %w", name, err))
		}
	}
	for _, name := range uninstallDWordValues {
		state := s.dwords[name]
		if !state.present {
			if err := key.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
				restoreErr = errors.Join(restoreErr, fmt.Errorf("恢复 %s: %w", name, err))
			}
			continue
		}
		if err := key.SetDWordValue(name, state.value); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("恢复 %s: %w", name, err))
		}
	}
	return restoreErr
}

func defaultCurrentUserShortcutPaths() ([]string, error) {
	folders := []struct {
		name string
		id   *windows.KNOWNFOLDERID
	}{
		{name: "Desktop", id: windows.FOLDERID_Desktop},
		{name: "Programs", id: windows.FOLDERID_Programs},
	}
	paths := make([]string, 0, len(folders))
	for _, folder := range folders {
		dir, err := windows.KnownFolderPath(folder.id, windows.KF_FLAG_CREATE)
		if err != nil {
			return nil, fmt.Errorf("定位当前用户 %s 目录失败：%w", folder.name, err)
		}
		dir = strings.TrimSpace(dir)
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("当前用户 %s 目录无效：%s", folder.name, dir)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建当前用户 %s 目录失败：%w", folder.name, err)
		}
		link := filepath.Join(dir, shortcutFileName)
		duplicate := false
		for _, existing := range paths {
			if samePath(existing, link) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			paths = append(paths, link)
		}
	}
	return paths, nil
}

func createInstallShortcuts(installDir string, shortcutPaths []string) error {
	installDir = filepath.Clean(strings.TrimSpace(installDir))
	target := filepath.Join(installDir, appExeName())
	if !isExecutableFile(target) {
		return fmt.Errorf("快捷方式目标不是已安装的瘦程序：%s", target)
	}
	for _, link := range shortcutPaths {
		if strings.TrimSpace(link) == "" {
			return fmt.Errorf("快捷方式路径为空")
		}
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			return fmt.Errorf("创建快捷方式目录失败：%w", err)
		}
		_, err := runShortcutPowerShell(createShortcutPowerShell, map[string]string{
			"PWNBOX_SHORTCUT_PATH":    link,
			"PWNBOX_SHORTCUT_TARGET":  target,
			"PWNBOX_SHORTCUT_WORKDIR": installDir,
			"PWNBOX_SHORTCUT_ICON":    target + ",0",
		})
		if err != nil {
			return fmt.Errorf("创建快捷方式 %s 失败：%w", link, err)
		}
		st, err := os.Stat(link)
		if err != nil || !st.Mode().IsRegular() {
			if err == nil {
				err = fmt.Errorf("结果不是普通文件")
			}
			return fmt.Errorf("创建快捷方式 %s 失败：%w", link, err)
		}
	}
	return nil
}

func runShortcutPowerShellCommand(script string, values map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = os.Environ()
	for key, value := range values {
		cmd.Env = setEnv(cmd.Env, key, value)
	}
	cmd.SysProcAttr = procAttrs(true)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), ctx.Err()
	}
	if err != nil {
		if message := strings.TrimSpace(string(out)); message != "" {
			return string(out), fmt.Errorf("%w: %s", err, message)
		}
		return string(out), err
	}
	return string(out), nil
}

func shortcutTargetsInstall(link, target string) (bool, error) {
	out, err := runShortcutPowerShell(matchShortcutTargetPowerShell, map[string]string{
		"PWNBOX_SHORTCUT_PATH":   link,
		"PWNBOX_SHORTCUT_TARGET": target,
	})
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(strings.TrimPrefix(out, "\ufeff")) == "1", nil
}

func removeInstallShortcuts(installDir string) error {
	shortcutPaths, err := currentUserShortcutPaths()
	if err != nil {
		return err
	}
	target := filepath.Join(filepath.Clean(strings.TrimSpace(installDir)), appExeName())
	var result error
	for _, link := range shortcutPaths {
		if _, err := os.Lstat(link); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			result = errors.Join(result, fmt.Errorf("检查快捷方式 %s 失败：%w", link, err))
			continue
		}
		owned, err := shortcutTargetsInstall(link, target)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("读取快捷方式 %s 失败：%w", link, err))
			continue
		}
		if !owned {
			continue
		}
		if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, fmt.Errorf("删除快捷方式 %s 失败：%w", link, err))
		}
	}
	return result
}

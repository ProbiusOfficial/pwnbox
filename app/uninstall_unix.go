//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func registerInstall(dir, dataDir string) error { return nil }

func syncInstallRegistration(dir, dataDir string) {}

func refreshRegistrationIfInstalled() {}

func handleUninstallArgs(args []string) (bool, int) { return false, 0 }

func (a *App) UninstallPlan() UninstallPlan {
	inst := installDir()
	data := currentDataDir()
	inside := false
	if inst != "" && data != "" {
		cInst := filepath.Clean(inst)
		cData := filepath.Clean(data)
		inside = cData == cInst || strings.HasPrefix(cData, cInst+string(os.PathSeparator))
	}
	return UninstallPlan{
		InstallDir:        inst,
		DataDir:           data,
		Source:            "Linux 手动管理",
		Portable:          true,
		DataInsideInstall: inside,
	}
}

func (a *App) PickUninstallDataDir() (string, error) {
	return "", errors.New("Linux 环境下无自动卸载器，请直接删除安装目录与数据目录")
}

// shortcut: no automated uninstaller on Unix; add one if packaged installers are introduced
func (a *App) RunUninstaller(dataDir string) error {
	return errors.New("Linux 环境下无自动卸载器，请直接删除安装目录与数据目录")
}

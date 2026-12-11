//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// Linux 没有注册表卸载项，也不自动递归删除安装目录：
// 主程序可能放在 /usr/bin、/usr/local/bin 或 ~/.local/bin 这类共享目录里，
// 对 installDir 调 RemoveAll 会连带删掉系统或其它用户工具。
// 这里按「手动删除 + 归属标记校验」处理：
//  1. 安装/迁移数据目录时写入 .pwnbox-data 归属标记（与 Windows 格式一致）；
//  2. 卸载预检用标记或 initramfs/ 校验数据目录，并让用户能打开目录选择器核对；
//  3. 真正删除前仍要求用户退出应用后手动执行，避免冒充已卸载或误删共享目录。
const dataDirMarker = ".pwnbox-data"

func registerInstall(dir, dataDir string) error {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil
	}
	if strings.TrimSpace(dir) == "" {
		dir = installDir()
	}
	dataDir = filepath.Clean(dataDir)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	marker := fmt.Sprintf(`{"marker":"pwnbox-data","version":%q,"dataDir":%q,"installDir":%q,"updated":%q}`+"\n",
		appVersion, dataDir, filepath.Clean(dir), time.Now().Format(time.RFC3339))
	return os.WriteFile(filepath.Join(dataDir, dataDirMarker), []byte(marker), 0o644)
}

func syncInstallRegistration(dir, dataDir string) {
	_ = registerInstall(dir, dataDir)
}

// refreshRegistrationIfInstalled：Linux 没有注册表卸载项需要刷新；
// 不在每次启动时往便携目录补写标记。
func refreshRegistrationIfInstalled() {}

// looksLikePwnboxData 判断目录是否确实是 pwnbox 的数据目录。
// 归属标记或 initramfs/ 目录任一存在即可；空目录、随机目录一律不认。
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

func (a *App) UninstallPlan() UninstallPlan {
	plan := UninstallPlan{
		InstallDir: installDir(),
		Portable:   true,
	}
	if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
		plan.DataDir = filepath.Clean(s.DataDir)
		plan.Source = "设置文件"
		plan.Portable = false
	} else {
		plan.DataDir = currentDataDir()
		plan.Source = "没有卸载记录（便携运行），请核对数据目录标记"
	}
	if plan.DataDir != "" {
		plan.Verified = looksLikePwnboxData(plan.DataDir)
		plan.Trusted = plan.Verified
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
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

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

func (a *App) RunUninstaller(dataDir string) error {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir != "" {
		clean := filepath.Clean(dataDir)
		if !looksLikePwnboxData(clean) {
			return fmt.Errorf("未在该目录检测到 pwnbox 标记（%s 或 initramfs/），已中止：%s", dataDirMarker, clean)
		}
		if inst := installDir(); inst != "" && (samePath(clean, inst) || isInside(clean, inst)) {
			return fmt.Errorf("数据目录 %s 包含当前安装目录 %s，请退出应用后分别核对删除，勿直接递归删除", clean, inst)
		}
	}
	return errors.New("Linux 下不自动卸载（避免误删 /usr/bin、~/.local/bin 等共享目录）；请退出应用并停止虚拟机后，手动删除数据目录与 pwnbox 可执行文件（由包管理器安装的请用包管理器移除）")
}

// handleUninstallArgs：Linux 不注册桌面卸载项；命令行显式传 --uninstall 时
// 打印手动卸载路径并退出，不再拉起 GUI。
func handleUninstallArgs(args []string) (bool, int) {
	for _, arg := range args[1:] {
		if arg != "--uninstall" {
			continue
		}
		plan := (&App{}).UninstallPlan()
		exe, err := os.Executable()
		if err != nil || exe == "" {
			exe = filepath.Join(plan.InstallDir, appExeName())
		}
		fmt.Fprintf(os.Stderr, "pwnbox 在 Linux 下不自动删除目录，请退出应用后手动清理：\n  主程序（仅删该文件，勿删整个目录）：%s\n  数据目录：%s\n",
			exe, plan.DataDir)
		return true, 0
	}
	return false, 0
}

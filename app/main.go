package main

import (
	"embed"
	"os"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend/src
var assets embed.FS

// appVersion 也是增量更新比对版本的基准；发版时由构建命令注入：
//
//	wails build -ldflags "-X main.appVersion=0.1.2"
//
// 源码里保留 -dev 后缀，避免把本地开发版误认成正式版（更新检查会因此判定"已是最新"）。
var appVersion = "0.1.2-dev"

// AppVersion 供设置页显示，与卸载项里的版本号同源。
func (a *App) AppVersion() string { return appVersion }

func main() {
	// 提权更新助手：由不可写安装目录下的自更新唤起，等旧进程退出后替换 exe 并重启。
	// 必须在 Wails 初始化之前处理，否则会先弹窗、再抢单实例。
	if from, target, waitPID := updateApplyArgs(os.Args); from != "" && target != "" {
		os.Exit(runUpdateApplier(from, target, waitPID))
	}

	// 卸载：注册表里的 UninstallString 就是 pwnbox.exe --uninstall，
	// 由程序自身完成（和 NSIS/Inno 的 uninst.exe 同一思路，不生成 .cmd）。
	// --purge 是 %TEMP% 里那份自我副本，等本进程退出后负责删目录。
	// 这两件事都不该启动 Wails，所以放在最前面。
	if handled, code := handleUninstallArgs(os.Args); handled {
		os.Exit(code)
	}

	// 更新后的重启会带 --after-update=<pid>：等旧进程退出再初始化，避免抢端口
	waitForPreviousInstance()

	// Create an instance of the app structure
	app := NewApp()

	// Create application with options
	err := wails.Run(&options.App{
		Title:     "pwnbox",
		Width:     1024,
		Height:    768,
		MinWidth:  860,
		MinHeight: 560,
		Frameless: true,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 244, G: 241, B: 233, A: 1},
		OnStartup:        app.startup,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}

package main

import (
	"embed"
	"os"
	"strings"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend/src
var assets embed.FS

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

	// 单实例：重复点图标不再拉起第二个进程。两个实例会抢同一个 daemon 端口、
	// 同时导入镜像，用户看到的是「窗口越叠越多、然后闪退」。
	// 第二次启动只把已有窗口叫到前面。
	//
	// 例外：带 --after-update=<pid> 的进程是安装/更新后由旧实例拉起的，
	// 它已经先等过旧进程退出（waitForPreviousInstance），此时再挂单实例锁
	// 会把自己挡在门外 —— 结果是旧实例退出、新实例也没起来。
	var instanceLock *options.SingleInstanceLock
	if !hasAfterUpdateArg() {
		instanceLock = &options.SingleInstanceLock{
			UniqueId: "pwnbox-desktop",
			OnSecondInstanceLaunch: func(_ options.SecondInstanceData) {
				if app.ctx == nil {
					return
				}
				wailsRuntime.WindowUnminimise(app.ctx)
				wailsRuntime.Show(app.ctx)
			},
		}
	}

	// Create application with options
	err := wails.Run(&options.App{
		Title:              "pwnbox",
		Width:              1024,
		Height:             768,
		MinWidth:           860,
		MinHeight:          560,
		Frameless:          true,
		SingleInstanceLock: instanceLock,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 244, G: 241, B: 233, A: 1},
		OnStartup:        app.startup,
		OnBeforeClose:    app.beforeClose,
		OnShutdown:       app.shutdown,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}

// hasAfterUpdateArg 判断本次启动是不是「旧实例拉起的接班人」。
// 这类进程前面已经等过旧进程退出，不需要（也不应该）再参与单实例互斥。
func hasAfterUpdateArg() bool {
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(arg, "--after-update=") {
			return true
		}
	}
	return false
}

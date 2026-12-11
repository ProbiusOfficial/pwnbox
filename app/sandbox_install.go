package main

// 组件升级会把文件原地写进安装目录与数据目录。Windows 上运行中的 runtime daemon
// 与 QEMU 会一直持有这些文件的句柄（exe 镜像、被映射的 DLL），写入必然失败并返回
// sharing violation —— 也就是「The process cannot access the file because it is
// being used by another process」。用户只能去任务管理器手工结束进程再点一次。
//
// 这里在落盘前把沙箱停干净，装完再把服务拉回来：
//  1. 先停容器与 VM（runtime vm stop），避免强杀 QEMU 写坏 qcow2；
//  2. 请 daemon 自己退出（它会顺带收尾残留 VM），并等端口与进程真的消失；
//  3. 仍然残留时按 PID 精确兜底结束（复用卸载侧的结束逻辑，绝不整机通杀 qemu）。
//
// 只在会覆盖沙箱二进制的操作上触发（runtime / qemu、含它们的离线整包），
// 避免为了换个镜像把用户正在用的虚拟机一起停掉。

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// sandboxHeld 表示组件正在落盘：这段时间内 ensureDaemon 不得自动拉起本地服务，
// 否则前脚刚停掉、后脚又被健康检查之类的调用拉起来，替换照样失败。
var sandboxHeld atomic.Bool

// componentTouchesSandboxBinaries 判断这次安装是否会覆盖被运行中进程占用的文件：
// runtime 主程序落在安装目录，qemu 的全部文件都在 qemu/ 下。
func componentTouchesSandboxBinaries(comp *ManifestComponent) bool {
	if comp == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(comp.Target), "install") {
		return true
	}
	for _, f := range comp.Files {
		p := strings.ToLower(strings.ReplaceAll(f.Path, "\\", "/"))
		if strings.HasPrefix(p, "qemu/") {
			return true
		}
	}
	return false
}

// bundleTouchesSandboxBinaries 判断离线整包的暂存区里有没有 runtime / qemu。
func bundleTouchesSandboxBinaries(staging string) bool {
	if strings.TrimSpace(staging) == "" {
		return false
	}
	if st, err := os.Stat(filepath.Join(staging, "qemu")); err == nil && st.IsDir() {
		return true
	}
	_, err := os.Stat(filepath.Join(staging, runtimeFileName()))
	return err == nil
}

// suspendSandboxForComponentInstall 在写入前停下会占用目标文件的进程。
// 返回 true 表示确实停过东西，落盘结束（成功或失败）后都要把本地服务拉回来。
func (a *App) suspendSandboxForComponentInstall(comp *ManifestComponent) (bool, error) {
	if !componentInstallNeedsSandboxStop() || !componentTouchesSandboxBinaries(comp) {
		return false, nil
	}
	return a.suspendSandbox(comp.ID)
}

// suspendSandboxForBundleInstall 是离线整包导入的同一道前置处理。
func (a *App) suspendSandboxForBundleInstall(staging string) (bool, error) {
	if !componentInstallNeedsSandboxStop() || !bundleTouchesSandboxBinaries(staging) {
		return false, nil
	}
	return a.suspendSandbox("bundle")
}

func (a *App) suspendSandbox(id string) (bool, error) {
	if !sandboxProcessesRunning() {
		return false, nil
	}
	a.emitComp(id, "install", 58, "正在关闭虚拟机与本地服务")
	sandboxHeld.Store(true)

	// 先优雅：停容器、停 VM，再请 daemon 自己退出（daemon 退出时会收尾 VM）。
	a.releaseSandbox()
	if token, err := readAdminToken(); err == nil && token != "" {
		shutdownDaemonAt(daemonAddress(), token)
	}
	if waitSandboxProcessesGone(15 * time.Second) {
		return true, nil
	}

	// 兜底：daemon 卡死或 QEMU 已成孤儿时按精确 PID 结束。
	a.emitComp(id, "install", 60, "本地服务未响应，正在强制结束")
	forceStopSandboxProcesses()
	if waitSandboxProcessesGone(5 * time.Second) {
		return true, nil
	}
	return true, errors.New("本地服务或虚拟机仍未退出，组件文件仍被占用；请先在「虚拟机管理」里关闭虚拟机后重试")
}

// resumeSandboxAfterComponentInstall 把本地服务拉回来。
// notify=false 用于失败路径：错误提示要留在界面上，不要被「服务已重启」冲掉。
func (a *App) resumeSandboxAfterComponentInstall(id string, notify bool) {
	sandboxHeld.Store(false)
	a.resetDaemonCache()
	err := a.ensureDaemon()
	if !notify {
		return
	}
	if err != nil {
		a.emitComp(id, "install", 92, "本地服务未能自动恢复，请重启应用："+err.Error())
		return
	}
	a.emitComp(id, "install", 92, "本地服务已重启")
}

// waitSandboxProcessesGone 轮询到「没有进程还占着沙箱文件」或超时。
func waitSandboxProcessesGone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !sandboxProcessesRunning() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

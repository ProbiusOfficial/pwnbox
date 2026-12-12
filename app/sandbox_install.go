package main

// 组件升级会把文件原地写进安装目录与数据目录。Windows 上运行中的 runtime daemon
// 与 QEMU 会一直持有这些文件的句柄（exe 镜像、被映射的 DLL），写入必然失败并返回
// sharing violation —— 也就是「The process cannot access the file because it is
// being used by another process」。用户只能去任务管理器手工结束进程再点一次。
//
// 这里在落盘前把沙箱停下，装完再把服务拉回来：
//  1. 先停容器与 VM（runtime vm stop），避免强杀 QEMU 写坏 qcow2；
//  2. 请 daemon 自己退出（它会顺带收尾残留 VM），并等当前 home 的进程真的消失；
//  3. 仍然残留时按 PID 精确兜底结束（复用卸载侧的结束逻辑，绝不整机通杀 qemu）。
//
// 只在会覆盖沙箱二进制的操作上触发（runtime / qemu、含它们的离线整包），
// 避免为了换个镜像把用户正在用的虚拟机一起停掉。

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// sandboxHeld 表示组件正在落盘：这段时间内 ensureDaemon 不得自动拉起本地服务。
// sandboxLifecycleMu 同时保护「探测 daemon → 停止 → 写入 → 恢复」整个协议。
// 所有需要恢复服务的代码都必须在这把锁内调用 *Locked 版本，避免重入死锁。
var (
	sandboxHeld        atomic.Bool
	sandboxLifecycleMu sync.Mutex

	sandboxRunningForInstall = sandboxProcessesRunning
	releaseSandboxForInstall = func(a *App) {
		if sandboxDaemonOwnedForInstall() {
			a.releaseSandbox()
		}
	}
	stopDaemonForInstall       = stopSandboxDaemon
	forceStopForInstall        = forceStopSandboxProcesses
	waitGoneForInstall         = waitSandboxProcessesGone
	ensureDaemonAfterInstall   = func(a *App) error { return a.ensureDaemonLocked() }
	ensureDaemonAtAfterInstall = func(a *App, home, addr string) error {
		if samePath(home, currentDataDir()) && addr == daemonAddress() {
			return ensureDaemonAfterInstall(a)
		}
		return a.ensureDaemonAtLocked(home, addr)
	}
)

// componentTouchesSandboxBinaries 判断组件实际写入根目录 runtime 文件或 qemu/ 根。
// target=install 本身不是充分条件：普通 install 插件不应无端停止沙箱。
func componentTouchesSandboxBinaries(comp *ManifestComponent) bool {
	if comp == nil {
		return false
	}
	runtimeName := strings.ToLower(runtimeFileName())
	for _, file := range comp.Files {
		clean, ok := normalizedSandboxComponentPath(file.Path)
		if !ok {
			continue
		}
		if (clean == runtimeName && runtimeName != "") || (!strings.Contains(clean, "/") && isSandboxRuntimeFileName(clean)) {
			return true
		}
		if clean == "qemu" || strings.HasPrefix(clean, "qemu/") {
			return true
		}
	}
	return false
}

func isSandboxRuntimeFileName(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, goos := range []string{"windows", "darwin", "linux", "freebsd"} {
		for _, goarch := range []string{"amd64", "arm64", "386", "arm", "ppc64", "ppc64le", "riscv64", "s390x"} {
			if name == strings.ToLower(runtimeFileNameFor(goos, goarch)) {
				return true
			}
		}
	}
	return false
}

func normalizedSandboxComponentPath(raw string) (string, bool) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.HasPrefix(raw, "/") {
		return "", false
	}
	clean := path.Clean(raw)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	return strings.ToLower(clean), true
}

// bundleTouchesSandboxBinaries 判断离线整包的暂存区里有没有 runtime / qemu。
func sandboxHomeProcessesRunning(home, addr string) bool {
	if sandboxProcessesRunningAt(home) {
		return true
	}
	if token, err := readAdminTokenAt(home); err == nil {
		return daemonHealthyAtHome(addr, token, home)
	}
	return false
}

func bundleTouchesSandboxBinaries(staging string) bool {
	if strings.TrimSpace(staging) == "" {
		return false
	}
	entries, err := os.ReadDir(staging)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if strings.EqualFold(entry.Name(), "qemu") && entry.IsDir() {
			return true
		}
		if entry.Name() == runtimeFileName() && !entry.IsDir() {
			return true
		}
	}
	return false
}

type sandboxLifecycleControl struct {
	recoveryHome string
	recoveryAddr string
	resume       bool
}

// withSandboxLifecycle 串行化 daemon 生命周期和组件文件事务。
// stop=false 时仍持有同一把锁，但不会无故停止沙箱；这样 InstallTo 等调用不会
// 与 ensureDaemon 并发穿过探测/写入窗口。
func (a *App) withSandboxLifecycle(id string, stop bool, fn func() error) error {
	return a.withSandboxLifecycleControl(id, stop, currentDataDir(), daemonAddress(), func(_ *sandboxLifecycleControl) error {
		return fn()
	})
}

func (a *App) withSandboxLifecycleControl(id string, stop bool, recoveryHome, recoveryAddr string, fn func(*sandboxLifecycleControl) error) (err error) {
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()

	// 能进入这里说明上一个事务已经退出；清掉异常路径遗留的标志，避免
	// 一次失败的停止永久阻塞后续 ensureDaemon。
	sandboxHeld.Store(false)
	control := &sandboxLifecycleControl{
		recoveryHome: recoveryHome,
		recoveryAddr: recoveryAddr,
		resume:       true,
	}
	if !stop {
		return fn(control)
	}
	defer func() {
		panicValue := recover()
		var restoreErr error
		if sandboxHeld.Load() {
			if control.resume {
				restoreErr = a.resumeSandboxAfterComponentInstallAtLocked(id, false, control.recoveryHome, control.recoveryAddr)
			} else {
				sandboxHeld.Store(false)
				a.resetDaemonCache()
			}
		} else {
			sandboxHeld.Store(false)
		}
		if restoreErr != nil {
			msg := "组件安装后本地服务恢复失败：" + restoreErr.Error()
			logAppError(msg)
			a.emitComp(id, "install", 92, msg)
			if err == nil {
				err = restoreErr
			} else {
				err = fmt.Errorf("%v；%w", err, restoreErr)
			}
		}
		if panicValue != nil {
			panic(panicValue)
		}
	}()

	_, err = a.suspendSandboxLocked(id)
	if err != nil {
		return err
	}
	return fn(control)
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

// suspendSandbox 是可独立调用的加锁版本；正常安装事务使用 suspendSandboxLocked，
// 以便把恢复动作放在同一个生命周期事务的 defer 中。
func (a *App) suspendSandbox(id string) (held bool, err error) {
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()
	sandboxHeld.Store(false)
	defer func() {
		panicValue := recover()
		if err != nil && sandboxHeld.Load() {
			if restoreErr := a.resumeSandboxAfterComponentInstallLocked(id, false); restoreErr != nil {
				if err == nil {
					err = restoreErr
				} else {
					err = fmt.Errorf("%v；%w", err, restoreErr)
				}
			}
		}
		if panicValue != nil {
			if sandboxHeld.Load() {
				_ = a.resumeSandboxAfterComponentInstallLocked(id, false)
			}
			panic(panicValue)
		}
	}()
	return a.suspendSandboxLocked(id)
}

func (a *App) suspendSandboxLocked(id string) (bool, error) {
	if !sandboxRunningForInstall() {
		return false, nil
	}
	a.emitComp(id, "install", 58, "正在关闭虚拟机与本地服务")
	sandboxHeld.Store(true)

	// 先优雅：停容器、停 VM，再请 daemon 自己退出（daemon 退出时会收尾 VM）。
	releaseSandboxForInstall(a)
	if err := stopDaemonForInstall(); err != nil {
		logAppError("停止本地 daemon 失败：" + err.Error())
	}
	if waitGoneForInstall(15 * time.Second) {
		return true, nil
	}

	// 兜底：daemon 卡死或 QEMU 已成孤儿时按精确 PID 结束。
	a.emitComp(id, "install", 60, "本地服务未响应，正在强制结束")
	forceErr := forceStopForInstall()
	if forceErr != nil {
		logAppError("强制停止本地服务失败：" + forceErr.Error())
	}
	if waitGoneForInstall(5 * time.Second) {
		return true, nil
	}
	if forceErr != nil {
		return true, fmt.Errorf("本地服务或虚拟机仍未退出：%w", forceErr)
	}
	return true, errors.New("本地服务或虚拟机仍未退出，组件文件仍被占用；请先在「虚拟机管理」里关闭虚拟机后重试")
}

// resumeSandboxAfterComponentInstall 把本地服务拉回来。
// 返回恢复错误，调用方不能在恢复失败时仍报告完全成功。
func (a *App) resumeSandboxAfterComponentInstall(id string, notify bool) error {
	sandboxLifecycleMu.Lock()
	defer sandboxLifecycleMu.Unlock()
	return a.resumeSandboxAfterComponentInstallLocked(id, notify)
}

func (a *App) resumeSandboxAfterComponentInstallLocked(id string, notify bool) error {
	return a.resumeSandboxAfterComponentInstallAtLocked(id, notify, currentDataDir(), daemonAddress())
}

func (a *App) resumeSandboxAfterComponentInstallAtLocked(id string, notify bool, home, addr string) (err error) {
	if strings.TrimSpace(home) == "" {
		home = currentDataDir()
	}
	if strings.TrimSpace(addr) == "" {
		addr = daemonAddress()
	}
	sandboxHeld.Store(false)
	defer func() {
		sandboxHeld.Store(false)
		if panicValue := recover(); panicValue != nil {
			err = fmt.Errorf("恢复本地服务 panic: %v", panicValue)
		}
	}()

	a.resetDaemonCache()
	err = ensureDaemonAtAfterInstall(a, home, addr)
	if err != nil {
		logAppError("组件安装后本地服务恢复失败：" + err.Error())
		if notify {
			a.emitComp(id, "install", 92, "本地服务未能自动恢复，请重启应用："+err.Error())
		}
		return err
	}
	if notify {
		a.emitComp(id, "install", 92, "本地服务已重启")
	}
	return nil
}

// waitSandboxProcessesGone 轮询到「没有进程还占着沙箱文件」或超时。
func waitSandboxProcessesGone(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if !sandboxRunningForInstall() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

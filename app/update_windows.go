//go:build windows

package main

// 不可写安装目录下的自更新。
//
// 装在 Program Files（或任何当前用户没有写权限的目录）时，applyUpdateTo 里的
// 「在 installDir 建 .update 再替换 exe」必然失败 —— 这不是网络问题，用户只会看到
// 莫名其妙的报错。这里的做法是：把已校验的新 exe 当提权助手，
// 通过 ShellExecute("runas") 请求一次管理员授权，由它以管理员身份等旧进程退出、
// 完成替换、再拉起新版本。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	shell32DLL         = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW  = shell32DLL.NewProc("ShellExecuteW")
	errElevationDenied = fmt.Errorf("用户取消了管理员授权")
)

// shellExecuteRunAs 以管理员身份启动一个程序；用户点「否」时返回 errElevationDenied。
func shellExecuteRunAs(file, params, workDir string) error {
	verb, err := syscall.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	filePtr, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	paramPtr, err := syscall.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	dirPtr, err := syscall.UTF16PtrFromString(workDir)
	if err != nil {
		return err
	}
	const swShowNormal = 1
	// 返回值 > 32 表示成功；SE_ERR_ACCESSDENIED(5) / 0 通常是用户点了「否」
	ret, _, _ := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(filePtr)),
		uintptr(unsafe.Pointer(paramPtr)),
		uintptr(unsafe.Pointer(dirPtr)),
		uintptr(swShowNormal),
	)
	if ret <= 32 {
		if ret == 5 || ret == 0 {
			return errElevationDenied
		}
		return fmt.Errorf("ShellExecute(runas) 失败，错误码 %d", ret)
	}
	return nil
}

// applyUpdateElevated 用提权助手完成替换：调用后当前进程应当立即退出。
func applyUpdateElevated(next, dir string) error {
	params := fmt.Sprintf(
		`--apply-update-from=%s --apply-update-target=%s --apply-update-wait=%d`,
		quoteArg(next), quoteArg(dir), os.Getpid(),
	)
	if err := shellExecuteRunAs(next, params, filepath.Dir(next)); err != nil {
		if err == errElevationDenied {
			return fmt.Errorf("安装目录不可写，需要管理员权限完成更新，但授权已被取消")
		}
		return err
	}
	return nil
}

func quoteArg(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// updateApplyArgs 解析提权助手命令行，返回 (新 exe, 目标目录, 等待的父进程 PID)。
func updateApplyArgs(args []string) (from, target string, waitPID int) {
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "--apply-update-from="):
			from = strings.Trim(strings.TrimPrefix(a, "--apply-update-from="), `"`)
		case strings.HasPrefix(a, "--apply-update-target="):
			target = strings.Trim(strings.TrimPrefix(a, "--apply-update-target="), `"`)
		case strings.HasPrefix(a, "--apply-update-wait="):
			waitPID, _ = strconv.Atoi(strings.Trim(strings.TrimPrefix(a, "--apply-update-wait="), `"`))
		}
	}
	return
}

// runUpdateApplier 是提权助手的主体：等父进程退出 → 替换 exe → 拉起新版本。
func runUpdateApplier(from, target string, waitPID int) int {
	if from == "" || target == "" {
		fmt.Fprintln(os.Stderr, "apply-update: 参数不完整")
		return 2
	}
	if waitPID > 0 {
		// 复用 procwait_windows.go 的等待实现：Windows 上 Process.Signal(0) 不成立，
		// 必须用 WaitForSingleObject 才算真的「等到退出」。
		waitPIDGone(uint32(waitPID), 90*time.Second)
	}
	exePath := filepath.Join(target, "pwnbox.exe")
	var lastErr error
	for i := 0; i < 150; i++ { // 最多 30 秒，等旧进程把文件句柄彻底放掉
		if lastErr = replaceExe(exePath, from); lastErr == nil {
			cmd := exec.Command(exePath)
			cmd.Dir = target
			if err := cmd.Start(); err != nil {
				fmt.Fprintf(os.Stderr, "apply-update: 启动新版本失败: %v\n", err)
				return 1
			}
			return 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "apply-update: 替换失败: %v\n", lastErr)
	return 1
}

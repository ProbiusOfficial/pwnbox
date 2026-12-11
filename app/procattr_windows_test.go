//go:build windows

package main

import (
	"math"
	"os"
	"testing"
	"time"
)

func TestProcAttrsWindows(t *testing.T) {
	hidden := procAttrs(true)
	if hidden == nil || !hidden.HideWindow {
		t.Fatal("hidden=true 必须设置 HideWindow")
	}
	if hidden.CreationFlags&createNoWindow == 0 {
		t.Fatal("hidden=true 必须带 CREATE_NO_WINDOW")
	}
	if hidden.CreationFlags&createNewProcessGroup == 0 {
		t.Fatal("hidden=true 应带 CREATE_NEW_PROCESS_GROUP，避免父进程 Ctrl+C 连带打断后台清理")
	}

	visible := procAttrs(false)
	if visible == nil {
		t.Fatal("hidden=false 返回了 nil")
	}
	if visible.HideWindow {
		t.Fatal("hidden=false 不能设置 HideWindow，否则可能隐藏新拉起的 GUI 主窗口")
	}
	if visible.CreationFlags&createNoWindow != 0 {
		t.Fatal("hidden=false 不应带 CREATE_NO_WINDOW")
	}
}

func TestWaitPIDGoneOKSelfAndInvalid(t *testing.T) {
	start := time.Now()
	if !waitPIDGoneOK(0, 5*time.Second) {
		t.Fatal("PID 0 应立即返回 true")
	}
	if !waitPIDGoneOK(uint32(os.Getpid()), 5*time.Second) {
		t.Fatal("等待自身 PID 应立即返回，不能死等 5 秒")
	}
	// 不存在的 PID：OpenProcess 返回 ERROR_INVALID_PARAMETER，应立即返回 true
	if !waitPIDGoneOK(0xFFFFFFFE, 5*time.Second) {
		t.Fatal("不存在的 PID 应立即返回 true")
	}
	// 负超时不允许溢出成 INFINITE（约 49 天）
	_ = waitPIDGoneOK(0xFFFFFFFE, -1)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("边界 PID 等待耗时异常: %v", elapsed)
	}
}

func TestClampDiskBytes(t *testing.T) {
	if got := clampDiskBytes(0); got != 0 {
		t.Fatalf("clampDiskBytes(0) = %d", got)
	}
	if got := clampDiskBytes(math.MaxInt64 + 1); got != math.MaxInt64 {
		t.Fatalf("clampDiskBytes 溢出保护失效: %d", got)
	}
}

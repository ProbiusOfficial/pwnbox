package main

import (
	"context"
	"errors"
	"testing"
)

func TestMapInitError(t *testing.T) {
	a := &App{}

	// 用户停止：initCancelled 已置位时任何错误都归一为 errSandboxInitStopped
	a.initCancelled = true
	if err := a.mapInitError(context.Background(), errors.New("ensure VM: boom")); !errors.Is(err, errSandboxInitStopped) {
		t.Fatalf("cancelled map = %v, want errSandboxInitStopped", err)
	}

	// ctx 取消
	a.initCancelled = false
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.mapInitError(ctx, context.Canceled); !errors.Is(err, errSandboxInitStopped) {
		t.Fatalf("ctx canceled map = %v, want errSandboxInitStopped", err)
	}

	// daemon 返回「初始化已停止」
	if err := a.mapInitError(context.Background(), errors.New("auto-start VM failed: 初始化已停止: context canceled")); !errors.Is(err, errSandboxInitStopped) {
		t.Fatalf("daemon stopped map = %v, want errSandboxInitStopped", err)
	}

	// 真实失败原样返回
	realErr := errors.New("create container: image not found")
	if err := a.mapInitError(context.Background(), realErr); !errors.Is(err, realErr) {
		t.Fatalf("real error changed: %v", err)
	}
	if a.mapInitError(context.Background(), nil) != nil {
		t.Fatal("nil error should stay nil")
	}
}

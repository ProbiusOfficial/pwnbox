package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateDaemonAddr(t *testing.T) {
	ok := []string{"", "127.0.0.1:19735", "[::1]:19735", "127.0.0.2:20000"}
	for _, addr := range ok {
		if err := validateDaemonAddr(addr); err != nil {
			t.Fatalf("%q 应当合法: %v", addr, err)
		}
	}
	bad := []string{"127.0.0.1", "localhost:19735", "0.0.0.0:19735", "127.0.0.1:0", "127.0.0.1:70000"}
	for _, addr := range bad {
		if err := validateDaemonAddr(addr); err == nil {
			t.Fatalf("%q 应当被拒绝", addr)
		}
	}
}

func TestValidateProxyBind(t *testing.T) {
	for _, v := range []string{"", "127.0.0.1", "0.0.0.0", "::1"} {
		if err := validateProxyBind(v); err != nil {
			t.Fatalf("%q 应当合法: %v", v, err)
		}
	}
	for _, v := range []string{"localhost", "127.0.0.1:8080", "1.2.3"} {
		if err := validateProxyBind(v); err == nil {
			t.Fatalf("%q 应当被拒绝", v)
		}
	}
}

// QEMU 目录/固件目录必须真的可用，且不能带 QEMU 参数里敏感的逗号引号。
func TestValidateQemuPaths(t *testing.T) {
	empty := t.TempDir()
	if err := validateQemuDir(empty); err == nil {
		t.Fatal("没有 qemu-system 可执行文件的目录应当被拒绝")
	}
	if err := validateQemuBios(empty); err == nil {
		t.Fatal("没有 bios-256k.bin 的目录应当被拒绝")
	}

	bin := filepath.Join(t.TempDir(), "qemu", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, qemuBinaryName()), []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuDir(bin); err != nil {
		t.Fatalf("有 QEMU 二进制的目录应当通过: %v", err)
	}

	bios := t.TempDir()
	if err := os.WriteFile(filepath.Join(bios, "bios-256k.bin"), []byte("fw"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuBios(bios); err != nil {
		t.Fatalf("有 bios 的目录应当通过: %v", err)
	}

	comma := filepath.Join(t.TempDir(), "a,b")
	if err := os.MkdirAll(comma, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateQemuDir(comma); err == nil {
		t.Fatal("含逗号的路径应当被拒绝（QEMU 参数解析会坏）")
	}
}

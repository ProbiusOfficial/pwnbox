//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLinuxUpdateApplierDisabled(t *testing.T) {
	from, target, waitPID := updateApplyArgs([]string{
		"pwnbox", "--apply-update-from=/tmp/pwnbox", "--apply-update-target=/usr/local/bin", "--apply-update-wait=123",
	})
	if from != "" || target != "" || waitPID != 0 {
		t.Fatalf("Linux 不应解析提权助手参数，得到 (%q, %q, %d)", from, target, waitPID)
	}
	if code := runUpdateApplier("/tmp/pwnbox", t.TempDir(), 0); code != 2 {
		t.Fatalf("未实现的提权助手必须返回 2，不能静默成功，实际 %d", code)
	}
}

func TestLinuxApplyUpdateElevatedError(t *testing.T) {
	staging := filepath.Join(t.TempDir(), ".update", "pwnbox")
	err := applyUpdateElevated(staging, "/usr/local/bin")
	if err == nil {
		t.Fatal("只读目录提权替换在 Linux 上应返回错误")
	}
	msg := err.Error()
	if strings.Contains(msg, "当前安装目录不可写") {
		t.Fatalf("错误不应重复 update.go 外层已有的「当前安装目录不可写」前缀：%s", msg)
	}
	if strings.Contains(msg, staging) {
		t.Fatalf("staging 会随 defer 清理，不应引导用户去替换已删除的临时文件：%s", msg)
	}
	if !strings.Contains(msg, "不自动提权") || !strings.Contains(msg, "~/.local/bin") {
		t.Fatalf("应说明 Linux 不自动提权并给出用户可写目录建议：%s", msg)
	}
}

func TestLinuxApplyUpdateToReadOnlyDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 绕过目录权限位，请以普通用户运行该用例")
	}
	newExe := []byte("#!/bin/sh\necho pwnbox-new\n")
	m := ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9", Asset: "pwnbox-9.9.9-linux-amd64",
			Size: int64(len(newExe)), Sha256: sum(newExe),
		},
	}
	srv := newReleaseServer(t, m, map[string][]byte{"pwnbox-9.9.9-linux-amd64": newExe})
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	parent := t.TempDir()
	dir := filepath.Join(parent, "pwnbox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, appExeName()), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)

	err := (&App{}).applyUpdateTo(dir, false)
	if err == nil {
		t.Fatal("只读安装目录在 Linux 上不应自动替换成功")
	}
	if !strings.Contains(err.Error(), "不自动提权") {
		t.Fatalf("只读目录错误应指向手动处理而非等待授权弹窗：%v", err)
	}
	if _, serr := os.Stat(filepath.Join(os.TempDir(), "pwnbox-update-"+strconv.Itoa(os.Getpid()))); serr == nil {
		t.Fatal("临时 staging 目录应在失败后清理")
	}
}

func TestLinuxReplaceExeEnsuresExecBit(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, appExeName())
	next := filepath.Join(dir, "next-bin")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("new-binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := replaceExe(target, next); err != nil {
		t.Fatalf("replaceExe: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, []byte("new-binary")) {
		t.Fatalf("替换后内容不符: %q, err=%v", got, err)
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("更新后的主程序必须带可执行权限，实际 %v", st.Mode().Perm())
	}
	if _, err := os.Stat(target + ".new"); !os.IsNotExist(err) {
		t.Fatal("临时 .new 文件应已落盘改名，不应残留")
	}
}

func TestLinuxApplyUpdateProducesExecutable(t *testing.T) {
	oldExe, err := os.ReadFile("testdata/old.bin")
	if err != nil {
		t.Fatal(err)
	}
	newExe, err := os.ReadFile("testdata/new.bin")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile("testdata/old-to-new.bsdiff")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		delta bool
	}{
		{name: "full", delta: false},
		{name: "delta", delta: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, appExeName()), oldExe, 0o644); err != nil {
				t.Fatal(err)
			}
			m := ManifestV3{
				Schema: 3,
				App: ManifestApp{
					Version: "9.9.9", Asset: appExeName(),
					Size: int64(len(newExe)), Sha256: sum(newExe),
				},
			}
			assets := map[string][]byte{appExeName(): newExe}
			if tc.delta {
				m.App.Patches = []ManifestPatch{{From: appVersion, Asset: "delta.bsdiff", Size: int64(len(patch)), Sha256: sum(patch)}}
				assets = map[string][]byte{"delta.bsdiff": patch}
			}
			srv := newReleaseServer(t, m, assets)
			defer srv.Close()
			t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

			if err := (&App{}).applyUpdateTo(dir, false); err != nil {
				t.Fatalf("applyUpdateTo: %v", err)
			}
			target := filepath.Join(dir, appExeName())
			got, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(got, newExe) {
				t.Fatalf("更新后内容不符: err=%v", err)
			}
			st, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm()&0o111 == 0 {
				t.Fatalf("更新后主程序丢了可执行权限: %v", st.Mode().Perm())
			}
		})
	}
}

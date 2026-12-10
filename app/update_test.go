package main

import (
	"bytes"
	"os"
	"testing"
)

// 样本由 Python bsdiff4 生成，确保测试覆盖真实补丁格式而不是自造的数据。
func TestApplyBSDiff(t *testing.T) {
	old, err := os.ReadFile("testdata/old.bin")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/new.bin")
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile("testdata/old-to-new.bsdiff")
	if err != nil {
		t.Fatal(err)
	}

	got, err := applyBSDiff(old, patch)
	if err != nil {
		t.Fatalf("applyBSDiff: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("还原结果不一致：got %d 字节，want %d 字节", len(got), len(want))
	}
}

func TestApplyBSDiffRejectsGarbage(t *testing.T) {
	if _, err := applyBSDiff([]byte("abc"), []byte("not a patch at all, definitely too short")); err == nil {
		t.Fatal("短补丁应当报错")
	}
	bad := append([]byte("BSDIFF40"), bytes.Repeat([]byte{0xff}, 32)...)
	if _, err := applyBSDiff([]byte("abc"), bad); err == nil {
		t.Fatal("损坏的补丁头应当报错")
	}
}

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.1", "0.1.0", 1},
		{"0.1.0", "0.1.0", 0},
		{"0.1.0", "0.1.1", -1},
		{"0.2.0", "0.10.0", -1},
		{"v0.1.1", "0.1.1", 0},
		{"0.1.0-dev", "0.1.0", -1},
		{"0.1.0", "0.1.0-dev", 1},
		{"0.1.0-dev", "0.1.1", -1},
	}
	for _, c := range cases {
		if got := compareVersion(c.a, c.b); got != c.want {
			t.Errorf("compareVersion(%q,%q)=%d，期望 %d", c.a, c.b, got, c.want)
		}
	}
}

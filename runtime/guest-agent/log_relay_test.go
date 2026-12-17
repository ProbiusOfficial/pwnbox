package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelayLogsPrefixesStdoutAndTeesRawFile(t *testing.T) {
	dir := t.TempDir()
	teePath := filepath.Join(dir, "sub", "containerd.log")
	in := strings.NewReader("time=\"t\" level=info msg=\"starting containerd\"\r\n\nfinal line without newline")
	var out bytes.Buffer
	if err := relayLogs(in, &out, teePath, "containerd"); err != nil {
		t.Fatal(err)
	}
	wantOut := "[containerd] time=\"t\" level=info msg=\"starting containerd\"\n[containerd] final line without newline\n"
	if out.String() != wantOut {
		t.Fatalf("stdout = %q, want %q", out.String(), wantOut)
	}
	tee, err := os.ReadFile(teePath)
	if err != nil {
		t.Fatal(err)
	}
	wantTee := "time=\"t\" level=info msg=\"starting containerd\"\nfinal line without newline\n"
	if string(tee) != wantTee {
		t.Fatalf("tee = %q, want %q", string(tee), wantTee)
	}
	// 追加语义：第二次启动不会覆盖旧日志
	if err := relayLogs(strings.NewReader("second\n"), &out, teePath, "containerd"); err != nil {
		t.Fatal(err)
	}
	tee, _ = os.ReadFile(teePath)
	if !strings.HasPrefix(string(tee), wantTee) || !strings.HasSuffix(string(tee), "second\n") {
		t.Fatalf("tee not appended: %q", string(tee))
	}
}

func TestRelayLogsWithoutTeeOrPrefix(t *testing.T) {
	var out bytes.Buffer
	if err := relayLogs(strings.NewReader("plain\n"), &out, "", ""); err != nil {
		t.Fatal(err)
	}
	if out.String() != "plain\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

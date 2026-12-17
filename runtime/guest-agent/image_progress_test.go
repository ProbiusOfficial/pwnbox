package main

import (
	"bytes"
	"io"
	"log"
	"strings"
	"testing"
)

func TestFormatTransferSize(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{2048, "2.0 KB"},
		{3 << 20, "3.0 MB"},
		{3 << 30, "3.00 GB"},
	}
	for _, tc := range cases {
		if got := formatTransferSize(tc.in); got != tc.want {
			t.Errorf("formatTransferSize(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBlobProgressReaderLogsProgressAndCompletes(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	data := bytes.Repeat([]byte("a"), 600*1024)
	stats := newImageTransferStats()
	rc := io.NopCloser(bytes.NewReader(data))
	pr := newBlobProgressReader(rc, "sha256:0123456789abcdef0123456789abcdef", int64(len(data)), stats)

	got, err := io.ReadAll(pr)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, want %d", len(got), len(data))
	}
	if err := pr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	out := buf.String()
	for _, want := range []string{
		"开始读取镜像层 sha256:0123456789ab",
		"600.0 KB",
		"读取完成",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log output missing %q:\n%s", want, out)
		}
	}
	blobs, total := stats.snapshot()
	if blobs != 1 || total != int64(len(data)) {
		t.Fatalf("stats = (%d, %d), want (1, %d)", blobs, total, len(data))
	}
}

func TestBlobProgressReaderSkipsSmallBlob(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	data := []byte("small")
	rc := io.NopCloser(bytes.NewReader(data))
	pr := newBlobProgressReader(rc, "sha256:deadbeef", int64(len(data)), newImageTransferStats())
	got, err := io.ReadAll(pr)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("ReadAll = (%q, %v)", got, err)
	}
	if buf.Len() != 0 {
		t.Fatalf("small blob should not log progress, got: %s", buf.String())
	}
}

func TestBlobProgressReaderReportsPartialClose(t *testing.T) {
	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut) })

	data := bytes.Repeat([]byte("b"), 512*1024)
	rc := io.NopCloser(bytes.NewReader(data))
	pr := newBlobProgressReader(rc, "sha256:abcdef0123456789", int64(len(data)), newImageTransferStats())
	small := make([]byte, 400*1024)
	if _, err := pr.Read(small); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if err := pr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "读取中止") {
		t.Fatalf("expected partial close log, got: %s", out)
	}
}

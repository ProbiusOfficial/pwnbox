package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCopyFileToGuestRejectsUnsafePaths(t *testing.T) {
	t.Setenv("AGENT_FILE_ROOT", t.TempDir())
	svc := NewAgentServiceWithBackend(newMockBackend())

	tests := []string{
		"/tmp/absolute",
		"../escape",
		"nested/../../escape",
	}
	for _, path := range tests {
		_, err := svc.CopyFileToGuest(context.Background(), &agentv1.CopyFileToGuestRequest{
			Path: path,
			Data: []byte("data"),
			Mode: 0644,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("path %q: expected InvalidArgument, got %v", path, err)
		}
	}
}

func TestCopyAndGetFileFromGuestUsesRestrictedRoot(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENT_FILE_ROOT", root)
	svc := NewAgentServiceWithBackend(newMockBackend())

	_, err := svc.CopyFileToGuest(context.Background(), &agentv1.CopyFileToGuestRequest{
		Path: "nested/file.txt",
		Data: []byte("data"),
		Mode: 0600,
	})
	if err != nil {
		t.Fatalf("copy file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "nested", "file.txt")); err != nil {
		t.Fatalf("expected file under restricted root: %v", err)
	}

	resp, err := svc.GetFileFromGuest(context.Background(), &agentv1.GetFileFromGuestRequest{Path: "nested/file.txt"})
	if err != nil {
		t.Fatalf("get file: %v", err)
	}
	if !bytes.Equal(resp.Data, []byte("data")) {
		t.Fatalf("unexpected data: %q", resp.Data)
	}
}

func TestFileTransferRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	t.Setenv("AGENT_FILE_ROOT", root)
	svc := NewAgentServiceWithBackend(newMockBackend())
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("keep"), 0600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlink not available: %v", err)
	}

	_, err := svc.CopyFileToGuest(context.Background(), &agentv1.CopyFileToGuestRequest{
		Path: "link",
		Data: []byte("overwrite"),
		Mode: 0644,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for symlink write, got %v", err)
	}
	data, err := os.ReadFile(outside)
	if err != nil {
		t.Fatalf("read outside: %v", err)
	}
	if string(data) != "keep" {
		t.Fatalf("outside file was modified: %q", data)
	}

	_, err = svc.GetFileFromGuest(context.Background(), &agentv1.GetFileFromGuestRequest{Path: "link"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected symlink read to fail, got %v", err)
	}
}

func TestCopyFileToGuestRejectsLargePayload(t *testing.T) {
	t.Setenv("AGENT_FILE_ROOT", t.TempDir())
	svc := NewAgentServiceWithBackend(newMockBackend())

	_, err := svc.CopyFileToGuest(context.Background(), &agentv1.CopyFileToGuestRequest{
		Path: "large.bin",
		Data: make([]byte, maxGuestFileBytes+1),
		Mode: 0644,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}
}

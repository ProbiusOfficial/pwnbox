package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeTestSelfPayload(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	prefix := bytes.Repeat([]byte("SFX"), 64)
	body := append([]byte{}, prefix...)
	offset := len(body)
	body = append(body, archive.Bytes()...)
	body = append(body, fmt.Sprintf("%s%d\n", payloadMarker, offset)...)
	if err := os.WriteFile(path, body, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestPayloadExtractPreservesModeAndBlocksTraversal(t *testing.T) {
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	header := &zip.FileHeader{Name: "bin/runtime", Method: zip.Store}
	header.SetMode(0o755)
	w, err := zw.CreateHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("runtime")); err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Create("../outside"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(archive.Bytes()), int64(archive.Len()))
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dst := filepath.Join(parent, "payload")
	payload := &selfPayload{zip: zr}
	if err := payload.extractTo(dst, nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dst, "bin", "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("runtime lost executable mode: %v", info.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(parent, "outside")); !os.IsNotExist(err) {
		t.Fatalf("traversal entry escaped payload root: %v", err)
	}
}

func TestWindowsFullInstallerUsesPayloadSlimAppAndReplacesSamePathSFX(t *testing.T) {
	installDir := t.TempDir()
	target := filepath.Join(installDir, "pwnbox.exe")
	writeTestSelfPayload(t, target, map[string]string{"pwnbox.exe": "payload-slim"})

	payloadDir := t.TempDir()
	slim := filepath.Join(payloadDir, "pwnbox.exe")
	if err := os.WriteFile(slim, []byte("payload-slim"), 0o755); err != nil {
		t.Fatal(err)
	}
	source, err := installerAppSourceFor("windows", "", target, payloadDir)
	if err != nil {
		t.Fatalf("installerAppSourceFor: %v", err)
	}
	if source != slim {
		t.Fatalf("Windows app source = %q, want payload slim app %q", source, slim)
	}
	if got, want := fileSize(source), int64(len("payload-slim")); got != want {
		t.Fatalf("app progress size = %d, want slim size %d", got, want)
	}
	if !hasEmbeddedPayloadMarkerAt(target) || !hasEmbeddedPayloadAt(target) {
		t.Fatal("fixture should retain the old embedded payload marker")
	}
	if !installerNeedsRestart("windows", target, target, source) {
		t.Fatal("same-path old SFX must be replaced by slim app and restarted")
	}
	if got := installerDocumentNamesFor("windows"); len(got) != 2 || got[0] != "LICENSE" || got[1] != "NOTICE" {
		t.Fatalf("Windows release documents = %v", got)
	}
}

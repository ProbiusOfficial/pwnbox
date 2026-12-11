package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pwnbox/runtime/pkg/container"
	imagepkg "pwnbox/runtime/pkg/image"
)

func TestDaemonImageLoadRawStream(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	resp, err := daemonImageLoad(context.Background(), bytes.NewReader(testDockerArchive(t)), imagepkg.LoadOptions{
		Tag: "daemon/load:latest",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Images) != 1 || resp.Images[0].Name != "daemon/load" || resp.Images[0].Tag != "latest" {
		t.Fatalf("images = %#v", resp.Images)
	}

	mgr, err := imagepkg.NewManager(filepath.Join(home, ".helloctf", "images"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get(context.Background(), "daemon/load:latest"); err != nil {
		t.Fatal(err)
	}
}

func TestLoadCommandReadsFileAndPrintsLoadedImage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	archivePath := filepath.Join(t.TempDir(), "image.tar")
	if err := os.WriteFile(archivePath, testDockerArchive(t), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := newLoadCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"-i", archivePath, "--tag", "cli/load:latest"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Loaded image: cli/load:latest") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestDaemonImageLoadEndpointRejectsWrongMethod(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	store, err := container.NewStateStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	startTestDaemonHTTP(t, store)

	_, err = daemonRawRequest(context.Background(), http.MethodGet, "/v1/images/load", nil, "")
	if err == nil || !strings.Contains(err.Error(), "method not allowed") {
		t.Fatalf("error = %v", err)
	}
}

func testDockerArchive(t *testing.T) []byte {
	t.Helper()
	config := []byte(`{"created":"2024-01-02T03:04:05Z","architecture":"amd64","os":"linux","config":{"Cmd":["echo","ok"]}}`)
	layer := testTar(t, map[string][]byte{"hello.txt": []byte("hello")})
	manifest, err := json.Marshal([]map[string]any{
		{
			"Config":   "config.json",
			"RepoTags": []string{"ignored:latest"},
			"Layers":   []string{"layer/layer.tar"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return testTar(t, map[string][]byte{
		"manifest.json":   manifest,
		"config.json":     config,
		"layer/layer.tar": layer,
	})
}

func testTar(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data)), ModTime: time.Unix(0, 0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

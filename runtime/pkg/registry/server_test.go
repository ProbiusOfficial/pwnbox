package registry

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func setupTestStore(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	// 创建 blob
	blobData := []byte("fake layer data")
	blobHash := sha256Hash(blobData)
	os.MkdirAll(filepath.Join(root, "blobs", "sha256"), 0755)
	os.WriteFile(filepath.Join(root, "blobs", "sha256", blobHash), blobData, 0644)

	// 创建 manifest
	manifest := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    "sha256:" + blobHash,
			"size":      len(blobData),
		},
		"layers": []map[string]any{},
	}
	manifestData, _ := json.Marshal(manifest)
	os.MkdirAll(filepath.Join(root, "manifests", "library", "busybox"), 0755)
	os.WriteFile(filepath.Join(root, "manifests", "library", "busybox", "latest.json"), manifestData, 0644)

	return root
}

func TestServer_V2Check(t *testing.T) {
	root := setupTestStore(t)
	srv := NewServer(root, "127.0.0.1:0")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	resp, err := http.Get(fmt.Sprintf("http://%s/v2/", srv.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Error("missing Docker-Distribution-API-Version header")
	}
}

func TestServer_DefaultAddrUsesDynamicPort(t *testing.T) {
	root := setupTestStore(t)
	srv := NewServer(root, "")
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()

	if got := srv.Port(); got <= 0 || got > 65535 {
		t.Fatalf("expected dynamic port, got %d", got)
	}
}

func TestServer_ServeManifest(t *testing.T) {
	root := setupTestStore(t)
	srv := NewServer(root, "127.0.0.1:0")
	srv.Start()
	defer srv.Stop()

	resp, err := http.Get(fmt.Sprintf("http://%s/v2/library/busybox/manifests/latest", srv.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Docker-Content-Digest") == "" {
		t.Error("missing Docker-Content-Digest header")
	}

	body, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("invalid manifest JSON: %v", err)
	}
	if m["schemaVersion"] != float64(2) {
		t.Errorf("unexpected schemaVersion: %v", m["schemaVersion"])
	}
}

func TestServer_ServeBlob(t *testing.T) {
	root := setupTestStore(t)
	srv := NewServer(root, "127.0.0.1:0")
	srv.Start()
	defer srv.Stop()

	blobHash := sha256Hash([]byte("fake layer data"))
	resp, err := http.Get(fmt.Sprintf("http://%s/v2/library/busybox/blobs/sha256:%s", srv.Addr(), blobHash))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "fake layer data" {
		t.Errorf("unexpected blob content: %q", string(body))
	}
}

func TestServer_NotFound(t *testing.T) {
	root := setupTestStore(t)
	srv := NewServer(root, "127.0.0.1:0")
	srv.Start()
	defer srv.Stop()

	resp, err := http.Get(fmt.Sprintf("http://%s/v2/nonexistent/manifests/latest", srv.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Docker-Distribution-API-Version") != "registry/2.0" {
		t.Error("404 should set Docker-Distribution-API-Version")
	}
	var body struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("404 body JSON: %v", err)
	}
	if len(body.Errors) == 0 || body.Errors[0].Code == "" {
		t.Errorf("expected distribution errors array, got %+v", body)
	}
}

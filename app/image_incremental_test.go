package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTarMembers(t *testing.T, path string, members [][2]any) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for _, m := range members {
		name := m[0].(string)
		data := m[1].([]byte)
		hdr := &tar.Header{Name: name, Size: int64(len(data)), Mode: 0o644, Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}

// buildIncrementalFixture 构造一个最小可用的「旧镜像 tar + 新层包 + 增量元数据」。
func buildIncrementalFixture(t *testing.T) (oldTar, layerPath string, inc *ManifestIncremental) {
	t.Helper()
	dir := t.TempDir()
	oldRaw := []byte("old-layer-content")
	oldGz := gzipBytes(t, oldRaw)
	oldDiff := "sha256:" + shaHex(oldRaw)
	oldBlob := "blobs/sha256/" + shaHex(oldGz)

	oldConfig := []byte(`{"architecture":"amd64","rootfs":{"type":"layers","diff_ids":["` + oldDiff + `"]}}`)
	oldManifest := []byte(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` +
		shaHex(oldConfig) + `","size":` + itoa(len(oldConfig)) + `},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` +
		shaHex(oldGz) + `","size":` + itoa(len(oldGz)) + `}]}`)
	oldIndex := []byte(`{"schemaVersion":2,"manifests":[{"digest":"sha256:` + shaHex(oldManifest) + `"}]}`)

	oldTar = filepath.Join(dir, "old.oci.tar")
	writeTarMembers(t, oldTar, [][2]any{
		{"oci-layout", []byte(`{"imageLayoutVersion":"1.0.0"}`)},
		{"blobs/sha256/" + shaHex(oldConfig), oldConfig},
		{"blobs/sha256/" + shaHex(oldManifest), oldManifest},
		{oldBlob, oldGz},
		{"index.json", oldIndex},
	})

	newRaw := []byte("new-layer-content")
	newGz := gzipBytes(t, newRaw)
	newDiff := "sha256:" + shaHex(newRaw)
	layerPath = filepath.Join(dir, "new.layer.tar.gz")
	if err := os.WriteFile(layerPath, newGz, 0o644); err != nil {
		t.Fatal(err)
	}
	newConfig := []byte(`{"architecture":"amd64","rootfs":{"type":"layers","diff_ids":["` + oldDiff + `","` + newDiff + `"]}}`)
	newManifest := []byte(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` +
		shaHex(newConfig) + `","size":` + itoa(len(newConfig)) + `},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` +
		shaHex(oldGz) + `","size":` + itoa(len(oldGz)) + `},{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` +
		shaHex(newGz) + `","size":` + itoa(len(newGz)) + `}]}`)

	inc = &ManifestIncremental{
		From:     "ubuntu24-r3",
		Asset:    "pwnbox-pwn-ubuntu24-r4.layer.tar.gz",
		Size:     int64(len(newGz)),
		Sha256:   shaHex(newGz),
		DiffID:   newDiff,
		Config:   base64.StdEncoding.EncodeToString(newConfig),
		Manifest: base64.StdEncoding.EncodeToString(newManifest),
	}
	return oldTar, layerPath, inc
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestSynthesizeImageArchive(t *testing.T) {
	oldTar, layerPath, inc := buildIncrementalFixture(t)
	out := filepath.Join(t.TempDir(), "new.oci.tar")
	if err := synthesizeImageArchive(oldTar, layerPath, out, inc); err != nil {
		t.Fatalf("synthesizeImageArchive: %v", err)
	}
	manBytes, _ := base64.StdEncoding.DecodeString(inc.Manifest)
	var man ociImageManifest
	if err := json.Unmarshal(manBytes, &man); err != nil {
		t.Fatal(err)
	}
	sizes, err := tarBlobSizes(out)
	if err != nil {
		t.Fatalf("tarBlobSizes: %v", err)
	}
	for _, l := range man.Layers {
		name, _ := tarBlobName(l.Digest)
		if got, ok := sizes[name]; !ok || got != l.Size {
			t.Fatalf("layer blob %s missing or size mismatch: %d/%d", name, got, l.Size)
		}
	}
	cfgName, _ := tarBlobName(man.Config.Digest)
	if got, ok := sizes[cfgName]; !ok || got != man.Config.Size {
		t.Fatalf("config blob missing: %v", sizes)
	}
}

func TestSynthesizeImageArchiveRejectsBadLayer(t *testing.T) {
	oldTar, layerPath, inc := buildIncrementalFixture(t)
	// 篡改层包 → sha 校验失败
	bad := filepath.Join(t.TempDir(), "bad.layer.tar.gz")
	if err := os.WriteFile(bad, []byte("not-a-layer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := synthesizeImageArchive(oldTar, bad, filepath.Join(t.TempDir(), "x.tar"), inc); err == nil {
		t.Fatal("expected sha mismatch error")
	}
	// 旧 tar 缺层 → 失败
	empty := filepath.Join(t.TempDir(), "empty.oci.tar")
	writeTarMembers(t, empty, [][2]any{{"oci-layout", []byte("{}")}})
	if err := synthesizeImageArchive(empty, layerPath, filepath.Join(t.TempDir(), "y.tar"), inc); err == nil {
		t.Fatal("expected missing layer error")
	}
}

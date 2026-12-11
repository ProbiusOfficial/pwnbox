package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"pwnbox/runtime/pkg/image/oci"
)

func TestManagerLoadDockerArchiveGzipAndLayerNormalized(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	archive := gzipBytes(t, dockerArchive(t, []dockerArchiveManifestEntry{
		makeDockerEntry(t, []string{"loadtest:latest"}),
	}))
	res, err := mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || res.Images[0].Name != "loadtest" || res.Images[0].Tag != "latest" {
		t.Fatalf("loaded images = %#v", res.Images)
	}

	info, err := mgr.Get(context.Background(), "loadtest:latest")
	if err != nil {
		t.Fatal(err)
	}
	if info.Arch != "amd64" {
		t.Fatalf("arch = %q, want amd64", info.Arch)
	}

	cfg, err := mgr.GetImageConfig(context.Background(), "loadtest:latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Cmd) != 2 || cfg.Cmd[0] != "-c" || cfg.Cmd[1] != "echo loaded" {
		t.Fatalf("config cmd = %#v", cfg.Cmd)
	}

	layers, err := mgr.GetLayers(context.Background(), "loadtest:latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(layers) != 1 {
		t.Fatalf("layers = %d, want 1", len(layers))
	}
	assertGzipTarLayer(t, layers[0], "hello.txt")

	manifest, err := mgr.GetManifest(context.Background(), "loadtest:latest")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Layers[0].MediaType != mediaTypeOCILayerGzip {
		t.Fatalf("layer media type = %q", manifest.Layers[0].MediaType)
	}
}

func TestManagerLoadDockerArchiveTagsAndOverride(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	archive := dockerArchive(t, []dockerArchiveManifestEntry{
		makeDockerEntry(t, []string{"multi:one", "example.com/lab/pwn-challenge:latest"}),
	})
	res, err := mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 2 {
		t.Fatalf("loaded images = %#v", res.Images)
	}
	if _, err := mgr.Get(context.Background(), "multi:one"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get(context.Background(), "example.com/lab/pwn-challenge:latest"); err != nil {
		t.Fatal(err)
	}

	overrideMgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err = overrideMgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{Tag: "override/ns/img:tag"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || res.Images[0].Name != "override/ns/img" || res.Images[0].Tag != "tag" {
		t.Fatalf("override loaded images = %#v", res.Images)
	}
}

func TestManagerLoadDockerArchiveRejectsInvalidInputs(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	noTag := dockerArchive(t, []dockerArchiveManifestEntry{
		makeDockerEntry(t, nil),
	})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(noTag), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "no usable RepoTags") {
		t.Fatalf("no tag error = %v", err)
	}

	multi := dockerArchive(t, []dockerArchiveManifestEntry{
		makeDockerEntryWithNames(t, []string{"a:latest"}, "a-config.json", "a/layer.tar"),
		makeDockerEntryWithNames(t, []string{"b:latest"}, "b-config.json", "b/layer.tar"),
	})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(multi), LoadOptions{Tag: "single:latest"}); err == nil || !strings.Contains(err.Error(), "one image") {
		t.Fatalf("multi override error = %v", err)
	}

	traversalEntry := makeDockerEntry(t, []string{"bad:latest"})
	traversalEntry.Config = "../config.json"
	traversal := dockerArchive(t, []dockerArchiveManifestEntry{traversalEntry})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(traversal), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("traversal error = %v", err)
	}

	withLink := dockerArchiveWithExtraHeader(t, []dockerArchiveManifestEntry{
		makeDockerEntry(t, []string{"badlink:latest"}),
	}, &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "manifest.json"})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(withLink), LoadOptions{}); err == nil || !strings.Contains(err.Error(), "unsupported link") {
		t.Fatalf("symlink error = %v", err)
	}
}

func TestManagerLoadDockerArchiveAllowsDuplicateIdenticalFiles(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := makeDockerEntry(t, []string{"dupe-identical:latest"})
	archive := dockerArchiveWithDuplicateFiles(t, []dockerArchiveManifestEntry{entry}, []duplicateArchiveFile{
		{name: entry.Layers[0], data: layerTar(t, "hello.txt")},
	})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestManagerLoadDockerArchiveReplacesDuplicateDifferentFiles(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := makeDockerEntry(t, []string{"dupe-replace:latest"})
	archive := dockerArchiveWithDuplicateFiles(t, []dockerArchiveManifestEntry{entry}, []duplicateArchiveFile{
		{name: entry.Layers[0], data: layerTar(t, "replacement.txt")},
	})
	if _, err := mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	layers, err := mgr.GetLayers(context.Background(), "dupe-replace:latest")
	if err != nil {
		t.Fatal(err)
	}
	assertGzipTarLayer(t, layers[0], "replacement.txt")
}

func TestManagerLoadOCIArchiveZstdAndPlatform(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	archive := zstdBytes(t, ociLayoutArchive(t))
	res, err := mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || res.Images[0].Name != "oci/layout" || res.Images[0].Tag != "latest" || res.Images[0].SourceFormat != "oci" {
		t.Fatalf("loaded images = %#v", res.Images)
	}

	info, err := mgr.Get(context.Background(), "oci/layout:latest")
	if err != nil {
		t.Fatal(err)
	}
	if info.Arch != "amd64" {
		t.Fatalf("arch = %q, want amd64", info.Arch)
	}
	layers, err := mgr.GetLayers(context.Background(), "oci/layout:latest")
	if err != nil {
		t.Fatal(err)
	}
	assertGzipTarLayer(t, layers[0], "amd64.txt")
}

func TestManagerLoadOCITopLevelPlatformIndex(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	res, err := mgr.Load(context.Background(), bytes.NewReader(ociTopLevelPlatformArchive(t)), LoadOptions{Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 1 || res.Images[0].Name != "oci/top" {
		t.Fatalf("loaded images = %#v", res.Images)
	}
	info, err := mgr.Get(context.Background(), "oci/top:latest")
	if err != nil {
		t.Fatal(err)
	}
	if info.Arch != "amd64" {
		t.Fatalf("arch = %q, want amd64", info.Arch)
	}
}

func TestManagerLoadRejectsExpandedOverLimit(t *testing.T) {
	old := maxLoadExpandedBytes
	maxLoadExpandedBytes = 4096
	defer func() { maxLoadExpandedBytes = old }()

	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archive := tarArchive(t, map[string][]byte{
		"manifest.json":   mustJSON(t, []dockerArchiveManifestEntry{makeDockerEntry(t, []string{"bomb:latest"})}),
		"config.json":     imageConfig(t, "amd64"),
		"layer/layer.tar": bytes.Repeat([]byte("a"), 8192),
	}, nil)
	_, err = mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{})
	if err == nil || !strings.Contains(err.Error(), "expanded limit") {
		t.Fatalf("Load err = %v, want expanded limit error", err)
	}
	// 已解出的临时文件应被清理
	entries, err := os.ReadDir(mgr.store.GetRoot())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".load-") {
			t.Fatalf("temp load dir %s not cleaned", e.Name())
		}
	}
}

func TestExtractRegularArchiveFileLimit(t *testing.T) {
	target := filepath.Join(t.TempDir(), "out.bin")
	data := bytes.Repeat([]byte("x"), 100)

	n, err := extractRegularArchiveFile(context.Background(), bytes.NewReader(data), target, 50)
	if err == nil || !strings.Contains(err.Error(), "expanded limit") {
		t.Fatalf("err = %v, want expanded limit error", err)
	}
	if n != 51 {
		t.Fatalf("n = %d, want 51", n)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatal("target should not exist after limit error")
	}

	n, err = extractRegularArchiveFile(context.Background(), bytes.NewReader(data), target, 100)
	if err != nil {
		t.Fatal(err)
	}
	if n != 100 {
		t.Fatalf("n = %d, want 100", n)
	}
}

func makeDockerEntry(t *testing.T, repoTags []string) dockerArchiveManifestEntry {
	t.Helper()
	return makeDockerEntryWithNames(t, repoTags, "config.json", "layer/layer.tar")
}

func makeDockerEntryWithNames(t *testing.T, repoTags []string, configName, layerName string) dockerArchiveManifestEntry {
	t.Helper()
	return dockerArchiveManifestEntry{
		Config:   configName,
		RepoTags: repoTags,
		Layers:   []string{layerName},
	}
}

func dockerArchive(t *testing.T, entries []dockerArchiveManifestEntry) []byte {
	t.Helper()
	return dockerArchiveWithExtraHeader(t, entries, nil)
}

func dockerArchiveWithExtraHeader(t *testing.T, entries []dockerArchiveManifestEntry, extra *tar.Header) []byte {
	t.Helper()
	files := make(map[string][]byte)
	for _, entry := range entries {
		files[entry.Config] = imageConfig(t, "amd64")
		for _, layer := range entry.Layers {
			files[layer] = layerTar(t, "hello.txt")
		}
	}
	manifest, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	files["manifest.json"] = manifest
	return tarArchive(t, files, extra)
}

type duplicateArchiveFile struct {
	name string
	data []byte
}

func dockerArchiveWithDuplicateFiles(t *testing.T, entries []dockerArchiveManifestEntry, duplicates []duplicateArchiveFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := make(map[string][]byte)
	for _, entry := range entries {
		files[entry.Config] = imageConfig(t, "amd64")
		for _, layer := range entry.Layers {
			files[layer] = layerTar(t, "hello.txt")
		}
	}
	files["manifest.json"] = mustJSON(t, entries)
	writeTarFiles(t, tw, files)
	for _, duplicate := range duplicates {
		writeTarFile(t, tw, duplicate.name, duplicate.data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func ociLayoutArchive(t *testing.T) []byte {
	t.Helper()
	files := map[string][]byte{
		"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`),
	}

	amdManifestDesc := addOCIManifest(t, files, "amd64", "amd64.txt", true)
	armManifestDesc := addOCIManifest(t, files, "arm64", "arm64.txt", false)
	amdManifestDesc.Platform = &oci.Platform{OS: "linux", Architecture: "amd64"}
	armManifestDesc.Platform = &oci.Platform{OS: "linux", Architecture: "arm64"}

	nestedIndex := oci.Index{
		Versioned: oci.Versioned{SchemaVersion: 2},
		MediaType: "application/vnd.oci.image.index.v1+json",
		Manifests: []oci.Descriptor{amdManifestDesc, armManifestDesc},
	}
	nestedBytes := mustJSON(t, nestedIndex)
	nestedDigest := oci.FromBytes(nestedBytes)
	files["blobs/sha256/"+nestedDigest.Hex()] = nestedBytes

	topIndex := oci.Index{
		Versioned: oci.Versioned{SchemaVersion: 2},
		MediaType: "application/vnd.oci.image.index.v1+json",
		Manifests: []oci.Descriptor{
			{
				MediaType: "application/vnd.oci.image.index.v1+json",
				Digest:    nestedDigest,
				Size:      int64(len(nestedBytes)),
				Annotations: map[string]string{
					ociRefNameAnnotation: "oci/layout:latest",
				},
			},
		},
	}
	files["index.json"] = mustJSON(t, topIndex)
	return tarArchive(t, files, nil)
}

func ociTopLevelPlatformArchive(t *testing.T) []byte {
	t.Helper()
	files := map[string][]byte{
		"oci-layout": []byte(`{"imageLayoutVersion":"1.0.0"}`),
	}
	amdManifestDesc := addOCIManifest(t, files, "amd64", "amd64.txt", false)
	armManifestDesc := addOCIManifest(t, files, "arm64", "arm64.txt", false)
	for i, desc := range []*oci.Descriptor{&amdManifestDesc, &armManifestDesc} {
		arch := "amd64"
		if i == 1 {
			arch = "arm64"
		}
		desc.Platform = &oci.Platform{OS: "linux", Architecture: arch}
		desc.Annotations = map[string]string{ociRefNameAnnotation: "oci/top:latest"}
	}
	topIndex := oci.Index{
		Versioned: oci.Versioned{SchemaVersion: 2},
		MediaType: "application/vnd.oci.image.index.v1+json",
		Manifests: []oci.Descriptor{amdManifestDesc, armManifestDesc},
	}
	files["index.json"] = mustJSON(t, topIndex)
	return tarArchive(t, files, nil)
}

func addOCIManifest(t *testing.T, files map[string][]byte, arch, layerFile string, zstdLayer bool) oci.Descriptor {
	t.Helper()
	config := imageConfig(t, arch)
	configDigest := oci.FromBytes(config)
	files["blobs/sha256/"+configDigest.Hex()] = config

	layer := layerTar(t, layerFile)
	layerMediaType := "application/vnd.oci.image.layer.v1.tar"
	if zstdLayer {
		layer = zstdBytes(t, layer)
		layerMediaType = "application/vnd.oci.image.layer.v1.tar+zstd"
	} else {
		layer = gzipBytes(t, layer)
		layerMediaType = "application/vnd.oci.image.layer.v1.tar+gzip"
	}
	layerDigest := oci.FromBytes(layer)
	files["blobs/sha256/"+layerDigest.Hex()] = layer

	manifest := oci.Manifest{
		Versioned: oci.Versioned{SchemaVersion: 2},
		MediaType: mediaTypeOCIManifest,
		Config: oci.Descriptor{
			MediaType: mediaTypeOCIConfig,
			Digest:    configDigest,
			Size:      int64(len(config)),
		},
		Layers: []oci.Descriptor{
			{
				MediaType: layerMediaType,
				Digest:    layerDigest,
				Size:      int64(len(layer)),
			},
		},
	}
	manifestBytes := mustJSON(t, manifest)
	manifestDigest := oci.FromBytes(manifestBytes)
	files["blobs/sha256/"+manifestDigest.Hex()] = manifestBytes
	return oci.Descriptor{
		MediaType: mediaTypeOCIManifest,
		Digest:    manifestDigest,
		Size:      int64(len(manifestBytes)),
	}
}

func imageConfig(t *testing.T, arch string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"created":      "2024-01-02T03:04:05Z",
		"architecture": arch,
		"os":           "linux",
		"config": map[string]any{
			"Cmd":        []string{"-c", "echo loaded"},
			"Entrypoint": []string{"/bin/sh"},
			"Env":        []string{"A=B"},
			"WorkingDir": "/",
		},
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": []string{oci.FromBytes(layerTar(t, arch+".diff")).String()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func layerTar(t *testing.T, fileName string) []byte {
	t.Helper()
	return tarArchive(t, map[string][]byte{fileName: []byte("hello from " + fileName)}, nil)
}

func tarArchive(t *testing.T, files map[string][]byte, extra *tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeTarFiles(t, tw, files)
	if extra != nil {
		if err := tw.WriteHeader(extra); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeTarFiles(t *testing.T, tw *tar.Writer, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		writeTarFile(t, tw, name, data)
	}
}

func writeTarFile(t *testing.T, tw *tar.Writer, name string, data []byte) {
	t.Helper()
	hdr := &tar.Header{
		Name:    name,
		Mode:    0600,
		Size:    int64(len(data)),
		ModTime: time.Unix(0, 0),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.ModTime = time.Unix(0, 0)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertGzipTarLayer(t *testing.T, data []byte, wantFile string) {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("layer is not gzip: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			t.Fatalf("file %s not found in layer", wantFile)
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == wantFile {
			return
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseLoadPlatformValidatesOSAndArchitecture(t *testing.T) {
	platform, explicit, err := parseLoadPlatform("linux/x86_64")
	if err != nil || !explicit || platform.OS != "linux" || platform.Arch != "amd64" {
		t.Fatalf("parseLoadPlatform alias = (%+v, %v, %v)", platform, explicit, err)
	}
	platform, explicit, err = parseLoadPlatform("linux/aarch64/v8")
	if err != nil || !explicit || platform.Arch != "arm64" || platform.Variant != "v8" {
		t.Fatalf("parseLoadPlatform variant = (%+v, %v, %v)", platform, explicit, err)
	}
	for _, value := range []string{"windows/amd64", "linux/mips", "linux/auto", "linux//v8", "linux/amd64/"} {
		if _, _, err := parseLoadPlatform(value); err == nil {
			t.Errorf("parseLoadPlatform(%q) should fail", value)
		}
	}
}

func TestLoadRejectsExplicitPlatformMismatch(t *testing.T) {
	mgr, err := NewManagerForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := dockerArchiveManifestEntry{Config: "config.json", RepoTags: []string{" mismatch:latest "}, Layers: []string{"layer.tar"}}
	archive := tarArchive(t, map[string][]byte{
		"manifest.json": mustJSON(t, []dockerArchiveManifestEntry{entry}),
		"config.json":   imageConfig(t, "arm64"),
		"layer.tar":     layerTar(t, "rootfs.txt"),
	}, nil)
	_, err = mgr.Load(context.Background(), bytes.NewReader(archive), LoadOptions{Platform: "linux/amd64"})
	if err == nil || !strings.Contains(err.Error(), "want linux/amd64") {
		t.Fatalf("Load platform mismatch error = %v", err)
	}
}

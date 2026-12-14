package image

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pwnbox/runtime/pkg/image/oci"
)

func TestNewStore(t *testing.T) {
	tmpDir := t.TempDir()

	store, err := NewStore(tmpDir)
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}

	if store.root != tmpDir {
		t.Errorf("expected root %s, got %s", tmpDir, store.root)
	}

	// 验证目录结构
	dirs := []string{
		filepath.Join(tmpDir, "blobs", "sha256"),
		filepath.Join(tmpDir, "manifests"),
		filepath.Join(tmpDir, "index"),
	}

	for _, dir := range dirs {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("directory %s should exist", dir)
		}
	}
}

func TestStore_SaveAndGetBlob(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	data := []byte("test blob data")
	dgst := oci.FromBytes(data)

	// 保存 blob
	err := store.SaveBlob(ctx, dgst, data)
	if err != nil {
		t.Fatalf("failed to save blob: %v", err)
	}

	// 获取 blob
	retrieved, err := store.GetBlob(ctx, dgst)
	if err != nil {
		t.Fatalf("failed to get blob: %v", err)
	}

	if string(retrieved) != string(data) {
		t.Errorf("expected data %s, got %s", data, retrieved)
	}
}

func TestStore_HasBlob(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	data := []byte("test blob data")
	dgst := oci.FromBytes(data)

	// 不存在
	if store.HasBlob(ctx, dgst) {
		t.Error("blob should not exist")
	}

	// 保存后存在
	store.SaveBlob(ctx, dgst, data)
	if !store.HasBlob(ctx, dgst) {
		t.Error("blob should exist")
	}
}

func TestStore_SaveAndGetManifest(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	manifest := &oci.Manifest{
		Config: oci.Descriptor{
			MediaType: "application/vnd.oci.image.config.v1+json",
			Digest:    oci.FromString("sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
			Size:      100,
		},
	}

	// 保存 manifest
	err := store.SaveManifest(ctx, "test/image", "latest", manifest)
	if err != nil {
		t.Fatalf("failed to save manifest: %v", err)
	}

	// 获取 manifest
	retrieved, err := store.GetManifest(ctx, "test/image", "latest")
	if err != nil {
		t.Fatalf("failed to get manifest: %v", err)
	}

	if retrieved.Config.Digest != manifest.Config.Digest {
		t.Errorf("expected digest %s, got %s", manifest.Config.Digest, retrieved.Config.Digest)
	}
}

func TestStore_SaveAndGetImageInfo(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	info := &ImageInfo{
		Name:      "test/image",
		Tag:       "latest",
		Digest:    "sha256:test",
		Size:      1024,
		CreatedAt: time.Now().Unix(),
		Layers:    []string{"layer1", "layer2"},
	}

	// 保存镜像信息
	err := store.SaveImageInfo(ctx, info)
	if err != nil {
		t.Fatalf("failed to save image info: %v", err)
	}

	// 获取镜像信息
	retrieved, err := store.GetImageInfo(ctx, "test/image", "latest")
	if err != nil {
		t.Fatalf("failed to get image info: %v", err)
	}

	if retrieved.Name != info.Name {
		t.Errorf("expected name %s, got %s", info.Name, retrieved.Name)
	}

	if len(retrieved.Layers) != len(info.Layers) {
		t.Errorf("expected %d layers, got %d", len(info.Layers), len(retrieved.Layers))
	}
}

func TestStore_ListImages(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	// 保存多个镜像
	images := []*ImageInfo{
		{Name: "test/image1", Tag: "latest", Digest: "sha256:test1", Size: 1024, CreatedAt: time.Now().Unix()},
		{Name: "test/image2", Tag: "v1.0", Digest: "sha256:test2", Size: 2048, CreatedAt: time.Now().Unix()},
		{Name: "test/image3", Tag: "latest", Digest: "sha256:test3", Size: 3072, CreatedAt: time.Now().Unix()},
	}

	for _, img := range images {
		if err := store.SaveImageInfo(ctx, img); err != nil {
			t.Fatalf("failed to save image info: %v", err)
		}
	}

	// 列出镜像
	list, err := store.ListImages(ctx)
	if err != nil {
		t.Fatalf("failed to list images: %v", err)
	}

	if len(list) != len(images) {
		t.Errorf("expected %d images, got %d", len(images), len(list))
	}
}

func TestStore_DeleteImage(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	// 保存镜像
	info := &ImageInfo{
		Name:      "test/image",
		Tag:       "latest",
		Digest:    "sha256:test",
		Size:      1024,
		CreatedAt: time.Now().Unix(),
	}

	manifest := &oci.Manifest{}

	store.SaveImageInfo(ctx, info)
	store.SaveManifest(ctx, "test/image", "latest", manifest)

	// 删除镜像
	err := store.DeleteImage(ctx, "test/image", "latest")
	if err != nil {
		t.Fatalf("failed to delete image: %v", err)
	}

	// 验证已删除
	_, err = store.GetImageInfo(ctx, "test/image", "latest")
	if err == nil {
		t.Error("image should be deleted")
	}

	_, err = store.GetManifest(ctx, "test/image", "latest")
	if err == nil {
		t.Error("manifest should be deleted")
	}
}

func TestStore_GetNonExistentBlob(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	dgst := oci.FromString("non-existent")

	_, err := store.GetBlob(ctx, dgst)
	if err == nil {
		t.Error("expected error when getting non-existent blob")
	}
}

func TestStore_GetNonExistentManifest(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	_, err := store.GetManifest(ctx, "non-existent", "latest")
	if err == nil {
		t.Error("expected error when getting non-existent manifest")
	}
}

func TestStore_GetNonExistentImageInfo(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	_, err := store.GetImageInfo(ctx, "non-existent", "latest")
	if err == nil {
		t.Error("expected error when getting non-existent image info")
	}
}

func TestStore_SaveBlobTwice(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	data := []byte("test blob data")
	dgst := oci.FromBytes(data)

	// 第一次保存
	err := store.SaveBlob(ctx, dgst, data)
	if err != nil {
		t.Fatalf("failed to save blob: %v", err)
	}

	// 第二次保存（应该跳过）
	err = store.SaveBlob(ctx, dgst, data)
	if err != nil {
		t.Fatalf("failed to save blob second time: %v", err)
	}
}

func TestStore_GetRoot(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)

	if store.GetRoot() != tmpDir {
		t.Errorf("expected root %s, got %s", tmpDir, store.GetRoot())
	}
}

func TestStore_SaveBlobStream_Resume(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	data := bytes.Repeat([]byte("Z"), 200)
	dgst := oci.FromBytes(data)

	tmpPath := store.TempBlobPath(dgst)
	prefix := data[:80]
	if err := os.WriteFile(tmpPath, prefix, 0644); err != nil {
		t.Fatal(err)
	}

	_, err := store.SaveBlobStream(ctx, dgst, int64(len(data)), bytes.NewReader(data[80:]), nil)
	if err != nil {
		t.Fatalf("SaveBlobStream resume: %v", err)
	}

	got, err := store.GetBlob(ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("blob mismatch len %d vs %d", len(got), len(data))
	}
}

func TestStore_SaveBlobStream_ConcurrentSameDigest(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	data := bytes.Repeat([]byte("A"), 256*1024)
	dgst := oci.FromBytes(data)

	reader := &blockingReader{
		r:       bytes.NewReader(data),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := store.SaveBlobStream(ctx, dgst, int64(len(data)), reader, nil)
		errs <- err
	}()

	<-reader.entered

	var secondRead atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := store.SaveBlobStream(ctx, dgst, int64(len(data)), countReader{r: bytes.NewReader(data), n: &secondRead}, nil)
		errs <- err
	}()

	time.Sleep(50 * time.Millisecond)
	if secondRead.Load() != 0 {
		t.Fatal("second same-digest writer read before first writer finished")
	}

	close(reader.release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("SaveBlobStream concurrent: %v", err)
		}
	}
	if secondRead.Load() != 0 {
		t.Fatal("second same-digest writer should skip after blob exists")
	}
	if _, err := os.Stat(store.TempBlobPath(dgst)); !os.IsNotExist(err) {
		t.Fatalf("temp blob should not remain, stat err=%v", err)
	}
	got, err := store.GetBlob(ctx, dgst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("blob content mismatch")
	}
}

func TestStore_SaveBlobStream_ErrorPreservesPartForResume(t *testing.T) {
	store, _ := NewStore(t.TempDir())

	prefix := []byte("partial payload ")
	remainder := []byte("complete")
	complete := append(append([]byte(nil), prefix...), remainder...)
	dgst := oci.FromBytes(complete)
	wantErr := errors.New("reader failed")

	_, err := store.SaveBlobStream(context.Background(), dgst, int64(len(complete)), &failingReader{data: prefix, err: wantErr}, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got err %v want %v", err, wantErr)
	}
	partPath := store.TempBlobPath(dgst)
	if got, readErr := os.ReadFile(partPath); readErr != nil || !bytes.Equal(got, prefix) {
		t.Fatalf("part blob = %q, %v; want %q", got, readErr, prefix)
	}
	if _, err := store.SaveBlobStream(context.Background(), dgst, int64(len(complete)), bytes.NewReader(remainder), nil); err != nil {
		t.Fatalf("resume SaveBlobStream: %v", err)
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatalf("part remains after successful resume: %v", err)
	}
}

type blockingReader struct {
	r       *bytes.Reader
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingReader) Read(p []byte) (int, error) {
	r.once.Do(func() {
		close(r.entered)
		<-r.release
	})
	return r.r.Read(p)
}

type countReader struct {
	r *bytes.Reader
	n *atomic.Int32
}

func (r countReader) Read(p []byte) (int, error) {
	r.n.Add(1)
	return r.r.Read(p)
}

type failingReader struct {
	data []byte
	err  error
	done bool
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	copy(p, r.data)
	r.done = true
	return len(r.data), nil
}

func TestStore_CollectGarbage(t *testing.T) {
	tmpDir := t.TempDir()
	store, _ := NewStore(tmpDir)
	ctx := context.Background()

	saveBlob := func(content string) oci.Digest {
		data := []byte(content)
		dgst := oci.FromBytes(data)
		if err := store.SaveBlob(ctx, dgst, data); err != nil {
			t.Fatal(err)
		}
		return dgst
	}
	saveImage := func(name, tag string, config oci.Digest, layers ...oci.Digest) {
		layerStrs := make([]string, 0, len(layers))
		for _, l := range layers {
			layerStrs = append(layerStrs, l.String())
		}
		if err := store.SaveImageInfo(ctx, &ImageInfo{Name: name, Tag: tag, Digest: config.String(), Layers: layerStrs}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveManifest(ctx, name, tag, &oci.Manifest{}); err != nil {
			t.Fatal(err)
		}
	}
	makeOld := func(path string) {
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	shared := saveBlob("shared")
	keepCfg := saveBlob("keep-config")
	dropCfg := saveBlob("drop-config")
	dropLayer := saveBlob("drop-layer")
	orphan := saveBlob("orphan")
	freshCfg := saveBlob("fresh-config")
	freshOrphan := saveBlob("fresh-orphan")

	saveImage("keep/repo", "latest", keepCfg, shared)
	saveImage("drop/repo", "latest", dropCfg, dropLayer)
	saveImage("fresh/repo", "latest", freshCfg)

	// fresh/repo 与 freshOrphan 保持新 mtime，其余设为 2h 前
	makeOld(store.getImageInfoPath("keep/repo", "latest"))
	makeOld(store.getImageInfoPath("drop/repo", "latest"))
	for _, dgst := range []oci.Digest{shared, keepCfg, dropCfg, dropLayer, orphan} {
		makeOld(store.getBlobPath(dgst))
	}

	removedImages, removedBlobs, err := store.CollectGarbage(ctx, map[string]bool{"keep/repo:latest": true}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removedImages != 1 {
		t.Fatalf("removedImages = %d, want 1", removedImages)
	}
	// drop/repo 删除后 dropCfg、dropLayer 不再被引用；orphan 本就无引用
	if removedBlobs != 3 {
		t.Fatalf("removedBlobs = %d, want 3", removedBlobs)
	}
	if _, err := store.GetImageInfo(ctx, "drop/repo", "latest"); err == nil {
		t.Fatal("drop/repo should be removed")
	}
	if _, err := store.GetManifest(ctx, "drop/repo", "latest"); err == nil {
		t.Fatal("drop/repo manifest should be removed")
	}
	if _, err := store.GetImageInfo(ctx, "keep/repo", "latest"); err != nil {
		t.Fatal("keep/repo should be kept")
	}
	if _, err := store.GetImageInfo(ctx, "fresh/repo", "latest"); err != nil {
		t.Fatal("fresh/repo (recent mtime) should be kept")
	}
	for _, dgst := range []oci.Digest{shared, keepCfg, freshCfg, freshOrphan} {
		if !store.HasBlob(ctx, dgst) {
			t.Fatalf("blob %s should be kept", dgst)
		}
	}
	for _, dgst := range []oci.Digest{dropCfg, dropLayer, orphan} {
		if store.HasBlob(ctx, dgst) {
			t.Fatalf("blob %s should be removed", dgst)
		}
	}
}

func TestStoreRejectsUnsafePathsAndInvalidDigests(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	invalid := oci.FromString("sha256:../../outside")
	if err := store.SaveBlob(context.Background(), invalid, []byte("x")); err == nil {
		t.Fatal("SaveBlob accepted invalid digest")
	}
	if _, err := store.GetBlob(context.Background(), invalid); err == nil {
		t.Fatal("GetBlob accepted invalid digest")
	}
	if got := store.TempBlobPath(invalid); got != "" {
		t.Fatalf("TempBlobPath invalid digest = %q, want empty", got)
	}
	if err := store.SaveManifest(context.Background(), "../../outside", "latest", &oci.Manifest{}); err == nil {
		t.Fatal("SaveManifest accepted traversal name")
	}
	if err := store.SaveImageInfo(context.Background(), &ImageInfo{Name: "safe", Tag: "../../outside"}); err == nil {
		t.Fatal("SaveImageInfo accepted traversal tag")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "outside.json")); !os.IsNotExist(err) {
		t.Fatalf("unsafe store path wrote outside root: %v", err)
	}
}

func TestStoreSaveBlobStreamRejectsDescriptorSizeMismatch(t *testing.T) {
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("actual payload")
	dgst := oci.FromBytes(data)
	_, err = store.SaveBlobStream(context.Background(), dgst, int64(len(data)-1), bytes.NewReader(data), nil)
	if err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("SaveBlobStream size mismatch error = %v", err)
	}
	if _, statErr := os.Stat(store.TempBlobPath(dgst)); !os.IsNotExist(statErr) {
		t.Fatalf("size mismatch left temp blob: %v", statErr)
	}
}

package image

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/image/oci"
	"pwnbox/runtime/pkg/keyedmutex"
)

// Store 镜像存储
type Store struct {
	root      string // 存储根目录
	blobLocks keyedmutex.Mutex[oci.Digest]
}

func safeStorePath(root string, elements ...string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", fmt.Errorf("store root is empty")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve store root: %w", err)
	}
	candidate := filepath.Clean(filepath.Join(append([]string{rootAbs}, elements...)...))
	rel, err := filepath.Rel(rootAbs, candidate)
	if err != nil {
		return "", fmt.Errorf("resolve store path: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("store path escapes root: %q", candidate)
	}
	return candidate, nil
}

// NewStore 创建镜像存储
func blobFileMatches(path string, expected oci.Digest, expectedSize int64) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != expectedSize {
		return false
	}
	verifier := expected.Verifier()
	if err := primeVerifierFromReader(verifier, path); err != nil {
		return false
	}
	return verifier.Verified()
}

func NewStore(root string) (*Store, error) {
	if root == "" {
		root = filepath.Join(gbconfig.BaseDir(), "images")
	}

	dirs := []string{
		root,
		filepath.Join(root, "blobs", "sha256"),
		filepath.Join(root, "manifests"),
		filepath.Join(root, "index"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	return &Store{
		root: root,
	}, nil
}

// ImageInfo 镜像信息
type ImageInfo struct {
	Name      string   `json:"name"`
	Tag       string   `json:"tag"`
	Digest    string   `json:"digest"`
	Size      int64    `json:"size"`
	CreatedAt int64    `json:"created_at"`
	Layers    []string `json:"layers"`
	Arch      string   `json:"arch,omitempty"`
	// Pinned 标记经 load 导入的镜像：registry 拉不到，GC 不得删除
	Pinned bool `json:"pinned,omitempty"`
}

// SaveBlob 保存 blob
func (s *Store) SaveBlob(ctx context.Context, dgst oci.Digest, data []byte) error {
	blobPath, err := s.blobPath(dgst)
	if err != nil {
		return fmt.Errorf("invalid blob digest: %w", err)
	}
	if actual := oci.FromBytes(data); actual != dgst {
		return fmt.Errorf("digest mismatch: data is %s, expected %s", actual, dgst)
	}

	if blobFileMatches(blobPath, dgst, int64(len(data))) {
		return nil
	}
	if _, err := os.Stat(blobPath); err == nil {
		if err := os.Remove(blobPath); err != nil {
			return fmt.Errorf("remove invalid existing blob: %w", err)
		}
	}

	tmpPath := blobPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("failed to write blob: %w", err)
	}

	if err := os.Rename(tmpPath, blobPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to rename blob: %w", err)
	}

	return nil
}

// TempBlobPath returns the path to the in-progress download file for a blob.
func (s *Store) TempBlobPath(dgst oci.Digest) string {
	path, err := s.blobPath(dgst)
	if err != nil {
		return ""
	}
	return path + ".part"
}

// SaveBlobStream writes a blob from r, verifies expected digest, and renames into place.
// If expectedTotal > 0 and a .part file exists with size in (0, expectedTotal), the existing
// bytes are hashed first and r must yield only the remainder (caller uses HTTP Range).
// Progress callbacks receive cumulative logical offset in the blob (including any resumed prefix).
func (s *Store) SaveBlobStream(ctx context.Context, expected oci.Digest, expectedTotal int64, r io.Reader, onProgress func(written int64)) (written int64, err error) {
	if expectedTotal < 0 {
		return 0, fmt.Errorf("invalid blob size %d for %s", expectedTotal, expected)
	}
	blobPath, pathErr := s.blobPath(expected)
	if pathErr != nil {
		return 0, fmt.Errorf("invalid blob digest: %w", pathErr)
	}
	unlock := s.lockBlob(expected)
	defer unlock()

	if blobFileMatches(blobPath, expected, expectedTotal) {
		return expectedTotal, nil
	}
	if _, statErr := os.Stat(blobPath); statErr == nil {
		if err := os.Remove(blobPath); err != nil {
			return 0, fmt.Errorf("remove invalid existing blob: %w", err)
		}
	}

	tmpPath := s.TempBlobPath(expected)
	v := expected.Verifier()

	var f *os.File
	var resumePrefix int64
	fileClosed := false
	discardPart := false

	if st, errSt := os.Stat(tmpPath); errSt == nil && st.Size() > 0 {
		if expectedTotal > 0 && st.Size() > expectedTotal {
			os.Remove(tmpPath)
		} else if expectedTotal > 0 && st.Size() == expectedTotal {
			if err := primeVerifierFromReader(v, tmpPath); err != nil {
				os.Remove(tmpPath)
			} else if v.Verified() {
				if err := os.Rename(tmpPath, blobPath); err != nil {
					os.Remove(tmpPath)
					return 0, err
				}
				return st.Size(), nil
			} else {
				os.Remove(tmpPath)
			}
			v = expected.Verifier()
		} else if expectedTotal > 0 && st.Size() < expectedTotal {
			if err := primeVerifierFromReader(v, tmpPath); err != nil {
				os.Remove(tmpPath)
				v = expected.Verifier()
			} else {
				resumePrefix = st.Size()
				f, err = os.OpenFile(tmpPath, os.O_APPEND|os.O_WRONLY, 0644)
				if err != nil {
					os.Remove(tmpPath)
					return 0, fmt.Errorf("open blob part append: %w", err)
				}
			}
		} else if expectedTotal == 0 {
			os.Remove(tmpPath)
		}
	}

	if f == nil {
		f, err = os.Create(tmpPath)
		if err != nil {
			os.Remove(tmpPath)
			return 0, fmt.Errorf("create blob part: %w", err)
		}
		resumePrefix = 0
		v = expected.Verifier()
	}

	defer func() {
		if err != nil {
			if f != nil && !fileClosed {
				_ = f.Close()
				fileClosed = true
			}
			if discardPart {
				_ = os.Remove(tmpPath)
			}
		}
	}()

	mw := io.MultiWriter(f, v)
	buf := make([]byte, 32*1024)
	written = resumePrefix
	if onProgress != nil && resumePrefix > 0 {
		onProgress(written)
	}
	remaining := expectedTotal - resumePrefix
	if remaining < 0 {
		remaining = 0
	}
	reader := io.LimitReader(r, remaining+1)
	for {
		if ctx.Err() != nil {
			err = ctx.Err()
			return written, err
		}
		n, rerr := reader.Read(buf)
		if n > 0 {
			_, werr := mw.Write(buf[:n])
			if werr != nil {
				err = werr
				return written, err
			}
			written += int64(n)
			if onProgress != nil {
				onProgress(written)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			err = rerr
			return written, err
		}
	}
	if cerr := f.Close(); cerr != nil {
		err = cerr
		return written, err
	}
	fileClosed = true
	if written != expectedTotal {
		discardPart = true
		err = fmt.Errorf("size mismatch for %s: got %d bytes, expected %d", expected, written, expectedTotal)
		return written, err
	}
	if !v.Verified() {
		discardPart = true
		err = fmt.Errorf("digest mismatch for %s", expected)
		return written, err
	}
	if err = os.Rename(tmpPath, blobPath); err != nil {
		return written, fmt.Errorf("rename blob: %w", err)
	}
	return written, nil
}

func (s *Store) lockBlob(dgst oci.Digest) func() {
	return s.blobLocks.Lock(dgst)
}

func primeVerifierFromReader(v oci.Verifier, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 32*1024)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			if _, werr := v.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// GetBlob 获取 blob
func (s *Store) GetBlob(ctx context.Context, dgst oci.Digest) ([]byte, error) {
	blobPath, err := s.blobPath(dgst)
	if err != nil {
		return nil, fmt.Errorf("invalid blob digest: %w", err)
	}

	data, err := os.ReadFile(blobPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("blob %s not found", dgst)
		}
		return nil, err
	}

	return data, nil
}

// HasBlob 检查 blob 是否存在
func (s *Store) HasBlob(ctx context.Context, dgst oci.Digest) bool {
	blobPath, err := s.blobPath(dgst)
	if err != nil {
		return false
	}
	_, err = os.Stat(blobPath)
	return err == nil
}

// SaveManifest 保存 manifest
func (s *Store) SaveManifest(ctx context.Context, name, tag string, manifest *oci.Manifest) error {
	manifestPath, err := s.manifestPath(name, tag)
	if err != nil {
		return fmt.Errorf("invalid manifest path: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(manifestPath), 0755); err != nil {
		return fmt.Errorf("failed to create manifest directory: %w", err)
	}

	data, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	// 原子写：tmp + rename，guest 并发读取时只会看到完整旧内容或完整新内容
	tmpPath := manifestPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return fmt.Errorf("failed to write manifest: %w", err)
	}
	if err := os.Rename(tmpPath, manifestPath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to rename manifest: %w", err)
	}

	return nil
}

// GetManifest 获取 manifest
func (s *Store) GetManifest(ctx context.Context, name, tag string) (*oci.Manifest, error) {
	manifestPath, err := s.manifestPath(name, tag)
	if err != nil {
		return nil, fmt.Errorf("invalid manifest path: %w", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("manifest %s:%s not found", name, tag)
		}
		return nil, err
	}

	var manifest oci.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("failed to unmarshal manifest: %w", err)
	}

	return &manifest, nil
}

// SaveImageInfo 保存镜像信息
func (s *Store) SaveImageInfo(ctx context.Context, info *ImageInfo) error {
	if info == nil {
		return fmt.Errorf("image info is nil")
	}
	indexPath, err := s.imageInfoPath(info.Name, info.Tag)
	if err != nil {
		return fmt.Errorf("invalid image index path: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(indexPath), 0755); err != nil {
		return fmt.Errorf("failed to create index directory: %w", err)
	}

	data, err := json.Marshal(info)
	if err != nil {
		return fmt.Errorf("failed to marshal image info: %w", err)
	}

	if err := os.WriteFile(indexPath, data, 0644); err != nil {
		return fmt.Errorf("failed to write image info: %w", err)
	}

	return nil
}

// GetImageInfo 获取镜像信息
func (s *Store) GetImageInfo(ctx context.Context, name, tag string) (*ImageInfo, error) {
	indexPath, err := s.imageInfoPath(name, tag)
	if err != nil {
		return nil, fmt.Errorf("invalid image index path: %w", err)
	}

	data, err := os.ReadFile(indexPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("image %s:%s not found", name, tag)
		}
		return nil, err
	}

	var info ImageInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("failed to unmarshal image info: %w", err)
	}

	return &info, nil
}

// ListImages 列出所有镜像
func (s *Store) ListImages(ctx context.Context) ([]*ImageInfo, error) {
	indexDir := filepath.Join(s.root, "index")

	var images []*ImageInfo

	err := filepath.Walk(indexDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		var imgInfo ImageInfo
		if err := json.Unmarshal(data, &imgInfo); err != nil {
			return err
		}

		images = append(images, &imgInfo)
		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list images: %w", err)
	}

	return images, nil
}

// DeleteImage 删除镜像
func (s *Store) DeleteImage(ctx context.Context, name, tag string) error {
	manifestPath, err := s.manifestPath(name, tag)
	if err != nil {
		return fmt.Errorf("invalid manifest path: %w", err)
	}
	if err := os.Remove(manifestPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete manifest: %w", err)
	}

	indexPath, err := s.imageInfoPath(name, tag)
	if err != nil {
		return fmt.Errorf("invalid image index path: %w", err)
	}
	if err := os.Remove(indexPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to delete image info: %w", err)
	}

	// 清理该镜像独占的 blobs
	s.gcBlobs(ctx)

	return nil
}

func (s *Store) blobPath(dgst oci.Digest) (string, error) {
	if err := dgst.Validate(); err != nil {
		return "", err
	}
	return safeStorePath(s.root, "blobs", dgst.Algorithm().String(), dgst.Hex())
}

func (s *Store) manifestPath(name, tag string) (string, error) {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(tag) == "" {
		return "", fmt.Errorf("manifest name and tag are required")
	}
	base, err := safeStorePath(s.root, "manifests")
	if err != nil {
		return "", err
	}
	return safeStorePath(base, filepath.FromSlash(name), tag+".json")
}

func (s *Store) imageInfoPath(name, tag string) (string, error) {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(tag) == "" {
		return "", fmt.Errorf("image name and tag are required")
	}
	base, err := safeStorePath(s.root, "index")
	if err != nil {
		return "", err
	}
	return safeStorePath(base, filepath.FromSlash(name), tag+".json")
}

// getBlobPath keeps internal call sites concise; public operations use blobPath
// directly so invalid input is returned as an error.
func (s *Store) getBlobPath(dgst oci.Digest) string {
	path, _ := s.blobPath(dgst)
	return path
}

func (s *Store) getManifestPath(name, tag string) string {
	path, _ := s.manifestPath(name, tag)
	return path
}

func (s *Store) getImageInfoPath(name, tag string) string {
	path, _ := s.imageInfoPath(name, tag)
	return path
}

// GetRoot 获取存储根目录
func (s *Store) GetRoot() string {
	return s.root
}

// gcBlobs 清理未被任何镜像引用的 blobs
func (s *Store) gcBlobs(ctx context.Context) {
	// 收集所有镜像引用的 digest
	referenced := make(map[string]bool)

	images, err := s.ListImages(ctx)
	if err != nil {
		return
	}

	for _, img := range images {
		// config digest
		referenced[img.Digest] = true
		// layer digests
		for _, layer := range img.Layers {
			referenced[layer] = true
		}
	}

	// 扫描 blobs 目录，删除未引用的
	blobDir := filepath.Join(s.root, "blobs", "sha256")
	entries, err := os.ReadDir(blobDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// 跳过 SaveBlobStream 正在追加的下载中临时文件
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.HasSuffix(entry.Name(), ".part") {
			continue
		}
		fullDigest := "sha256:" + entry.Name()
		if !referenced[fullDigest] {
			os.Remove(filepath.Join(blobDir, entry.Name()))
		}
	}
}

// CollectGarbage 删除未被 keepRefs（StoreName:Tag）引用的镜像，以及未被任何剩余镜像引用的 blob。
// 仅删除 mtime 早于 minAge 的文件，避免误删正在写入的镜像/blob；单个文件删除失败跳过，宁可漏删不可误删。
func (s *Store) CollectGarbage(ctx context.Context, keepRefs map[string]bool, minAge time.Duration) (removedImages, removedBlobs int, err error) {
	images, err := s.ListImages(ctx)
	if err != nil {
		return 0, 0, err
	}
	cutoff := time.Now().Add(-minAge)
	kept := make([]*ImageInfo, 0, len(images))
	for _, img := range images {
		// Pinned 镜像来自 load 导入，registry 无法 re-pull，删除即永久损坏
		if img == nil || img.Pinned || keepRefs[img.Name+":"+img.Tag] || !fileOlderThan(s.getImageInfoPath(img.Name, img.Tag), cutoff) {
			kept = append(kept, img)
			continue
		}
		if err := os.Remove(s.getManifestPath(img.Name, img.Tag)); err != nil && !os.IsNotExist(err) {
			kept = append(kept, img)
			continue
		}
		if err := os.Remove(s.getImageInfoPath(img.Name, img.Tag)); err != nil && !os.IsNotExist(err) {
			kept = append(kept, img)
			continue
		}
		removedImages++
	}

	referenced := make(map[string]bool)
	for _, img := range kept {
		referenced[img.Digest] = true
		for _, layer := range img.Layers {
			referenced[layer] = true
		}
	}
	blobDir := filepath.Join(s.root, "blobs", "sha256")
	entries, err := os.ReadDir(blobDir)
	if err != nil {
		return removedImages, removedBlobs, nil
	}
	for _, entry := range entries {
		if entry.IsDir() || referenced["sha256:"+entry.Name()] || strings.HasSuffix(entry.Name(), ".tmp") || strings.HasSuffix(entry.Name(), ".part") {
			continue
		}
		info, statErr := entry.Info()
		if statErr != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(blobDir, entry.Name())); err == nil {
			removedBlobs++
		}
	}
	return removedImages, removedBlobs, nil
}

func fileOlderThan(path string, cutoff time.Time) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	return st.ModTime().Before(cutoff)
}

package image

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
	"pwnbox/runtime/pkg/image/oci"
	"pwnbox/runtime/pkg/paths"
)

const (
	mediaTypeOCIManifest  = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeOCIConfig    = "application/vnd.oci.image.config.v1+json"
	mediaTypeOCILayerGzip = "application/vnd.oci.image.layer.v1.tar+gzip"

	ociRefNameAnnotation = "org.opencontainers.image.ref.name"
)

// maxLoadExpandedBytes 限制单个镜像包解压后的总字节数（防 tar 炸弹写满磁盘）。var 以便测试覆盖。
var maxLoadExpandedBytes int64 = 20 << 30

// LoadOptions controls image archive import.
type LoadOptions struct {
	Tag      string `json:"tag,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// LoadedImage describes one image tag loaded from an archive.
type LoadedImage struct {
	Name         string `json:"name"`
	Tag          string `json:"tag"`
	Digest       string `json:"digest"`
	Size         int64  `json:"size"`
	SourceFormat string `json:"source_format"`
}

// LoadResult is returned by Manager.Load.
type LoadResult struct {
	Images []LoadedImage `json:"images"`
}

type dockerArchiveManifestEntry struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

type loadPlatform struct {
	OS      string
	Arch    string
	Variant string
}

// Load imports a Docker archive or OCI image layout archive into the local image store.
func (m *Manager) Load(ctx context.Context, r io.Reader, opts LoadOptions) (*LoadResult, error) {
	if r == nil {
		return nil, fmt.Errorf("archive reader is required")
	}
	opts.Tag = strings.TrimSpace(opts.Tag)
	opts.Platform = strings.TrimSpace(opts.Platform)

	platform, explicitPlatform, err := parseLoadPlatform(opts.Platform)
	if err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp(m.store.GetRoot(), ".load-*")
	if err != nil {
		return nil, fmt.Errorf("create load temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if err := extractImageArchive(ctx, r, tmpDir); err != nil {
		return nil, err
	}

	hasDockerManifest := extractedRegularFile(tmpDir, "manifest.json")
	hasOCILayout := extractedRegularFile(tmpDir, "oci-layout") && extractedRegularFile(tmpDir, "index.json")
	if hasDockerManifest && hasOCILayout {
		return nil, fmt.Errorf("archive contains both Docker manifest.json and OCI oci-layout/index.json")
	}

	seen := make(map[string]bool)
	switch {
	case hasDockerManifest:
		return m.loadDockerArchive(ctx, tmpDir, opts, platform, explicitPlatform, seen)
	case hasOCILayout:
		return m.loadOCIArchive(ctx, tmpDir, opts, platform, explicitPlatform, seen)
	default:
		return nil, fmt.Errorf("unsupported image archive: expected Docker manifest.json or OCI oci-layout/index.json")
	}
}

func parseLoadPlatform(s string) (loadPlatform, bool, error) {
	if strings.TrimSpace(s) == "" {
		arch, err := paths.ResolveGuestArch()
		if err != nil {
			return loadPlatform{}, false, err
		}
		return loadPlatform{OS: "linux", Arch: arch}, paths.GuestArchExplicit(), nil
	}
	parts := strings.Split(strings.ToLower(strings.TrimSpace(s)), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" || (len(parts) == 3 && parts[2] == "") {
		return loadPlatform{}, true, fmt.Errorf("invalid platform %q: expected os/arch[/variant]", s)
	}
	if parts[0] != "linux" {
		return loadPlatform{}, true, fmt.Errorf("unsupported platform OS %q: want linux", parts[0])
	}
	arch, err := paths.ParseArch(parts[1])
	if err != nil || arch == "" {
		if err == nil {
			err = fmt.Errorf("architecture is required")
		}
		return loadPlatform{}, true, fmt.Errorf("invalid platform %q: %w", s, err)
	}
	p := loadPlatform{OS: "linux", Arch: arch}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p, true, nil
}

func extractImageArchive(ctx context.Context, r io.Reader, dest string) error {
	ar, cleanup, err := decompressedArchiveReader(r)
	if err != nil {
		return err
	}
	defer cleanup()

	tr := tar.NewReader(ar)
	var expanded int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read archive: %w", err)
		}

		if isArchiveRootEntry(hdr.Name) {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("archive root entry must be a directory")
		}
		name, err := cleanArchiveName(hdr.Name)
		if err != nil {
			return err
		}
		target, err := safeArchivePath(dest, name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				return fmt.Errorf("create archive directory %s: %w", name, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return fmt.Errorf("create parent directory for %s: %w", name, err)
			}
			n, err := extractRegularArchiveFile(ctx, tr, target, maxLoadExpandedBytes-expanded)
			expanded += n
			if err != nil {
				return fmt.Errorf("extract archive file %s: %w", name, err)
			}
		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("archive entry %s uses unsupported link type", name)
		default:
			return fmt.Errorf("archive entry %s has unsupported type %d", name, hdr.Typeflag)
		}
	}
}

// extractRegularArchiveFile 解出单个文件，返回解压字节数；累计超过 remaining 时报错中止。
func extractRegularArchiveFile(ctx context.Context, r io.Reader, target string, remaining int64) (int64, error) {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	tmpHash := sha256.New()
	size, err := copyWithContext(ctx, io.MultiWriter(tmp, tmpHash), io.LimitReader(r, remaining+1))
	if err != nil {
		_ = tmp.Close()
		return size, err
	}
	if size > remaining {
		_ = tmp.Close()
		return size, fmt.Errorf("archive exceeds 20GB expanded limit (%d bytes)", maxLoadExpandedBytes)
	}
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return size, err
	}
	if err := tmp.Close(); err != nil {
		return size, err
	}

	if same, err := sameRegularFileContent(target, size, tmpHash.Sum(nil)); err != nil {
		return size, err
	} else if same {
		return size, nil
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return size, err
	}
	removeTmp = false
	return size, nil
}

func sameRegularFileContent(path string, size int64, sum []byte) (bool, error) {
	st, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !st.Mode().IsRegular() {
		return false, fmt.Errorf("%s exists and is not a regular file", path)
	}
	if st.Size() != size {
		return false, nil
	}
	existing, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer existing.Close()
	h := sha256.New()
	if _, err := io.Copy(h, existing); err != nil {
		return false, err
	}
	return string(h.Sum(nil)) == string(sum), nil
}

func isArchiveRootEntry(name string) bool {
	name = strings.ReplaceAll(name, "\\", "/")
	return path.Clean(name) == "."
}

func decompressedArchiveReader(r io.Reader) (io.Reader, func() error, error) {
	br := bufio.NewReader(r)
	magic, _ := br.Peek(6)
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		gr, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, fmt.Errorf("open gzip archive: %w", err)
		}
		return gr, gr.Close, nil
	case len(magic) >= 3 && string(magic[:3]) == "BZh":
		return bzip2.NewReader(br), func() error { return nil }, nil
	case len(magic) >= 6 && magic[0] == 0xfd && magic[1] == 0x37 && magic[2] == 0x7a && magic[3] == 0x58 && magic[4] == 0x5a && magic[5] == 0x00:
		xr, err := xz.NewReader(br)
		if err != nil {
			return nil, nil, fmt.Errorf("open xz archive: %w", err)
		}
		return xr, func() error { return nil }, nil
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, nil, fmt.Errorf("open zstd archive: %w", err)
		}
		return zr, func() error { zr.Close(); return nil }, nil
	default:
		return br, func() error { return nil }, nil
	}
}

func cleanArchiveName(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("archive contains an empty path")
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("archive path %q contains a NUL byte", name)
	}
	name = strings.ReplaceAll(name, "\\", "/")
	cleaned := path.Clean(name)
	if cleaned == "." || cleaned == "" || path.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("archive path %q is not allowed", name)
	}
	return cleaned, nil
}

func safeArchivePath(root, rel string) (string, error) {
	cleaned, err := cleanArchiveName(rel)
	if err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, filepath.FromSlash(cleaned))
	relToRoot, err := filepath.Rel(rootAbs, target)
	if err != nil {
		return "", err
	}
	if relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) || filepath.IsAbs(relToRoot) {
		return "", fmt.Errorf("archive path %q escapes extraction root", rel)
	}
	return target, nil
}

func extractedRegularFile(root, rel string) bool {
	p, err := safeArchivePath(root, rel)
	if err != nil {
		return false
	}
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular()
}

func extractedFilePath(root, rel string) (string, error) {
	p, err := safeArchivePath(root, rel)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(p)
	if err != nil {
		return "", fmt.Errorf("archive file %s not found: %w", rel, err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("archive file %s is not a regular file", rel)
	}
	return p, nil
}

func (m *Manager) loadDockerArchive(ctx context.Context, root string, opts LoadOptions, platform loadPlatform, explicitPlatform bool, seen map[string]bool) (*LoadResult, error) {
	manifestPath, err := extractedFilePath(root, "manifest.json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read Docker manifest.json: %w", err)
	}
	var entries []dockerArchiveManifestEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parse Docker manifest.json: %w", err)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("Docker archive contains no images")
	}
	if opts.Tag != "" && len(entries) != 1 {
		return nil, fmt.Errorf("--tag can only be used with Docker archives containing one image")
	}

	result := &LoadResult{}
	for _, entry := range entries {
		targets, err := dockerEntryTargets(entry, opts.Tag)
		if err != nil {
			return nil, err
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("Docker archive entry %s has no usable RepoTags; use --tag", entry.Config)
		}

		configPath, err := extractedFilePath(root, entry.Config)
		if err != nil {
			return nil, fmt.Errorf("Docker config %s: %w", entry.Config, err)
		}
		configDesc, configData, err := m.saveConfigFromFile(ctx, configPath)
		if err != nil {
			return nil, err
		}
		layers := make([]oci.Descriptor, 0, len(entry.Layers))
		for _, layerName := range entry.Layers {
			layerPath, err := extractedFilePath(root, layerName)
			if err != nil {
				return nil, fmt.Errorf("Docker layer %s: %w", layerName, err)
			}
			desc, err := m.gzipLayerFile(ctx, layerPath, root, nil)
			if err != nil {
				return nil, fmt.Errorf("import Docker layer %s: %w", layerName, err)
			}
			layers = append(layers, desc)
		}

		manifest := &oci.Manifest{
			Versioned: oci.Versioned{SchemaVersion: 2},
			MediaType: mediaTypeOCIManifest,
			Config:    configDesc,
			Layers:    layers,
		}
		var expectedPlatform *loadPlatform
		if explicitPlatform {
			expectedPlatform = &platform
		}
		loaded, err := m.saveLoadedManifest(ctx, manifest, configData, targets, "docker", expectedPlatform, seen)
		if err != nil {
			return nil, err
		}
		result.Images = append(result.Images, loaded...)
	}
	return result, nil
}

func dockerEntryTargets(entry dockerArchiveManifestEntry, overrideTag string) ([]ImageReference, error) {
	if overrideTag != "" {
		ref, err := ParseImageReference(overrideTag)
		if err != nil {
			return nil, fmt.Errorf("parse --tag: %w", err)
		}
		return []ImageReference{ref}, nil
	}

	var refs []ImageReference
	for _, repoTag := range entry.RepoTags {
		repoTag = strings.TrimSpace(repoTag)
		if repoTag == "" || repoTag == "<none>:<none>" {
			continue
		}
		ref, err := ParseImageReference(repoTag)
		if err != nil {
			return nil, fmt.Errorf("parse Docker RepoTag %q: %w", repoTag, err)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func (m *Manager) loadOCIArchive(ctx context.Context, root string, opts LoadOptions, platform loadPlatform, explicitPlatform bool, seen map[string]bool) (*LoadResult, error) {
	indexPath, err := extractedFilePath(root, "index.json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return nil, fmt.Errorf("read OCI index.json: %w", err)
	}
	var index oci.Index
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("parse OCI index.json: %w", err)
	}
	if len(index.Manifests) == 0 {
		return nil, fmt.Errorf("OCI index contains no manifests")
	}

	result := &LoadResult{}
	groups, err := ociTopLevelGroups(index.Manifests, opts.Tag)
	if err != nil {
		return nil, err
	}

	for _, group := range groups {
		target, err := ParseImageReference(group.ref)
		if err != nil {
			return nil, fmt.Errorf("parse OCI ref %q: %w", group.ref, err)
		}
		desc, err := chooseOCIGroupDescriptor(group.descs, platform, explicitPlatform)
		if err != nil {
			return nil, err
		}
		manifest, err := resolveOCIDescriptorToManifest(ctx, root, desc, platform, explicitPlatform)
		if err != nil {
			return nil, err
		}
		normalized, configData, err := m.normalizeOCILoadManifest(ctx, root, manifest)
		if err != nil {
			return nil, err
		}
		var expectedPlatform *loadPlatform
		if explicitPlatform {
			expectedPlatform = &platform
		}
		loaded, err := m.saveLoadedManifest(ctx, normalized, configData, []ImageReference{target}, "oci", expectedPlatform, seen)
		if err != nil {
			return nil, err
		}
		result.Images = append(result.Images, loaded...)
	}
	return result, nil
}

type ociTopLevelGroup struct {
	ref   string
	descs []oci.Descriptor
}

func ociTopLevelGroups(descs []oci.Descriptor, overrideTag string) ([]ociTopLevelGroup, error) {
	if overrideTag != "" {
		if len(descs) > 1 && !hasPlatformDescriptors(descs) {
			return nil, fmt.Errorf("--tag can only be used with OCI archives containing one image")
		}
		return []ociTopLevelGroup{{ref: overrideTag, descs: descs}}, nil
	}

	order := make([]string, 0, len(descs))
	groups := make(map[string][]oci.Descriptor)
	for _, desc := range descs {
		ref := strings.TrimSpace(desc.Annotations[ociRefNameAnnotation])
		if ref == "" {
			return nil, fmt.Errorf("OCI image descriptor %s has no %s annotation; use --tag", desc.Digest, ociRefNameAnnotation)
		}
		if _, ok := groups[ref]; !ok {
			order = append(order, ref)
		}
		groups[ref] = append(groups[ref], desc)
	}

	out := make([]ociTopLevelGroup, 0, len(order))
	for _, ref := range order {
		out = append(out, ociTopLevelGroup{ref: ref, descs: groups[ref]})
	}
	return out, nil
}

func chooseOCIGroupDescriptor(descs []oci.Descriptor, platform loadPlatform, explicitPlatform bool) (oci.Descriptor, error) {
	if len(descs) == 1 {
		return descs[0], nil
	}
	if !hasPlatformDescriptors(descs) {
		return oci.Descriptor{}, fmt.Errorf("OCI archive has multiple descriptors for the same ref without platform metadata")
	}
	return choosePlatformDescriptor(descs, platform, explicitPlatform)
}

func hasPlatformDescriptors(descs []oci.Descriptor) bool {
	for _, desc := range descs {
		if desc.Platform != nil {
			return true
		}
	}
	return false
}

func resolveOCIDescriptorToManifest(ctx context.Context, root string, desc oci.Descriptor, platform loadPlatform, explicitPlatform bool) (*oci.Manifest, error) {
	data, err := readOCIBlob(ctx, root, desc)
	if err != nil {
		return nil, err
	}
	if isIndexMediaType(desc.MediaType) || looksLikeOCIIndex(data) {
		var index oci.Index
		if err := json.Unmarshal(data, &index); err != nil {
			return nil, fmt.Errorf("parse OCI image index %s: %w", desc.Digest, err)
		}
		chosen, err := choosePlatformDescriptor(index.Manifests, platform, explicitPlatform)
		if err != nil {
			return nil, err
		}
		return resolveOCIDescriptorToManifest(ctx, root, chosen, platform, explicitPlatform)
	}

	if !isManifestMediaType(desc.MediaType) && !looksLikeOCIManifest(data) {
		return nil, fmt.Errorf("unsupported OCI descriptor media type %q for %s", desc.MediaType, desc.Digest)
	}
	var manifest oci.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse OCI image manifest %s: %w", desc.Digest, err)
	}
	return &manifest, nil
}

func choosePlatformDescriptor(descs []oci.Descriptor, platform loadPlatform, explicit bool) (oci.Descriptor, error) {
	if len(descs) == 0 {
		return oci.Descriptor{}, fmt.Errorf("OCI image index contains no manifests")
	}
	if len(descs) == 1 && descs[0].Platform == nil {
		return descs[0], nil
	}

	if desc, ok := findPlatformDescriptor(descs, platform); ok {
		return desc, nil
	}
	if !explicit && !(platform.OS == "linux" && platform.Arch == "amd64" && platform.Variant == "") {
		if desc, ok := findPlatformDescriptor(descs, loadPlatform{OS: "linux", Arch: "amd64"}); ok {
			return desc, nil
		}
	}

	if explicit {
		return oci.Descriptor{}, fmt.Errorf("no OCI manifest for platform %s/%s%s", platform.OS, platform.Arch, formatVariant(platform.Variant))
	}
	return oci.Descriptor{}, fmt.Errorf("no OCI manifest for linux/%s or linux/amd64", runtime.GOARCH)
}

func findPlatformDescriptor(descs []oci.Descriptor, platform loadPlatform) (oci.Descriptor, bool) {
	for _, desc := range descs {
		if desc.Platform == nil {
			continue
		}
		if strings.EqualFold(desc.Platform.OS, platform.OS) && strings.EqualFold(desc.Platform.Architecture, platform.Arch) {
			if platform.Variant == "" || strings.EqualFold(desc.Platform.Variant, platform.Variant) {
				return desc, true
			}
		}
	}
	return oci.Descriptor{}, false
}

func formatVariant(variant string) string {
	if variant == "" {
		return ""
	}
	return "/" + variant
}

func (m *Manager) normalizeOCILoadManifest(ctx context.Context, root string, manifest *oci.Manifest) (*oci.Manifest, []byte, error) {
	if manifest == nil {
		return nil, nil, fmt.Errorf("OCI manifest is nil")
	}

	configPath, configData, err := readOCIBlobFile(ctx, root, manifest.Config)
	if err != nil {
		return nil, nil, fmt.Errorf("read OCI config: %w", err)
	}
	configDesc := manifest.Config
	if configDesc.MediaType == "" {
		configDesc.MediaType = mediaTypeOCIConfig
	}
	if err := saveBlobFile(ctx, m.store, configDesc.Digest, configPath); err != nil {
		return nil, nil, fmt.Errorf("save OCI config blob: %w", err)
	}

	layers := make([]oci.Descriptor, 0, len(manifest.Layers))
	for i, layer := range manifest.Layers {
		layerPath, err := validateOCIBlobFile(ctx, root, layer)
		if err != nil {
			return nil, nil, fmt.Errorf("read OCI layer %d: %w", i+1, err)
		}
		desc, err := m.normalizeLayerBlob(ctx, layerPath, root, layer)
		if err != nil {
			return nil, nil, fmt.Errorf("import OCI layer %d: %w", i+1, err)
		}
		layers = append(layers, desc)
	}

	normalized := *manifest
	if normalized.SchemaVersion == 0 {
		normalized.SchemaVersion = 2
	}
	if normalized.MediaType == "" {
		normalized.MediaType = mediaTypeOCIManifest
	}
	normalized.Config = configDesc
	normalized.Layers = layers
	return &normalized, configData, nil
}

func readOCIBlob(ctx context.Context, root string, desc oci.Descriptor) ([]byte, error) {
	_, data, err := readOCIBlobFile(ctx, root, desc)
	return data, err
}

func readOCIBlobFile(ctx context.Context, root string, desc oci.Descriptor) (string, []byte, error) {
	blobPath, err := validateOCIBlobFile(ctx, root, desc)
	if err != nil {
		return "", nil, err
	}
	data, err := os.ReadFile(blobPath)
	if err != nil {
		return "", nil, fmt.Errorf("read OCI blob %s: %w", desc.Digest, err)
	}
	return blobPath, data, nil
}

func validateOCIBlobFile(ctx context.Context, root string, desc oci.Descriptor) (string, error) {
	blobPath, err := ociBlobPath(root, desc)
	if err != nil {
		return "", err
	}
	actual, size, err := digestFile(ctx, blobPath)
	if err != nil {
		return "", err
	}
	if actual != desc.Digest {
		return "", fmt.Errorf("digest mismatch for OCI blob %s: got %s", desc.Digest, actual)
	}
	if desc.Size > 0 && size != desc.Size {
		return "", fmt.Errorf("size mismatch for OCI blob %s: got %d, want %d", desc.Digest, size, desc.Size)
	}
	return blobPath, nil
}

func ociBlobPath(root string, desc oci.Descriptor) (string, error) {
	dgst, err := oci.Parse(desc.Digest.String())
	if err != nil {
		return "", err
	}
	if dgst.Algorithm().String() != "sha256" {
		return "", fmt.Errorf("unsupported digest algorithm for %s", dgst)
	}
	rel := path.Join("blobs", "sha256", dgst.Hex())
	p, err := safeArchivePath(root, rel)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(p)
	if err != nil {
		return "", fmt.Errorf("OCI blob %s not found: %w", dgst, err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("OCI blob %s is not a regular file", dgst)
	}
	return p, nil
}

func isIndexMediaType(mediaType string) bool {
	mediaType = strings.ToLower(mediaType)
	return strings.Contains(mediaType, "manifest.list") || strings.Contains(mediaType, "image.index")
}

func isManifestMediaType(mediaType string) bool {
	mediaType = strings.ToLower(mediaType)
	return strings.Contains(mediaType, "distribution.manifest.v2") || strings.Contains(mediaType, "image.manifest")
}

func looksLikeOCIIndex(data []byte) bool {
	var v struct {
		Manifests []json.RawMessage `json:"manifests"`
	}
	return json.Unmarshal(data, &v) == nil && len(v.Manifests) > 0
}

func looksLikeOCIManifest(data []byte) bool {
	var v struct {
		Config *json.RawMessage  `json:"config"`
		Layers []json.RawMessage `json:"layers"`
	}
	return json.Unmarshal(data, &v) == nil && v.Config != nil
}

func (m *Manager) saveConfigFromFile(ctx context.Context, path string) (oci.Descriptor, []byte, error) {
	dgst, size, err := digestFile(ctx, path)
	if err != nil {
		return oci.Descriptor{}, nil, fmt.Errorf("digest config: %w", err)
	}
	if err := saveBlobFile(ctx, m.store, dgst, path); err != nil {
		return oci.Descriptor{}, nil, fmt.Errorf("save config blob: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return oci.Descriptor{}, nil, fmt.Errorf("read config: %w", err)
	}
	return oci.Descriptor{MediaType: mediaTypeOCIConfig, Digest: dgst, Size: size}, data, nil
}

func (m *Manager) normalizeLayerBlob(ctx context.Context, src string, tmpDir string, desc oci.Descriptor) (oci.Descriptor, error) {
	kind := layerCompression(src, desc.MediaType)
	switch kind {
	case "gzip":
		if desc.MediaType == "" {
			desc.MediaType = mediaTypeOCILayerGzip
		}
		if err := saveBlobFile(ctx, m.store, desc.Digest, src); err != nil {
			return oci.Descriptor{}, err
		}
		return desc, nil
	case "zstd":
		return m.gzipZstdLayerFile(ctx, src, tmpDir, desc.Annotations)
	case "xz":
		return m.gzipXZLayerFile(ctx, src, tmpDir, desc.Annotations)
	case "bzip2":
		return m.gzipBzip2LayerFile(ctx, src, tmpDir, desc.Annotations)
	default:
		return m.gzipLayerFile(ctx, src, tmpDir, desc.Annotations)
	}
}

func layerCompression(path string, mediaType string) string {
	mt := strings.ToLower(mediaType)
	switch {
	case strings.Contains(mt, "gzip"):
		return "gzip"
	case strings.Contains(mt, "zstd"):
		return "zstd"
	case strings.Contains(mt, "xz"):
		return "xz"
	case strings.Contains(mt, "bzip2") || strings.Contains(mt, "bz2"):
		return "bzip2"
	}
	f, err := os.Open(path)
	if err != nil {
		return "tar"
	}
	defer f.Close()
	br := bufio.NewReader(f)
	magic, _ := br.Peek(6)
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		return "gzip"
	case len(magic) >= 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		return "zstd"
	case len(magic) >= 6 && magic[0] == 0xfd && magic[1] == 0x37 && magic[2] == 0x7a && magic[3] == 0x58 && magic[4] == 0x5a && magic[5] == 0x00:
		return "xz"
	case len(magic) >= 3 && string(magic[:3]) == "BZh":
		return "bzip2"
	default:
		return "tar"
	}
}

func (m *Manager) gzipLayerFile(ctx context.Context, src string, tmpDir string, annotations map[string]string) (oci.Descriptor, error) {
	in, err := os.Open(src)
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer in.Close()
	return m.gzipReaderAsLayer(ctx, in, tmpDir, annotations)
}

func (m *Manager) gzipZstdLayerFile(ctx context.Context, src string, tmpDir string, annotations map[string]string) (oci.Descriptor, error) {
	in, err := os.Open(src)
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer in.Close()
	zr, err := zstd.NewReader(in)
	if err != nil {
		return oci.Descriptor{}, fmt.Errorf("open zstd layer: %w", err)
	}
	defer zr.Close()
	return m.gzipReaderAsLayer(ctx, zr, tmpDir, annotations)
}

func (m *Manager) gzipXZLayerFile(ctx context.Context, src string, tmpDir string, annotations map[string]string) (oci.Descriptor, error) {
	in, err := os.Open(src)
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer in.Close()
	xr, err := xz.NewReader(in)
	if err != nil {
		return oci.Descriptor{}, fmt.Errorf("open xz layer: %w", err)
	}
	return m.gzipReaderAsLayer(ctx, xr, tmpDir, annotations)
}

func (m *Manager) gzipBzip2LayerFile(ctx context.Context, src string, tmpDir string, annotations map[string]string) (oci.Descriptor, error) {
	in, err := os.Open(src)
	if err != nil {
		return oci.Descriptor{}, err
	}
	defer in.Close()
	return m.gzipReaderAsLayer(ctx, bzip2.NewReader(in), tmpDir, annotations)
}

func (m *Manager) gzipReaderAsLayer(ctx context.Context, r io.Reader, tmpDir string, annotations map[string]string) (oci.Descriptor, error) {
	tmp, err := os.CreateTemp(tmpDir, "layer-*.tar.gz")
	if err != nil {
		return oci.Descriptor{}, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	zw, err := gzip.NewWriterLevel(tmp, gzip.DefaultCompression)
	if err != nil {
		tmp.Close()
		return oci.Descriptor{}, err
	}
	zw.Name = ""
	zw.ModTime = time.Unix(0, 0)
	_, copyErr := copyWithContext(ctx, zw, r)
	closeGzipErr := zw.Close()
	closeFileErr := tmp.Close()
	if copyErr != nil {
		return oci.Descriptor{}, copyErr
	}
	if closeGzipErr != nil {
		return oci.Descriptor{}, closeGzipErr
	}
	if closeFileErr != nil {
		return oci.Descriptor{}, closeFileErr
	}

	dgst, size, err := digestFile(ctx, tmpPath)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := saveBlobFile(ctx, m.store, dgst, tmpPath); err != nil {
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{
		MediaType:   mediaTypeOCILayerGzip,
		Digest:      dgst,
		Size:        size,
		Annotations: cloneStringMap(annotations),
	}, nil
}

func (m *Manager) saveLoadedManifest(ctx context.Context, manifest *oci.Manifest, configData []byte, targets []ImageReference, sourceFormat string, expectedPlatform *loadPlatform, seen map[string]bool) ([]LoadedImage, error) {
	var layerDigests []string
	totalSize := manifest.Config.Size
	for _, layer := range manifest.Layers {
		layerDigests = append(layerDigests, layer.Digest.String())
		totalSize += layer.Size
	}

	arch, err := validateImageConfigPlatform(configData, expectedPlatform)
	if err != nil {
		return nil, fmt.Errorf("validate imported image platform: %w", err)
	}
	createdAt := parseCreatedAt(configData)
	loaded := make([]LoadedImage, 0, len(targets))

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, target := range targets {
		key := target.StoreName + ":" + target.Tag
		if seen[key] {
			return nil, fmt.Errorf("archive maps multiple images to %s", key)
		}
		seen[key] = true

		if err := m.store.SaveManifest(ctx, target.StoreName, target.Tag, manifest); err != nil {
			return nil, fmt.Errorf("save manifest %s: %w", key, err)
		}
		info := &ImageInfo{
			Name:      target.StoreName,
			Tag:       target.Tag,
			Digest:    manifest.Config.Digest.String(),
			Size:      totalSize,
			CreatedAt: createdAt,
			Layers:    layerDigests,
			Arch:      arch,
			Pinned:    true,
		}
		if err := m.store.SaveImageInfo(ctx, info); err != nil {
			return nil, fmt.Errorf("save image info %s: %w", key, err)
		}
		loaded = append(loaded, LoadedImage{
			Name:         info.Name,
			Tag:          info.Tag,
			Digest:       info.Digest,
			Size:         info.Size,
			SourceFormat: sourceFormat,
		})
	}
	return loaded, nil
}

func digestFile(ctx context.Context, path string) (oci.Digest, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := copyWithContext(ctx, h, f)
	if err != nil {
		return "", 0, err
	}
	return oci.Digest("sha256:" + hex.EncodeToString(h.Sum(nil))), n, nil
}

func saveBlobFile(ctx context.Context, store *Store, expected oci.Digest, srcPath string) (err error) {
	unlock := store.lockBlob(expected)
	defer unlock()

	blobPath, err := store.blobPath(expected)
	if err != nil {
		return fmt.Errorf("invalid blob digest: %w", err)
	}
	if _, err := os.Stat(blobPath); err == nil {
		return nil
	}

	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(filepath.Dir(blobPath), filepath.Base(blobPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()

	v := expected.Verifier()
	_, err = copyWithContext(ctx, io.MultiWriter(tmp, v), src)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if !v.Verified() {
		return fmt.Errorf("digest mismatch for %s", expected)
	}
	if err = os.Rename(tmpPath, blobPath); err != nil {
		if _, statErr := os.Stat(blobPath); statErr == nil {
			_ = os.Remove(tmpPath)
			return nil
		}
		return err
	}
	return nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buf := make([]byte, 64*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, er := src.Read(buf)
		if nr > 0 {
			nw, ew := dst.Write(buf[:nr])
			written += int64(nw)
			if ew != nil {
				return written, ew
			}
			if nw != nr {
				return written, io.ErrShortWrite
			}
		}
		if er == io.EOF {
			return written, nil
		}
		if er != nil {
			return written, er
		}
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

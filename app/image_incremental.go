package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ManifestIncremental 是 image 组件的可选增量更新描述（manifest schema 4 扩展字段）。
//
// 只下载新增的一层（asset），在本地用旧镜像 tar 里的层 blob 合成新的 OCI archive，
// 再把合成结果导入 runtime。config / manifest 以 base64 内嵌，解码后的字节
// 可以按内容寻址（sha256）逐项校验。
type ManifestIncremental struct {
	From     string `json:"from"`
	Asset    string `json:"asset"`
	Size     int64  `json:"size"`
	Sha256   string `json:"sha256"`
	DiffID   string `json:"diffId"`
	Config   string `json:"config"`
	Manifest string `json:"manifest"`
}

type ociImageLayer struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ociImageManifest struct {
	Config struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"config"`
	Layers []ociImageLayer `json:"layers"`
}

const ociLayoutContent = `{"imageLayoutVersion":"1.0.0"}`

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// digestHex 把 "sha256:<64hex>" 拆成 64 位 hex；格式非法返回空串。
func digestHex(digest string) string {
	digest = strings.ToLower(strings.TrimSpace(digest))
	if !strings.HasPrefix(digest, "sha256:") {
		return ""
	}
	hexPart := strings.TrimPrefix(digest, "sha256:")
	if len(hexPart) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return ""
	}
	return hexPart
}

// synthesizeImageArchive 用旧镜像 tar（oldTar）里的层 blob 与增量层包（layerPath）
// 合成一份新的 OCI image archive 到 outPath。
//
// 校验链：
//   - layerPath 的 sha256 / size 必须等于增量元数据；
//   - layerPath 解压后的 sha256 必须等于 diffId；
//   - 新 config blob 的 sha256 必须等于新 manifest 里的 config.digest；
//   - 新 manifest 的前 n-1 层必须都能在旧 tar 中找到且大小一致。
func synthesizeImageArchive(oldTar, layerPath, outPath string, inc *ManifestIncremental) (err error) {
	if inc == nil {
		return errors.New("缺少增量元数据")
	}
	manifestBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(inc.Manifest))
	if err != nil {
		return fmt.Errorf("解析增量 manifest 失败：%w", err)
	}
	configBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(inc.Config))
	if err != nil {
		return fmt.Errorf("解析增量 config 失败：%w", err)
	}
	var man ociImageManifest
	if err := json.Unmarshal(manifestBytes, &man); err != nil {
		return fmt.Errorf("增量 manifest 格式非法：%w", err)
	}
	configHex := digestHex(man.Config.Digest)
	if configHex == "" || sha256HexBytes(configBytes) != configHex || int64(len(configBytes)) != man.Config.Size {
		return errors.New("增量 config 摘要不匹配")
	}
	if len(man.Layers) < 2 {
		return errors.New("增量镜像至少需要包含一个旧层与一个新层")
	}
	last := man.Layers[len(man.Layers)-1]
	layerHex := strings.ToLower(strings.TrimSpace(inc.Sha256))
	diffHex := digestHex(inc.DiffID)
	if digestHex(last.Digest) != layerHex || last.Size != inc.Size || diffHex == "" {
		return errors.New("增量层元数据与新 manifest 不一致")
	}
	st, err := os.Stat(layerPath)
	if err != nil || st.Size() != inc.Size {
		return errors.New("增量层包大小不符")
	}
	if sum, err := fileSHASum(layerPath); err != nil || !strings.EqualFold(sum, layerHex) {
		return errors.New("增量层包校验失败")
	}
	if err := verifyLayerDiffID(layerPath, diffHex); err != nil {
		return err
	}

	oldBlobs, err := tarBlobSizes(oldTar)
	if err != nil {
		return fmt.Errorf("读取旧镜像失败：%w", err)
	}
	oldLayers := man.Layers[:len(man.Layers)-1]
	for _, l := range oldLayers {
		name, ok := tarBlobName(l.Digest)
		if !ok {
			return fmt.Errorf("旧层摘要非法：%s", l.Digest)
		}
		if size, ok := oldBlobs[name]; !ok || size != l.Size {
			return fmt.Errorf("本地旧镜像缺少层 %s，无法增量合成", l.Digest)
		}
	}

	manifestHex := sha256HexBytes(manifestBytes)
	indexBytes, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests": []map[string]any{{
			"mediaType": "application/vnd.oci.image.manifest.v1+json",
			"digest":    "sha256:" + manifestHex,
			"size":      len(manifestBytes),
			"annotations": map[string]string{
				"org.opencontainers.image.ref.name": "pwnbox/pwn:ubuntu24",
			},
		}},
	})
	if err != nil {
		return err
	}

	tmp := outPath + ".partial"
	_ = os.Remove(tmp)
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	committed := false
	defer func() {
		if committed {
			return
		}
		_ = tw.Close()
		_ = f.Close()
		_ = os.Remove(tmp)
	}()

	writeBytes := func(name string, data []byte) error {
		hdr := &tar.Header{
			Name:     name,
			Size:     int64(len(data)),
			Mode:     0o644,
			ModTime:  time.Unix(0, 0).UTC(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	if err := writeBytes("oci-layout", []byte(ociLayoutContent)); err != nil {
		return err
	}
	if err := writeBytes("blobs/sha256/"+configHex, configBytes); err != nil {
		return err
	}
	if err := writeBytes("blobs/sha256/"+manifestHex, manifestBytes); err != nil {
		return err
	}
	if err := writeFileBlob(tw, "blobs/sha256/"+layerHex, layerPath, last.Size); err != nil {
		return fmt.Errorf("写入增量层失败：%w", err)
	}
	if err := copyBlobsFromTar(oldTar, tw, oldLayers); err != nil {
		return fmt.Errorf("拷贝旧层失败：%w", err)
	}
	if err := writeBytes("index.json", indexBytes); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, outPath); err != nil {
		return err
	}
	committed = true
	return nil
}

// verifyLayerDiffID 校验 gzip 层解压后内容的 sha256 与 OCI config 里的 diff_id 一致。
func verifyLayerDiffID(layerPath, diffHex string) error {
	f, err := os.Open(layerPath)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("增量层不是合法的 gzip：%w", err)
	}
	defer zr.Close()
	h := sha256.New()
	if _, err := io.Copy(h, zr); err != nil {
		return fmt.Errorf("读取增量层失败：%w", err)
	}
	if hex.EncodeToString(h.Sum(nil)) != diffHex {
		return errors.New("增量层解压后摘要（diff_id）不匹配")
	}
	return nil
}

// tarBlobName 把 digest 转成 OCI archive 里的 blob 成员名。
func tarBlobName(digest string) (string, bool) {
	hexPart := digestHex(digest)
	if hexPart == "" {
		return "", false
	}
	return "blobs/sha256/" + hexPart, true
}

// tarBlobSizes 收集镜像 tar 里所有 blobs/sha256/<hex> 成员的大小。
func tarBlobSizes(tarPath string) (map[string]int64, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := make(map[string]int64)
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if !strings.HasPrefix(name, "blobs/sha256/") {
			continue
		}
		hexPart := strings.TrimPrefix(name, "blobs/sha256/")
		if len(hexPart) != 64 {
			continue
		}
		if _, derr := hex.DecodeString(hexPart); derr != nil {
			continue
		}
		if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeRegA {
			out[name] = hdr.Size
		}
	}
}

// writeFileBlob 把本地文件以指定大小写入 tar。
func writeFileBlob(tw *tar.Writer, name, path string, size int64) error {
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	hdr := &tar.Header{
		Name:     name,
		Size:     size,
		Mode:     0o644,
		ModTime:  time.Unix(0, 0).UTC(),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	n, err := io.Copy(tw, src)
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("层大小不符：期望 %d，实际 %d", size, n)
	}
	return nil
}

// copyBlobsFromTar 按新 manifest 的旧层顺序，从旧 tar 里流式拷贝对应 blob。
func copyBlobsFromTar(oldTar string, tw *tar.Writer, layers []ociImageLayer) error {
	need := make(map[string]int64, len(layers))
	for _, l := range layers {
		name, ok := tarBlobName(l.Digest)
		if !ok {
			return fmt.Errorf("层摘要非法：%s", l.Digest)
		}
		need[name] = l.Size
	}
	f, err := os.Open(oldTar)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	copied := 0
	total := len(need)
	for copied < total {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		size, ok := need[name]
		if !ok {
			continue
		}
		if hdr.Size != size {
			return fmt.Errorf("旧层 %s 大小不符：期望 %d，实际 %d", name, size, hdr.Size)
		}
		out := &tar.Header{
			Name:     name,
			Size:     size,
			Mode:     0o644,
			ModTime:  time.Unix(0, 0).UTC(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(out); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
		delete(need, name)
		copied++
	}
	if len(need) > 0 {
		return errors.New("旧镜像缺少部分层 blob")
	}
	return nil
}

// findOldImageArchive 在 incoming 目录里找上一版镜像 tar（排除本次要写入的新文件名）。
func findOldImageArchive(dir, newName string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == newName || !strings.HasSuffix(strings.ToLower(name), ".oci.tar") {
			continue
		}
		return filepath.Join(dir, name)
	}
	return ""
}

// tryFetchImageIncremental 尝试走镜像增量层更新：下载新层包 → 本地合成 → 导入。
// 任一步不满足（已装版本不符、旧镜像不在本地、合成或安装失败）都返回 false，
// 由调用方回退到整包下载。
func (a *App) tryFetchImageIncremental(comp *ManifestComponent, dataDir string) bool {
	inc := comp.Incremental
	if comp == nil || comp.ID != "image" || inc == nil || len(comp.Files) == 0 {
		return false
	}
	if strings.TrimSpace(inc.Asset) == "" || strings.TrimSpace(inc.From) == "" ||
		inc.Size <= 0 || len(strings.TrimSpace(inc.Sha256)) != 64 {
		return false
	}
	st := loadComponentState()
	rec, ok := st.Components["image"]
	if !ok || rec.Version != inc.From {
		return false
	}
	incomingDir := componentSingleFileBaseDir(comp)
	if incomingDir == "" {
		return false
	}
	oldTar := findOldImageArchive(incomingDir, comp.Files[0].Path)
	if oldTar == "" {
		return false
	}
	dlDir := filepath.Join(dataDir, "run", "downloads")
	layerPath := safeJoin(dlDir, inc.Asset)
	if layerPath == "" {
		return false
	}
	if fst, err := os.Stat(layerPath); err != nil || fst.Size() != inc.Size || func() bool {
		sum, herr := fileSHASum(layerPath)
		return herr != nil || !strings.EqualFold(sum, inc.Sha256)
	}() {
		a.emitComp(comp.ID, "download", 0, "下载增量层 "+inc.Asset)
		if err := fetchAsset(inc.Asset, layerPath, inc.Sha256, inc.Size, func(pct int, read, total int64) {
			a.emitComp(comp.ID, "download", pct, fmt.Sprintf("下载 %s  %s / %s", inc.Asset, humanMB(read), humanMB(total)))
		}); err != nil {
			a.emitComp(comp.ID, "download", 0, "增量层下载失败，回退完整镜像："+err.Error())
			return false
		}
	}
	synthPath := layerPath + ".image.tmp"
	_ = os.Remove(synthPath)
	a.emitComp(comp.ID, "install", 40, "本地合成镜像（使用已下载的增量层）")
	if err := synthesizeImageArchive(oldTar, layerPath, synthPath, inc); err != nil {
		a.emitComp(comp.ID, "install", 0, "增量合成失败，回退完整镜像："+err.Error())
		return false
	}
	if err := a.installSynthesizedImage(comp, synthPath); err != nil {
		_ = os.Remove(synthPath)
		a.emitComp(comp.ID, "install", 0, "增量安装失败，回退完整镜像："+err.Error())
		return false
	}
	_ = os.Remove(synthPath)
	a.emitComp(comp.ID, "done", 100, "已就绪")
	return true
}

// installSynthesizedImage 安装本地合成的镜像 archive。
// 合成 tar 的字节与发布 tar 不同（只保证各 blob 内容与摘要正确），
// 因此跳过整包 sha256 校验，直接走镜像落地 + 导入流程。
func (a *App) installSynthesizedImage(comp *ManifestComponent, synthPath string) error {
	install := func() error {
		if err := a.installSingleFileWithLifecycle(comp, synthPath, true); err != nil {
			return componentInstallBusyError(err)
		}
		return saveComponentRecord(componentRecord{
			ID:       comp.ID,
			Version:  comp.Version,
			Sha256:   comp.Sha256,
			Installed: time.Now().Format(time.RFC3339),
		})
	}
	needed := componentInstallNeedsSandboxStop() && componentTouchesSandboxBinaries(comp)
	return a.withSandboxLifecycle(comp.ID, needed, install)
}

package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 单文件安装包形态：把 payload.zip 追加到 pwnbox.exe 末尾，再写一个尾部标记：
//
//	<pwnbox.exe 原始字节><payload.zip><\nPWNBOX-PAYLOAD-V1:<zip 起始偏移>\n>
//
// 这样不需要第三方 SFX 模块，也不会被杀软当成自解压壳。
const payloadMarker = "\nPWNBOX-PAYLOAD-V1:"

type selfPayload struct {
	zip  *zip.Reader
	file *os.File
}

func openSelfPayload() (*selfPayload, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return openPayloadAt(exe)
}

func openPayloadAt(path string) (*selfPayload, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := fi.Size()
	off, err := embeddedPayloadOffset(f, size)
	if err != nil {
		f.Close()
		return nil, err
	}
	zr, err := zip.NewReader(io.NewSectionReader(f, off, size-off), size-off)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &selfPayload{zip: zr, file: f}, nil
}

func embeddedPayloadOffset(f *os.File, size int64) (int64, error) {
	const tailLen = 96
	if size < tailLen {
		return 0, errors.New("可执行文件过小")
	}
	tail := make([]byte, tailLen)
	if _, err := f.ReadAt(tail, size-tailLen); err != nil {
		return 0, err
	}
	s := string(tail)
	idx := strings.LastIndex(s, payloadMarker)
	if idx < 0 {
		return 0, errors.New("没有内嵌 payload")
	}
	rest := s[idx+len(payloadMarker):]
	line := rest
	if k := strings.IndexAny(rest, "\r\n"); k >= 0 {
		line = rest[:k]
	}
	off, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if err != nil || off <= 0 || off >= size {
		return 0, fmt.Errorf("payload 偏移无效: %q", line)
	}
	return off, nil
}

func hasEmbeddedPayloadMarkerAt(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	_, err = embeddedPayloadOffset(f, st.Size())
	return err == nil
}

func hasEmbeddedPayloadAt(path string) bool {
	sp, err := openPayloadAt(path)
	if err != nil {
		return false
	}
	_ = sp.file.Close()
	return true
}

// hasEmbeddedPayload 验证尾部标记与 ZIP 目录但不解压，用于环境自检。
func hasEmbeddedPayload() bool {
	exe, err := os.Executable()
	return err == nil && hasEmbeddedPayloadAt(exe)
}

// extractTo 展开内嵌 payload；progress 会以"已解压字节 / 总字节"回调。
func (p *selfPayload) extractTo(dst string, progress func(done, total int64)) error {
	var total int64
	for _, f := range p.zip.File {
		total += int64(f.UncompressedSize64)
	}
	root := filepath.Clean(dst)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	var done int64
	for _, f := range p.zip.File {
		name := f.Name
		if strings.HasSuffix(name, "/") || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		target := safeJoin(root, name)
		if target == "" {
			continue
		}
		if err := ensureResolvedPathWithin(root, target); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			rc.Close()
			return err
		}
		if err := out.Chmod(mode); err != nil {
			rc.Close()
			out.Close()
			return err
		}
		buf := make([]byte, 1<<20)
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				if _, werr := out.Write(buf[:n]); werr != nil {
					rc.Close()
					out.Close()
					return werr
				}
				done += int64(n)
				if progress != nil {
					progress(done, total)
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				rc.Close()
				out.Close()
				return rerr
			}
		}
		rc.Close()
		out.Close()
	}
	return nil
}

func hasBundledPayloadAt(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	qemuInfo, qerr := os.Stat(filepath.Join(root, "qemu"))
	assetsInfo, aerr := os.Stat(filepath.Join(root, "assets"))
	return qerr == nil && aerr == nil && qemuInfo.IsDir() && assetsInfo.IsDir()
}

// payloadRoot 返回可用的 payload 源目录：
// macOS .app 使用 Contents/Resources/payload，Windows/Linux 使用 exe 同级目录；
// 单文件形态先展开到临时目录。isTemp 为 true 时调用方可在安装结束后清理。
func payloadRoot(onProgress func(done, total int64)) (dir string, isTemp bool, err error) {
	exe, err := os.Executable()
	if err != nil {
		return "", false, err
	}
	// 自身带 marker 时优先展开自身，而不是把 exe 同级偶然存在的 qemu/assets
	// 当作来源。旧版错误安装到目标目录的 SFX 因而也能取出 payload 内的瘦 app 自替换。
	sp, selfErr := openSelfPayload()
	if selfErr == nil {
		defer sp.file.Close()
		dst, err := os.MkdirTemp("", "pwnbox-payload-*")
		if err != nil {
			return "", false, err
		}
		if err := sp.extractTo(dst, onProgress); err != nil {
			_ = os.RemoveAll(dst)
			return "", false, fmt.Errorf("展开内嵌 payload 失败: %w", err)
		}
		return dst, true, nil
	}
	payloadDir := bundledPayloadRootForCurrent(exe)
	if hasBundledPayloadAt(payloadDir) {
		return payloadDir, false, nil
	}
	return "", false, fmt.Errorf("安装包不完整：canonical payload 缺少 qemu/ 与 assets/，且自身没有内嵌 payload")
}

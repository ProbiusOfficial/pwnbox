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
	f, err := os.Open(exe)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	size := fi.Size()
	const tailLen = 96
	if size < tailLen {
		f.Close()
		return nil, errors.New("可执行文件过小")
	}
	tail := make([]byte, tailLen)
	if _, err := f.ReadAt(tail, size-tailLen); err != nil {
		f.Close()
		return nil, err
	}
	s := string(tail)
	idx := strings.LastIndex(s, payloadMarker)
	if idx < 0 {
		f.Close()
		return nil, errors.New("没有内嵌 payload")
	}
	rest := s[idx+len(payloadMarker):]
	line := rest
	if k := strings.IndexAny(rest, "\r\n"); k >= 0 {
		line = rest[:k]
	}
	off, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
	if err != nil || off <= 0 || off >= size {
		f.Close()
		return nil, fmt.Errorf("payload 偏移无效: %q", line)
	}
	zr, err := zip.NewReader(io.NewSectionReader(f, off, size-off), size-off)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &selfPayload{zip: zr, file: f}, nil
}

// hasEmbeddedPayload 只读尾部标记，不解压，用于环境自检。
func hasEmbeddedPayload() bool {
	sp, err := openSelfPayload()
	if err != nil {
		return false
	}
	sp.file.Close()
	return true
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
	payloadDir := bundledPayloadRootForCurrent(exe)
	if hasBundledPayloadAt(payloadDir) {
		return payloadDir, false, nil
	}
	sp, err := openSelfPayload()
	if err != nil {
		return "", false, fmt.Errorf("安装包不完整：canonical payload 缺少 qemu/ 与 assets/，且自身没有内嵌 payload")
	}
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

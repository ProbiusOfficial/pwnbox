package rootfs

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemFS 内存中的 rootfs 树，用于 tar → cpio 不落盘展开。
type MemFS struct {
	mu  sync.Mutex
	ent map[string]*memEnt // 键为 norm 路径，如 "bin/busybox"
}

type memKind uint8

const (
	memDir memKind = iota
	memReg
	memSymlink
)

type memEnt struct {
	kind    memKind
	mode    os.FileMode
	data    []byte // memReg：文件内容（硬链接可共享同一 slice）
	target  string // memSymlink
	modTime time.Time
}

func newMemFS() *MemFS {
	return &MemFS{ent: make(map[string]*memEnt)}
}

func normKey(name string) string {
	s := filepath.ToSlash(strings.TrimSpace(name))
	s = strings.TrimPrefix(s, "./")
	if s == "" {
		return ""
	}
	s = path.Clean("/" + s)
	return strings.TrimPrefix(s, "/")
}

// mergeReg 覆盖或新增普通文件，自动创建父目录。
func (m *MemFS) mergeReg(key string, data []byte, mode os.FileMode) {
	k := normKey(key)
	m.ensureParents(k)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ent[k] = &memEnt{kind: memReg, mode: mode & 0777, data: data, modTime: time.Now()}
}

// findUniqueByBase 在 root 子树内按文件名查找唯一的普通文件键。
// 用于内核模块这类会跨版本挪目录的资产（如 lib/crc16.ko.gz → lib/crc/crc16.ko.gz），
// 只在唯一匹配时返回，避免误取同名模块。
func (m *MemFS) findUniqueByBase(root, base string) (string, bool) {
	prefix := normKey(root)
	if prefix != "" {
		prefix += "/"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	found := ""
	for k, e := range m.ent {
		if e.kind != memReg || !strings.HasPrefix(k, prefix) || path.Base(k) != base {
			continue
		}
		if found != "" {
			return "", false
		}
		found = k
	}
	return found, found != ""
}

// mergeSymlink 覆盖或新增符号链接，自动创建父目录。
func (m *MemFS) mergeSymlink(key, target string) {
	k := normKey(key)
	m.ensureParents(k)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ent[k] = &memEnt{kind: memSymlink, mode: 0777, target: target, modTime: time.Now()}
}

// mergeDir 确保目录存在（占位）。
func (m *MemFS) mergeDir(key string, mode os.FileMode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := normKey(key)
	if _, ok := m.ent[k]; ok {
		return
	}
	m.ent[k] = &memEnt{kind: memDir, mode: mode | 0555, modTime: time.Now()}
}

func (m *MemFS) remove(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.ent, normKey(key))
}

// ensureParents 确保 key 的所有父目录存在（不持锁调用）。
func (m *MemFS) ensureParents(key string) {
	dir := path.Dir(key)
	if dir == "." || dir == "" {
		return
	}
	m.mkdirAll(dir, 0755)
}

func (m *MemFS) mkdirAll(p string, mode os.FileMode) {
	p = normKey(p)
	if p == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mkdirAllLocked(p, mode)
}

// mkdirAllLocked 无锁版本，调用方必须持有 m.mu。
func (m *MemFS) mkdirAllLocked(p string, mode os.FileMode) {
	acc := ""
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			continue
		}
		if acc == "" {
			acc = seg
		} else {
			acc += "/" + seg
		}
		if _, ok := m.ent[acc]; !ok {
			m.ent[acc] = &memEnt{kind: memDir, mode: mode | 0555, modTime: time.Now()}
		}
	}
}

// ensureParentsLocked 无锁版本，调用方必须持有 m.mu。
func (m *MemFS) ensureParentsLocked(key string) {
	dir := path.Dir(key)
	if dir == "." || dir == "" {
		return
	}
	m.mkdirAllLocked(dir, 0755)
}

// IngestTarGz 将 tar.gz 流合并进 MemFS（覆盖同名路径）。
func IngestTarGz(r io.Reader, fs *MemFS) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gzr.Close()
	return ingestTarReader(tar.NewReader(gzr), fs)
}

func ingestTarReader(tr *tar.Reader, fs *MemFS) error {
	// 延迟解析的 hardlink（目标可能在 tar 中排在后面）
	type deferredLink struct {
		name string
		peer string
		mode os.FileMode
	}
	var deferred []deferredLink

	// 整个 ingest 持锁一次（单线程调用，避免每个文件加锁两次）
	fs.mu.Lock()
	defer fs.mu.Unlock()

	now := time.Now()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		name := normKey(hdr.Name)
		if name == "" {
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, ok := fs.ent[name]; !ok {
				fs.ent[name] = &memEnt{kind: memDir, mode: os.FileMode(hdr.Mode) | 0555, modTime: now}
			}

		case tar.TypeReg, tar.TypeRegA:
			data, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			fs.ensureParentsLocked(name)
			fs.ent[name] = &memEnt{kind: memReg, mode: os.FileMode(hdr.Mode) & 0777, data: data, modTime: now}

		case tar.TypeSymlink:
			fs.ensureParentsLocked(name)
			fs.ent[name] = &memEnt{kind: memSymlink, mode: 0777, target: hdr.Linkname, modTime: now}

		case tar.TypeLink:
			peer := normKey(hdr.Linkname)
			peerEnt, ok := fs.ent[peer]
			if ok && peerEnt.kind == memReg {
				mode := os.FileMode(hdr.Mode) & 0777
				if mode == 0 {
					mode = peerEnt.mode
				}
				fs.ensureParentsLocked(name)
				fs.ent[name] = &memEnt{kind: memReg, mode: mode, data: peerEnt.data, modTime: now}
			} else {
				deferred = append(deferred, deferredLink{name, peer, os.FileMode(hdr.Mode) & 0777})
			}

		case tar.TypeXGlobalHeader, tar.TypeXHeader:
			continue
		default:
			if hdr.Typeflag == tar.TypeChar || hdr.Typeflag == tar.TypeBlock {
				continue
			}
		}
	}

	// 第二遍：解析延迟的 hardlink
	for _, dl := range deferred {
		peerEnt, ok := fs.ent[dl.peer]
		if !ok || peerEnt.kind != memReg {
			continue
		}
		mode := dl.mode
		if mode == 0 {
			mode = peerEnt.mode
		}
		fs.ensureParentsLocked(dl.name)
		fs.ent[dl.name] = &memEnt{kind: memReg, mode: mode, data: peerEnt.data, modTime: now}
	}

	return nil
}

// mergeRegKeyTo 若存在普通文件则复制到 dst（用于从临时 kmod 树合并）。
func (src *MemFS) mergeRegKeyTo(dst *MemFS, key string) bool {
	src.mu.Lock()
	e, ok := src.ent[normKey(key)]
	src.mu.Unlock()
	if !ok || e.kind != memReg {
		return false
	}
	dst.mergeReg(key, e.data, e.mode)
	return true
}

func findKmodVersion(m *MemFS) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.ent {
		if after, ok := strings.CutPrefix(k, "lib/modules/"); ok {
			ver, _, _ := strings.Cut(after, "/")
			if ver != "" {
				return ver
			}
		}
	}
	return ""
}

// WriteCpioGzip 将 MemFS 写成 gzip 压缩的 newc cpio（仅输出文件落盘）。
func WriteCpioGzip(fs *MemFS, outputPath string) (retErr error) {
	fs.mu.Lock()
	keys := make([]string, 0, len(fs.ent))
	for k := range fs.ent {
		keys = append(keys, k)
	}
	fs.mu.Unlock()

	sort.Strings(keys)

	out, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = out.Close()
		}
	}()

	gzw, err := gzip.NewWriterLevel(out, gzip.DefaultCompression)
	if err != nil {
		_ = out.Close()
		return err
	}
	defer func() {
		if retErr != nil {
			_ = gzw.Close()
		}
	}()

	w := newNewcWriter(gzw)

	for _, key := range keys {
		fs.mu.Lock()
		e := fs.ent[key]
		fs.mu.Unlock()
		if e == nil {
			continue
		}

		cpioName := "./" + filepath.ToSlash(key)
		if e.kind == memDir {
			if !strings.HasSuffix(cpioName, "/") {
				cpioName += "/"
			}
		}

		switch e.kind {
		case memDir:
			if err := w.writeDir(cpioName, e.mode, e.modTime); err != nil {
				return err
			}
		case memSymlink:
			if err := w.writeSymlink(cpioName, e.target, e.modTime); err != nil {
				return err
			}
		case memReg:
			if err := w.writeFile(cpioName, e.data, e.mode, e.modTime); err != nil {
				return err
			}
		}
	}

	if err := w.Close(); err != nil {
		_ = gzw.Close()
		_ = out.Close()
		return err
	}
	if err := gzw.Close(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return nil
}

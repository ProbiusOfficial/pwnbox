package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server 最小 OCI Distribution Registry（只读）
// 从 Host 的 image store 提供 manifests 和 blobs 给 Guest VM
type Server struct {
	imageRoot string // ~/.helloctf/images/
	addr      string
	listener  net.Listener
	server    *http.Server
	mu        sync.Mutex
	running   bool

	digestMu         sync.RWMutex
	manifestByDigest map[string]string // sha256 hex (no prefix) -> absolute manifest file path
}

// NewServer 创建 registry server
func NewServer(imageRoot, addr string) *Server {
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	return &Server{imageRoot: imageRoot, addr: addr}
}

// Start 启动 registry（非阻塞）
func (s *Server) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.running {
		return nil
	}

	lis, err := listenTCP(s.addr)
	if err != nil {
		return fmt.Errorf("registry listen %s: %w", s.addr, err)
	}
	s.listener = lis
	s.running = true
	s.rebuildManifestDigestIndex()

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", s.handleV2)
	s.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	server := s.server

	go func() {
		if err := server.Serve(lis); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "registry serve %s: %v\n", s.addr, err)
		}
	}()

	return nil
}

// Stop 停止 registry
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = false
	if s.server != nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = s.server.Close()
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		s.server = nil
	}
	if s.listener != nil {
		_ = s.listener.Close()
		s.listener = nil
	}
}

// Addr 返回监听地址
func (s *Server) Addr() string {
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.addr
}

// Port 返回当前监听端口；未启动或地址不可解析时返回 0。
func (s *Server) Port() int {
	addr := s.Addr()
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return p
}

// safePath 拼接路径并验证结果在 root 下，防止路径遍历。
func safePath(root string, parts ...string) (string, bool) {
	p := filepath.Join(append([]string{root}, parts...)...)
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", false
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	if !strings.HasPrefix(abs, absRoot+string(filepath.Separator)) && abs != absRoot {
		return "", false
	}
	return abs, true
}

// handleV2 处理所有 /v2/ 请求
func (s *Server) handleV2(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	// GET /v2/ — API version check
	if path == "/v2/" || path == "/v2" {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "{}")
		return
	}

	// 解析路径: /v2/{name}/manifests/{ref} 或 /v2/{name}/blobs/{digest}
	// name 可以包含 /（如 library/busybox）
	trimmed := strings.TrimPrefix(path, "/v2/")

	if i := strings.Index(trimmed, "/manifests/"); i > 0 {
		name := trimmed[:i]
		ref := trimmed[i+len("/manifests/"):]
		s.serveManifest(w, r, name, ref)
		return
	}

	if i := strings.Index(trimmed, "/blobs/"); i > 0 {
		name := trimmed[:i]
		digest := trimmed[i+len("/blobs/"):]
		_ = name
		s.serveBlob(w, r, digest)
		return
	}

	writeV2Error(w, http.StatusNotFound, "NAME_UNKNOWN", "repository not found")
}

// serveManifest 提供 manifest
func (s *Server) serveManifest(w http.ResponseWriter, r *http.Request, name, ref string) {
	// 尝试多种路径：原始名、去掉 library/ 前缀
	candidates := []string{name}
	if strings.HasPrefix(name, "library/") {
		candidates = append(candidates, strings.TrimPrefix(name, "library/"))
	}

	var data []byte
	var err error

	// 如果 ref 是 digest（sha256:xxx），需要在 manifests 和 blobs 中查找
	if strings.HasPrefix(ref, "sha256:") {
		hash := strings.TrimPrefix(ref, "sha256:")
		// 先在 blobs 中找（config/layer）
		blobPath, ok := safePath(s.imageRoot, "blobs", "sha256", hash)
		if ok {
			data, err = os.ReadFile(blobPath)
		}
		if err != nil {
			// 在 manifests 中按 digest 查找
			data = s.findManifestByDigest(hash, candidates)
		}
		if data == nil {
			writeV2Error(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return
		}
	} else {
		// ref 是 tag，从 manifests 目录查找
		for _, n := range candidates {
			if manifestPath, ok := safePath(s.imageRoot, "manifests", n, ref+".json"); ok {
				data, err = os.ReadFile(manifestPath)
				if err == nil {
					break
				}
			}
			if manifestPath, ok := safePath(s.imageRoot, "manifests", n, ref); ok {
				data, err = os.ReadFile(manifestPath)
				if err == nil {
					break
				}
			}
		}
		if err != nil {
			writeV2Error(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest unknown")
			return
		}
	}

	// 检测 media type
	contentType := "application/vnd.oci.image.manifest.v1+json"
	if strings.Contains(string(data), "application/vnd.docker.distribution.manifest") {
		contentType = "application/vnd.docker.distribution.manifest.v2+json"
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.Header().Set("Docker-Content-Digest", digestOfData(data))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(data)
	}
}

// serveBlob 提供 blob（layer 或 config）
func (s *Server) serveBlob(w http.ResponseWriter, r *http.Request, digest string) {
	// digest 格式: sha256:xxxx
	if !strings.HasPrefix(digest, "sha256:") {
		writeV2Error(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}
	hash := strings.TrimPrefix(digest, "sha256:")
	blobPath, ok := safePath(s.imageRoot, "blobs", "sha256", hash)
	if !ok {
		writeV2Error(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}

	info, err := os.Stat(blobPath)
	if err != nil {
		writeV2Error(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob unknown to registry")
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	w.Header().Set("Docker-Content-Digest", digest)

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	f, err := os.Open(blobPath)
	if err != nil {
		http.Error(w, "read blob", http.StatusInternalServerError)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, "", info.ModTime(), f)
}

func sha256Hash(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func digestOfData(data []byte) string {
	return "sha256:" + sha256Hash(data)
}

// rebuildManifestDigestIndex 扫描 manifests/** 建立 sha256(hex) → 文件路径索引（启动时一次；miss 时 scanManifestByDigest 会回填）。
func (s *Server) rebuildManifestDigestIndex() {
	manifestRoot := filepath.Join(s.imageRoot, "manifests")

	s.digestMu.Lock()
	defer s.digestMu.Unlock()

	if s.manifestByDigest == nil {
		s.manifestByDigest = make(map[string]string)
	} else {
		clear(s.manifestByDigest)
	}

	_ = filepath.WalkDir(manifestRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		s.manifestByDigest[sha256Hash(data)] = path
		return nil
	})
}

type v2ErrorsBody struct {
	Errors []v2ErrorItem `json:"errors"`
}

type v2ErrorItem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeV2Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v2ErrorsBody{
		Errors: []v2ErrorItem{{Code: code, Message: message}},
	})
}

// findManifestByDigest 在 manifests 目录中按 digest 查找（先查内存索引，再按 name 候选目录回退扫描）。
func (s *Server) findManifestByDigest(hash string, nameCandidates []string) []byte {
	s.digestMu.RLock()
	path, ok := s.manifestByDigest[hash]
	s.digestMu.RUnlock()
	if ok {
		data, err := os.ReadFile(path)
		if err == nil && sha256Hash(data) == hash {
			return data
		}
	}

	data, foundPath := s.scanManifestByDigest(hash, nameCandidates)
	if data != nil && foundPath != "" {
		s.digestMu.Lock()
		s.manifestByDigest[hash] = foundPath
		s.digestMu.Unlock()
	}
	return data
}

// scanManifestByDigest 在候选仓库目录下逐文件匹配 digest（O(n) 回退路径）。
func (s *Server) scanManifestByDigest(hash string, nameCandidates []string) (data []byte, path string) {
	for _, name := range nameCandidates {
		dir, ok := safePath(s.imageRoot, "manifests", name)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			fp := filepath.Join(dir, e.Name())
			b, err := os.ReadFile(fp)
			if err != nil {
				continue
			}
			if sha256Hash(b) == hash {
				return b, fp
			}
		}
	}
	return nil, ""
}

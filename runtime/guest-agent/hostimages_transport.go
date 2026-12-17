package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const hostImagesMount = "/mnt/hostimages"

// hostImagesRegistryTransport serves the same paths as pkg/registry.Server but reads from the 9p-mounted host image store.
type hostImagesRegistryTransport struct {
	stats *imageTransferStats
}

var manifestDigestCache sync.Map // digest(string) -> manifest data([]byte)

func (t hostImagesRegistryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return textResp(http.StatusMethodNotAllowed, ""), nil
	}
	path := req.URL.Path
	if path == "/v2/" || path == "/v2" {
		r := textResp(http.StatusOK, "{}")
		r.Header.Set("Docker-Distribution-API-Version", "registry/2.0")
		r.Header.Set("Content-Type", "application/json")
		return r, nil
	}

	trimmed := strings.TrimPrefix(path, "/v2/")
	if i := strings.Index(trimmed, "/blobs/"); i > 0 {
		digest := trimmed[i+len("/blobs/"):]
		resp, err := serveBlobHTTP(req.Method, hostImagesMount, digest)
		if err == nil && req.Method == http.MethodGet && resp != nil && resp.StatusCode == http.StatusOK && resp.Body != nil && resp.ContentLength > 0 {
			resp.Body = newBlobProgressReader(resp.Body, digest, resp.ContentLength, t.stats)
		}
		return resp, err
	}

	body, ctype, code := serveManifestBytes(hostImagesMount, trimmed)
	if code == http.StatusNotFound {
		return textResp(code, ""), nil
	}
	h := make(http.Header)
	h.Set("Content-Type", ctype)
	h.Set("Docker-Content-Digest", "sha256:"+sha256Hex(body))
	h.Set("Content-Length", fmt.Sprintf("%d", len(body)))
	r := &http.Response{
		StatusCode: code,
		Header:     h,
	}
	if req.Method == http.MethodHead {
		r.Body = io.NopCloser(bytes.NewReader(nil))
		r.ContentLength = int64(len(body))
	} else {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	return r, nil
}

func textResp(code int, s string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(s)),
	}
}

func serveManifestBytes(root, trimmed string) (body []byte, contentType string, code int) {
	i := strings.Index(trimmed, "/manifests/")
	if i <= 0 {
		return nil, "", http.StatusNotFound
	}
	name := trimmed[:i]
	ref := trimmed[i+len("/manifests/"):]
	candidates := []string{name}
	if strings.HasPrefix(name, "library/") {
		candidates = append(candidates, strings.TrimPrefix(name, "library/"))
	}

	var data []byte
	var err error

	if strings.HasPrefix(ref, "sha256:") {
		hash := strings.TrimPrefix(ref, "sha256:")
		if p, ok := safePathJoin(root, "blobs", "sha256", hash); ok {
			data, err = os.ReadFile(p)
		}
		if err != nil || len(data) == 0 {
			data = findManifestByDigest(root, hash, candidates)
		}
	} else {
		for _, n := range candidates {
			if manifestPath, ok := safePathJoin(root, "manifests", n, ref+".json"); ok {
				data, err = os.ReadFile(manifestPath)
				if err == nil {
					break
				}
			}
			if manifestPath, ok := safePathJoin(root, "manifests", n, ref); ok {
				data, err = os.ReadFile(manifestPath)
				if err == nil {
					break
				}
			}
		}
	}

	if len(data) == 0 {
		return nil, "", http.StatusNotFound
	}
	ctype := "application/vnd.oci.image.manifest.v1+json"
	if strings.Contains(string(data), "application/vnd.docker.distribution.manifest") {
		ctype = "application/vnd.docker.distribution.manifest.v2+json"
	}
	return data, ctype, http.StatusOK
}

func serveBlobHTTP(method, root, digest string) (*http.Response, error) {
	if !strings.HasPrefix(digest, "sha256:") {
		return textResp(http.StatusNotFound, ""), nil
	}
	hash := strings.TrimPrefix(digest, "sha256:")

	// First try the blobs directory.
	p, ok := safePathJoin(root, "blobs", "sha256", hash)
	if ok {
		if info, err := os.Stat(p); err == nil {
			return serveBlobFile(method, p, digest, info.Size())
		}
	}

	// Fallback: containerd may request the manifest itself by digest.
	// Scan manifests directory for a file whose sha256 matches.
	if data := findManifestByDigest(root, hash, nil); data != nil {
		h := make(http.Header)
		h.Set("Content-Type", "application/octet-stream")
		h.Set("Docker-Content-Digest", digest)
		h.Set("Content-Length", fmt.Sprintf("%d", len(data)))
		if method == http.MethodHead {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        h,
				Body:          io.NopCloser(strings.NewReader("")),
				ContentLength: int64(len(data)),
			}, nil
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        h,
			Body:          io.NopCloser(bytes.NewReader(data)),
			ContentLength: int64(len(data)),
		}, nil
	}

	return textResp(http.StatusNotFound, ""), nil
}

func serveBlobFile(method, path, digest string, size int64) (*http.Response, error) {
	h := make(http.Header)
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Docker-Content-Digest", digest)
	h.Set("Content-Length", fmt.Sprintf("%d", size))

	if method == http.MethodHead {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        h,
			Body:          io.NopCloser(strings.NewReader("")),
			ContentLength: size,
		}, nil
	}

	f, err := os.Open(path)
	if err != nil {
		return textResp(http.StatusInternalServerError, ""), nil
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        h,
		Body:          f,
		ContentLength: size,
	}, nil
}

func findManifestByDigest(root, hash string, nameCandidates []string) []byte {
	if cached, ok := manifestDigestCache.Load(hash); ok {
		return cached.([]byte)
	}
	// If no candidates given, scan all subdirectories under manifests/.
	if len(nameCandidates) == 0 {
		manifestRoot, ok := safePathJoin(root, "manifests")
		if !ok {
			return nil
		}
		nameCandidates = listSubdirs(manifestRoot)
	}
	for _, name := range nameCandidates {
		dir, ok := safePathJoin(root, "manifests", name)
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
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			d := sha256Hex(data)
			manifestDigestCache.Store(d, data)
			if d == hash {
				return data
			}
		}
	}
	return nil
}

// listSubdirs returns immediate subdirectory names (non-recursive).
func listSubdirs(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func safePathJoin(root string, parts ...string) (string, bool) {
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

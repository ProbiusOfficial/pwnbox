package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pwnbox/runtime/pkg/image/oci"
)

func TestStreamBlobToStore_RangeResumeHTTP(t *testing.T) {
	payload := make([]byte, 128)
	for i := range payload {
		payload[i] = byte(i)
	}
	dgst := oci.FromBytes(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=40-" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 40-%d/%d", len(payload)-1, len(payload)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[40:])
			return
		}
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	tmpDir := t.TempDir()
	store, err := NewStore(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.TempBlobPath(dgst), payload[:40], 0644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(WithMirrors([]RegistryMirror{{Name: "t", Host: srv.URL}}))
	err = reg.streamBlobToStoreWithClientAuth(context.Background(), reg.client, srv.URL, "library/test", dgst, "", nil, store, nil, int64(len(payload)))
	if err != nil {
		t.Fatalf("streamBlobToStore: %v", err)
	}
	if !store.HasBlob(context.Background(), dgst) {
		t.Fatal("expected blob after ranged download")
	}
	got, err := store.GetBlob(context.Background(), dgst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatal("blob content mismatch after resume")
	}
}

func TestStreamBlobToStore_Full200ClearsPartial(t *testing.T) {
	payload := []byte("hello range fallback")
	dgst := oci.FromBytes(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Ignore Range: return full body so client strips tmp and retries.
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	tmpDir := t.TempDir()
	store, err := NewStore(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.TempBlobPath(dgst), payload[:3], 0644); err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(WithMirrors([]RegistryMirror{{Name: "t", Host: srv.URL}}))
	err = reg.streamBlobToStoreWithClientAuth(context.Background(), reg.client, srv.URL, "library/test", dgst, "", nil, store, nil, int64(len(payload)))
	if err != nil {
		t.Fatalf("streamBlobToStore: %v", err)
	}
	got, err := store.GetBlob(context.Background(), dgst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(payload) {
		t.Fatalf("got %q want %q", got, payload)
	}
}

func TestRegistryPullFromIntoStore_NeedUAConcurrentDoesNotRace(t *testing.T) {
	payload := []byte("config payload")
	dgst := oci.FromBytes(payload)
	manifest := oci.Manifest{
		Config: oci.Descriptor{
			MediaType: "application/vnd.oci.image.config.v1+json",
			Digest:    dgst,
			Size:      int64(len(payload)),
		},
	}

	var uaViolations atomic.Int32
	uaServer := newPullTestServer(t, manifest, payload, true, &uaViolations)
	plainServer := newPullTestServer(t, manifest, payload, false, &uaViolations)

	reg := NewRegistry()
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			store, err := NewStore(t.TempDir())
			if err != nil {
				errs <- err
				return
			}
			_, err = reg.pullFromIntoStoreWithAuth(ctx, RegistryMirror{Name: "ua", Host: uaServer.URL, NeedUA: true}, "library/test", "latest", store, nil)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			store, err := NewStore(t.TempDir())
			if err != nil {
				errs <- err
				return
			}
			_, err = reg.pullFromIntoStoreWithAuth(ctx, RegistryMirror{Name: "plain", Host: plainServer.URL}, "library/test", "latest", store, nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("pullFromIntoStore: %v", err)
		}
	}
	if uaViolations.Load() != 0 {
		t.Fatalf("unexpected User-Agent on concurrent pull, violations=%d", uaViolations.Load())
	}
}

func TestRegistryPullFromExplicitRegistryUsesRepositoryPath(t *testing.T) {
	payload := []byte("config payload")
	dgst := oci.FromBytes(payload)
	manifest := oci.Manifest{Config: oci.Descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: dgst, Size: int64(len(payload))}}
	var manifestPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			manifestPath = r.URL.Path
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_ = json.NewEncoder(w).Encode(manifest)
			return
		}
		if strings.Contains(r.URL.Path, "/blobs/") {
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	_, err = reg.pullFromIntoStoreWithAuth(context.Background(), RegistryMirror{Name: "private", Host: srv.URL}, "lab/challenge", "latest", store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if manifestPath != "/v2/lab/challenge/manifests/latest" {
		t.Fatalf("manifest path = %q", manifestPath)
	}
}

func TestRegistryBearerChallengeUsesBasicCredentialsForToken(t *testing.T) {
	payload := []byte("config payload")
	dgst := oci.FromBytes(payload)
	manifest := oci.Manifest{Config: oci.Descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: dgst, Size: int64(len(payload))}}
	var tokenUser, tokenPass string
	var tokenSrv *httptest.Server
	tokenSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenUser, tokenPass, _ = r.BasicAuth()
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "token-123"})
	}))
	t.Cleanup(tokenSrv.Close)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token-123" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+tokenSrv.URL+`",service="test"`)
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_ = json.NewEncoder(w).Encode(manifest)
			return
		}
		if strings.Contains(r.URL.Path, "/blobs/") {
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	auth := &RegistryAuth{Registry: "example.test", Username: "test-user", Password: "secret"}
	_, err = reg.pullFromIntoStoreWithAuth(context.Background(), RegistryMirror{Name: "private", Host: srv.URL}, "lab/challenge", "latest", store, auth)
	if err != nil {
		t.Fatal(err)
	}
	if tokenUser != "test-user" || tokenPass != "secret" {
		t.Fatalf("token basic auth = %q/%q", tokenUser, tokenPass)
	}
}

func TestRegistryBasicAuth(t *testing.T) {
	payload := []byte("config payload")
	dgst := oci.FromBytes(payload)
	manifest := oci.Manifest{Config: oci.Descriptor{MediaType: "application/vnd.oci.image.config.v1+json", Digest: dgst, Size: int64(len(payload))}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "user" || p != "pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			http.Error(w, "auth required", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_ = json.NewEncoder(w).Encode(manifest)
			return
		}
		if strings.Contains(r.URL.Path, "/blobs/") {
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	auth := &RegistryAuth{Registry: "example.test", Username: "user", Password: "pass"}
	if _, err := reg.pullFromIntoStoreWithAuth(context.Background(), RegistryMirror{Name: "private", Host: srv.URL}, "repo/img", "latest", store, auth); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryAuthStorePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".helloctf", "registry-auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"auths":[]}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := SaveRegistryAuth(path, RegistryAuth{Registry: "example.com", Username: "user", Password: "pass"}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0600 {
		t.Fatalf("auth file mode = %o, want 0600", got)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	} else if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0700 {
		t.Fatalf("auth dir mode = %o, want 0700", got)
	}
}

func newPullTestServer(t *testing.T, manifest oci.Manifest, payload []byte, needUA bool, violations *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := r.UserAgent()
		if needUA && ua != dockerUA {
			violations.Add(1)
			http.Error(w, "missing docker user-agent", http.StatusBadRequest)
			return
		}
		if !needUA && ua == dockerUA {
			violations.Add(1)
			http.Error(w, "unexpected docker user-agent", http.StatusBadRequest)
			return
		}

		switch {
		case strings.HasSuffix(r.URL.Path, "/manifests/latest"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			if err := json.NewEncoder(w).Encode(manifest); err != nil {
				t.Errorf("encode manifest: %v", err)
			}
		case strings.Contains(r.URL.Path, "/blobs/"):
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRegistryOfflinePullMakesNoRequests(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ref, err := ParseImageReference("example/image:latest")
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWNBOX_OFFLINE", "1")
	reg := NewRegistry(WithMirrors([]RegistryMirror{{Name: "test", Host: srv.URL}}))
	_, err = reg.PullReference(context.Background(), ref, store, nil)
	if err == nil || !strings.Contains(err.Error(), "PWNBOX_OFFLINE=1") {
		t.Fatalf("offline PullReference error = %v", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("offline PullReference made %d requests", got)
	}
}

func TestRegistryRejectsManifestDescriptorsBeforeBlobRequest(t *testing.T) {
	validConfig := oci.Descriptor{Digest: oci.FromBytes([]byte("config")), Size: 6}
	validLayer := oci.Descriptor{Digest: oci.FromBytes([]byte("layer")), Size: 5}
	tests := []struct {
		name     string
		manifest oci.Manifest
		want     string
	}{
		{
			name: "config digest traversal",
			manifest: oci.Manifest{Config: oci.Descriptor{
				Digest: oci.FromString("sha256:../../outside"), Size: 1,
			}},
			want: "config descriptor digest",
		},
		{
			name: "layer digest traversal",
			manifest: oci.Manifest{Config: validConfig, Layers: []oci.Descriptor{
				{Digest: oci.FromString("sha256:..\\outside"), Size: 1},
			}},
			want: "layer 1 descriptor digest",
		},
		{
			name: "negative size",
			manifest: oci.Manifest{Config: oci.Descriptor{
				Digest: validConfig.Digest, Size: -1,
			}},
			want: "size is negative",
		},
		{
			name: "unreasonable layer size",
			manifest: oci.Manifest{Config: validConfig, Layers: []oci.Descriptor{
				{Digest: validLayer.Digest, Size: maxRegistryLayerBytes + 1},
			}},
			want: "exceeds limit",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var blobRequests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/manifests/"):
					w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
					_ = json.NewEncoder(w).Encode(tc.manifest)
				case strings.Contains(r.URL.Path, "/blobs/"):
					blobRequests.Add(1)
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			store, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			reg := NewRegistry()
			_, err = reg.pullFromIntoStoreWithAuth(context.Background(), RegistryMirror{Name: "test", Host: srv.URL}, "test/image", "latest", store, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("manifest validation error = %v, want containing %q", err, tc.want)
			}
			if got := blobRequests.Load(); got != 0 {
				t.Fatalf("invalid manifest caused %d blob requests", got)
			}
		})
	}
}

func TestRegistryAttemptDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	reg := NewRegistry(WithRegistryTimeouts(40*time.Millisecond, time.Second))
	start := time.Now()
	_, err := reg.fetchManifestWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", "latest", "", nil)
	if err == nil {
		t.Fatal("expected attempt deadline error")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("attempt deadline took %s", elapsed)
	}
}

func TestRegistryBodyIdleDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		_, _ = w.Write([]byte(`{"schemaVersion":2,`))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	reg := NewRegistry(WithRegistryTimeouts(time.Second, 40*time.Millisecond))
	start := time.Now()
	_, err := reg.fetchManifestWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", "latest", "", nil)
	if err == nil || (!strings.Contains(err.Error(), "idle timeout") && !strings.Contains(err.Error(), "closed response body")) {
		t.Fatalf("body idle error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("body idle deadline took %s", elapsed)
	}
}

func TestRegistryBackoffStopsOnCancellation(t *testing.T) {
	requestSeen := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requestSeen <- struct{}{}:
		default:
		}
		http.Error(w, "retry", http.StatusInternalServerError)
	}))
	defer srv.Close()

	payload := []byte("blob")
	dgst := oci.FromBytes(payload)
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- reg.streamBlobToStoreWithRetryWithClientAuth(ctx, reg.client, srv.URL, "test/image", dgst, "", nil, store, nil, int64(len(payload)))
	}()
	<-requestSeen
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("retry cancellation error = %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("retry cancellation took %s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("retry backoff did not exit after cancellation")
	}
}

func TestRegistryTransientFailurePreservesPartAndResumes(t *testing.T) {
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	dgst := oci.FromBytes(payload)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") == "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(payload)-1, len(payload)))
			_, _ = w.Write(payload[:12])
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			panic(http.ErrAbortHandler)
		}
		if got, want := r.Header.Get("Range"), "bytes=12-"; got != want {
			t.Errorf("Range = %q, want %q", got, want)
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 12-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[12:])
	}))
	defer srv.Close()

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry()
	if err := reg.streamBlobToStoreWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", dgst, "", nil, store, nil, int64(len(payload))); err == nil {
		t.Fatal("first interrupted request succeeded")
	}
	part, err := os.ReadFile(store.TempBlobPath(dgst))
	if err != nil || string(part) != string(payload[:12]) {
		t.Fatalf("preserved part = %q, %v", part, err)
	}
	if err := reg.streamBlobToStoreWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", dgst, "", nil, store, nil, int64(len(payload))); err != nil {
		t.Fatalf("resumed request: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

func TestRegistryBlobAttemptDeadlineOnlyBoundsHeaders(t *testing.T) {
	payload := []byte("slow but continuously flowing body")
	dgst := oci.FromBytes(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		for _, b := range payload {
			_, _ = w.Write([]byte{b})
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}))
	defer srv.Close()

	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(WithRegistryTimeouts(30*time.Millisecond, 100*time.Millisecond))
	start := time.Now()
	if err := reg.streamBlobToStoreWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", dgst, "", nil, store, nil, int64(len(payload))); err != nil {
		t.Fatalf("slow streaming body failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed <= 30*time.Millisecond {
		t.Fatalf("test body completed too quickly: %s", elapsed)
	}
}

func TestRegistryDigestManifestVerifiesBodySizeAndSHA(t *testing.T) {
	configData := []byte(`{"architecture":"amd64","os":"linux"}`)
	configDigest := oci.FromBytes(configData)
	manifest := oci.Manifest{Config: oci.Descriptor{
		MediaType: "application/vnd.oci.image.config.v1+json",
		Digest:    configDigest,
		Size:      int64(len(configData)),
	}}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	digest := oci.FromBytes(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	reg := NewRegistry()
	if _, err := reg.fetchManifestByDigestWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", digest, "", nil, int64(len(body))); err != nil {
		t.Fatalf("valid digest manifest rejected: %v", err)
	}
	if _, err := reg.fetchManifestByDigestWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", digest, "", nil, int64(len(body)+1)); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("size mismatch error = %v", err)
	}
	wrongDigest := oci.FromBytes(append(append([]byte(nil), body...), '\n'))
	if _, err := reg.fetchManifestByDigestWithClientAuth(context.Background(), reg.client, srv.URL, "test/image", wrongDigest, "", nil, int64(len(body))); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
		t.Fatalf("digest mismatch error = %v", err)
	}
}

func TestParseRegistryContentRange(t *testing.T) {
	start, end, total, err := parseRegistryContentRange("bytes 40-99/128")
	if err != nil || start != 40 || end != 99 || total != 128 {
		t.Fatalf("parseRegistryContentRange = %d, %d, %d, %v", start, end, total, err)
	}
	for _, value := range []string{"", "items 0-1/2", "bytes 9-2/10", "bytes 0-10/10", "bytes 0-1/*"} {
		if _, _, _, err := parseRegistryContentRange(value); err == nil {
			t.Errorf("parseRegistryContentRange(%q) succeeded", value)
		}
	}
}

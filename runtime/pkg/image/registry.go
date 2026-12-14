package image

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/term"
	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/image/oci"
	"pwnbox/runtime/pkg/paths"
)

// Registry 镜像仓库客户端
type Registry struct {
	client          *http.Client
	mirrors         []RegistryMirror
	useMock         bool
	concurrency     int // layer 并发下载数，默认 5
	maxRetries      int // 最大重试次数，默认 3
	platform        string
	attemptTimeout  time.Duration
	bodyIdleTimeout time.Duration
}

// RegistryMirror 镜像加速器
type RegistryMirror struct {
	Name    string
	Host    string
	AuthURL string
	NeedUA  bool // 是否需要 Docker User-Agent
}

// DefaultRegistryMirrors 硬编码的默认镜像加速器（配置文件未设置时使用）
var DefaultRegistryMirrors = []RegistryMirror{
	{Name: "1ms", Host: "https://docker.1ms.run", AuthURL: "https://docker.1ms.run/openapi/v1/auth/token?service=docker.1ms.run&scope=repository:%s:pull"},
	{Name: "0e7", Host: "https://mirrors.0e7.cn", AuthURL: "https://mirrors.0e7.cn/token?service=registry.docker.io&scope=repository:%s:pull", NeedUA: true},
	{Name: "dockerhub", Host: "https://registry-1.docker.io", AuthURL: "https://auth.docker.io/token?service=registry.docker.io&scope=repository:%s:pull"},
}

const (
	dockerUA = "docker/27.0.0 containerd/1.7.0 buildkit/0.12.0 containers/0.1.0"

	maxRegistryErrorBodyBytes int64 = 64 << 10
	maxRegistryAuthBodyBytes  int64 = 1 << 20
	maxRegistryManifestBytes  int64 = 32 << 20
	maxRegistryConfigBytes    int64 = 16 << 20
	maxRegistryLayerBytes     int64 = 20 << 30
	maxRegistryDescriptors          = 8192

	defaultRegistryAttemptTimeout  = 2 * time.Minute
	defaultRegistryBodyIdleTimeout = 30 * time.Second
)

// RegistryOption Registry 配置选项
type RegistryOption func(*Registry)

func WithMock() RegistryOption {
	return func(r *Registry) { r.useMock = true }
}

func WithMirrors(mirrors []RegistryMirror) RegistryOption {
	return func(r *Registry) { r.mirrors = mirrors }
}

func WithConcurrency(n int) RegistryOption {
	return func(r *Registry) { r.concurrency = n }
}

func WithPlatform(platform string) RegistryOption {
	return func(r *Registry) { r.platform = strings.TrimSpace(platform) }
}

// WithRegistryTimeouts sets the total deadline for each HTTP attempt and the
// maximum idle interval between body reads. Non-positive values use defaults.
func WithRegistryTimeouts(attempt, bodyIdle time.Duration) RegistryOption {
	return func(r *Registry) {
		r.attemptTimeout = attempt
		r.bodyIdleTimeout = bodyIdle
	}
}

// NewRegistry 创建 Registry 客户端
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		client:          &http.Client{},
		mirrors:         DefaultRegistryMirrors,
		useMock:         false,
		concurrency:     5,
		maxRetries:      3,
		attemptTimeout:  defaultRegistryAttemptTimeout,
		bodyIdleTimeout: defaultRegistryBodyIdleTimeout,
	}
	for _, opt := range opts {
		opt(r)
	}
	if r.concurrency < 1 {
		r.concurrency = 1
	}
	return r
}

func newRegistryProgress() *mpb.Progress {
	opts := []mpb.ContainerOption{
		mpb.WithOutput(os.Stderr),
		mpb.WithWidth(80),
	}
	if !term.IsTerminal(int(os.Stderr.Fd())) {
		opts = append(opts, mpb.WithAutoRefresh())
	}
	return mpb.New(opts...)
}

// Pull 从 registry 拉取镜像，将 layer/config blob 流式写入 store（不落盘全量到内存）。
func (r *Registry) PullReference(ctx context.Context, ref ImageReference, store *Store, auths []RegistryAuth) (*oci.Manifest, error) {
	if r.useMock {
		return r.pullMock(ctx, ref.StoreName, ref.Tag, store)
	}
	if gbconfig.OfflineMode() {
		return nil, fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): image %s:%s is not available locally", ref.StoreName, ref.Tag)
	}
	if strings.TrimSpace(r.platform) == "" {
		if _, err := paths.ResolveGuestArch(); err != nil {
			return nil, fmt.Errorf("resolve registry guest platform: %w", err)
		}
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}

	if ref.ExplicitRegistry {
		auth := RegistryAuthFor(auths, ref.RegistryHost)
		mirror := RegistryMirror{Name: ref.RegistryHost, Host: "https://" + ref.RegistryHost}
		fmt.Printf("  Trying %s (%s)...\n", mirror.Name, mirror.Host)
		manifest, err := r.pullFromIntoStoreWithAuth(ctx, mirror, ref.Repository, ref.Tag, store, auth)
		if err != nil {
			return nil, fmt.Errorf("registry %s failed: %w", ref.RegistryHost, err)
		}
		fmt.Printf("  Success via %s\n", mirror.Name)
		return manifest, nil
	}

	var lastErr error
	for _, mirror := range r.mirrors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fmt.Printf("  Trying %s (%s)...\n", mirror.Name, mirror.Host)
		auth := RegistryAuthFor(auths, mirrorHostKey(mirror.Host))
		manifest, err := r.pullFromIntoStoreWithAuth(ctx, mirror, ref.Repository, ref.Tag, store, auth)
		if err == nil {
			fmt.Printf("  Success via %s\n", mirror.Name)
			return manifest, nil
		}
		fmt.Printf("  Failed: %v\n", err)
		lastErr = err
	}

	return nil, fmt.Errorf("all registry mirrors failed, last error: %w", lastErr)
}

// pullFromIntoStoreWithAuth streams blobs into the local store.
func (r *Registry) pullFromIntoStoreWithAuth(ctx context.Context, mirror RegistryMirror, name, tag string, store *Store, auth *RegistryAuth) (*oci.Manifest, error) {
	client := r.client
	if mirror.NeedUA {
		client = &http.Client{Transport: uaTransport{base: http.DefaultTransport}}
	}

	var token string
	if mirror.AuthURL != "" {
		var err error
		token, err = r.getAuthTokenWithClientAuth(ctx, client, mirror.AuthURL, name, auth)
		if err != nil {
			return nil, fmt.Errorf("auth failed (%s): %w", mirror.Name, err)
		}
	}

	manifest, err := r.fetchManifestWithClientAuth(ctx, client, mirror.Host, name, tag, token, auth)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest failed (%s): %w", mirror.Name, err)
	}
	if err := validateRegistryManifest(manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest (%s): %w", mirror.Name, err)
	}

	p := newRegistryProgress()
	defer p.Wait()

	var onConfig func(int64)
	if manifest.Config.Size > 0 {
		cbar := p.AddBar(manifest.Config.Size,
			mpb.PrependDecorators(decor.Name("config", decor.WCSyncWidth)),
			mpb.AppendDecorators(
				decor.CountersKibiByte(" % .2f / % .2f"),
				decor.Name("  "),
				decor.Percentage(),
			),
		)
		onConfig = func(w int64) { cbar.SetCurrent(w) }
	}
	if err := r.streamBlobToStoreWithRetryWithClientAuth(ctx, client, mirror.Host, name, manifest.Config.Digest, token, auth, store, onConfig, manifest.Config.Size); err != nil {
		return nil, fmt.Errorf("fetch config failed (%s): %w", mirror.Name, err)
	}

	errs := make([]error, len(manifest.Layers))
	sem := make(chan struct{}, r.concurrency)
	var wg sync.WaitGroup

	nLayers := len(manifest.Layers)

	for i, layerDesc := range manifest.Layers {
		wg.Add(1)
		go func(idx int, desc oci.Descriptor) {
			defer wg.Done()

			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			defer func() { <-sem }()

			label := fmt.Sprintf("layer %d/%d", idx+1, nLayers)
			bar := p.AddBar(desc.Size,
				mpb.PrependDecorators(decor.Name(label, decor.WCSyncWidth)),
				mpb.AppendDecorators(
					decor.CountersKibiByte(" % .2f / % .2f"),
					decor.Name("  "),
					decor.Percentage(),
				),
			)
			onProgress := func(written int64) {
				bar.SetCurrent(written)
			}

			err := r.streamBlobToStoreWithRetryWithClientAuth(ctx, client, mirror.Host, name, desc.Digest, token, auth, store, onProgress, desc.Size)
			if err != nil {
				errs[idx] = fmt.Errorf("fetch layer %d failed (%s): %w", idx+1, mirror.Name, err)
				bar.Abort(false)
				return
			}
			bar.SetCurrent(desc.Size)
		}(i, layerDesc)
	}
	wg.Wait()

	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}

	return manifest, nil
}

func waitRegistryBackoff(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *Registry) streamBlobToStoreWithRetryWithClientAuth(ctx context.Context, client *http.Client, host, name string, dgst oci.Digest, token string, auth *RegistryAuth, store *Store, onProgress func(int64), expectedTotal int64) error {
	var lastErr error
	for attempt := 0; attempt <= r.maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			backoff := time.Duration(1<<(attempt-1)) * time.Second
			if err := waitRegistryBackoff(ctx, backoff); err != nil {
				return err
			}
		}
		err := r.streamBlobToStoreWithClientAuth(ctx, client, host, name, dgst, token, auth, store, onProgress, expectedTotal)
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

func (r *Registry) streamBlobToStoreWithClientAuth(ctx context.Context, client *http.Client, host, name string, dgst oci.Digest, token string, auth *RegistryAuth, store *Store, onProgress func(int64), expectedTotal int64) error {
	if err := validateRegistryDescriptor("blob descriptor", oci.Descriptor{Digest: dgst, Size: expectedTotal}, maxRegistryLayerBytes); err != nil {
		return err
	}
	blobURL := fmt.Sprintf("%s/v2/%s/blobs/%s", host, name, dgst)
	tmpPath := store.TempBlobPath(dgst)
	if tmpPath == "" {
		return fmt.Errorf("safe blob path could not be resolved for %s", dgst)
	}

	for redo := 0; redo < 4; redo++ {
		req, err := http.NewRequestWithContext(ctx, "GET", blobURL, nil)
		if err != nil {
			return err
		}
		authorizeRegistryRequest(req, token, auth)

		var rangeStart int64
		if expectedTotal > 0 {
			if st, err := os.Stat(tmpPath); err == nil && st.Size() > 0 && st.Size() < expectedTotal {
				rangeStart = st.Size()
				req.Header.Set("Range", fmt.Sprintf("bytes=%d-", rangeStart))
			}
		}

		resp, err := r.doRegistryRequest(ctx, client, req, auth, name)
		if err != nil {
			return err
		}

		if rangeStart > 0 && resp.StatusCode == http.StatusOK {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			os.Remove(tmpPath)
			continue
		}
		if rangeStart > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			os.Remove(tmpPath)
			continue
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			slurp, _ := readLimitedBody(resp.Body, maxRegistryErrorBodyBytes)
			resp.Body.Close()
			return fmt.Errorf("HTTP %d for blob %s: %s", resp.StatusCode, dgst, string(slurp[:min(len(slurp), 200)]))
		}

		_, err = store.SaveBlobStream(ctx, dgst, expectedTotal, resp.Body, onProgress)
		resp.Body.Close()
		return err
	}
	return fmt.Errorf("blob download %s: too many retries after range/full mismatch", dgst)
}

// uaTransport 添加 Docker User-Agent 的 Transport
type uaTransport struct{ base http.RoundTripper }

func (t uaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Header.Set("User-Agent", dockerUA)
	return t.base.RoundTrip(req)
}

func authorizeRegistryRequest(req *http.Request, token string, auth *RegistryAuth) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		return
	}
	if auth != nil && auth.Username != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}
}

func validateRegistryDescriptor(kind string, desc oci.Descriptor, maxSize int64) error {
	if err := desc.Digest.Validate(); err != nil {
		return fmt.Errorf("%s digest: %w", kind, err)
	}
	if desc.Size < 0 {
		return fmt.Errorf("%s size is negative: %d", kind, desc.Size)
	}
	if desc.Size > maxSize {
		return fmt.Errorf("%s size %d exceeds limit %d", kind, desc.Size, maxSize)
	}
	return nil
}

func validateRegistryManifest(manifest *oci.Manifest) error {
	if manifest == nil {
		return fmt.Errorf("manifest is nil")
	}
	if len(manifest.Layers) > maxRegistryDescriptors {
		return fmt.Errorf("manifest has %d layers, limit is %d", len(manifest.Layers), maxRegistryDescriptors)
	}
	if err := validateRegistryDescriptor("config descriptor", manifest.Config, maxRegistryConfigBytes); err != nil {
		return err
	}
	for i, layer := range manifest.Layers {
		if err := validateRegistryDescriptor(fmt.Sprintf("layer %d descriptor", i+1), layer, maxRegistryLayerBytes); err != nil {
			return err
		}
	}
	return nil
}

func validateRegistryIndex(index *oci.Index) error {
	if index == nil {
		return fmt.Errorf("manifest index is nil")
	}
	if len(index.Manifests) > maxRegistryDescriptors {
		return fmt.Errorf("manifest index has %d entries, limit is %d", len(index.Manifests), maxRegistryDescriptors)
	}
	for i, desc := range index.Manifests {
		if err := validateRegistryDescriptor(fmt.Sprintf("manifest descriptor %d", i+1), desc, maxRegistryManifestBytes); err != nil {
			return err
		}
	}
	return nil
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	lr := &io.LimitedReader{R: r, N: limit + 1}
	body, err := io.ReadAll(lr)
	if err != nil {
		return body, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return body, nil
}

var errRegistryBodyIdle = errors.New("registry response body idle timeout")

type registryDeadlineBody struct {
	body      io.ReadCloser
	cancel    context.CancelFunc
	idle      time.Duration
	timer     *time.Timer
	timedOut  atomic.Bool
	closeOnce sync.Once
}

func newRegistryDeadlineBody(body io.ReadCloser, idle time.Duration, cancel context.CancelFunc) *registryDeadlineBody {
	b := &registryDeadlineBody{body: body, cancel: cancel, idle: idle}
	if idle > 0 {
		b.timer = time.AfterFunc(idle, func() {
			b.timedOut.Store(true)
			_ = b.body.Close()
		})
	}
	return b
}

func (b *registryDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 && b.timer != nil {
		b.timer.Reset(b.idle)
	}
	if b.timedOut.Load() {
		return n, fmt.Errorf("%w after %s", errRegistryBodyIdle, b.idle)
	}
	return n, err
}

func (b *registryDeadlineBody) Close() error {
	var err error
	b.closeOnce.Do(func() {
		if b.timer != nil {
			b.timer.Stop()
		}
		err = b.body.Close()
		b.cancel()
	})
	return err
}

func (r *Registry) doHTTPAttempt(client *http.Client, req *http.Request) (*http.Response, error) {
	attemptTimeout := r.attemptTimeout
	if attemptTimeout <= 0 {
		attemptTimeout = defaultRegistryAttemptTimeout
	}
	idleTimeout := r.bodyIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultRegistryBodyIdleTimeout
	}
	attemptCtx, cancel := context.WithTimeout(req.Context(), attemptTimeout)
	attemptReq := req.Clone(attemptCtx)
	resp, err := client.Do(attemptReq)
	if err != nil {
		cancel()
		if attemptCtx.Err() != nil {
			return nil, fmt.Errorf("registry request attempt deadline: %w", attemptCtx.Err())
		}
		return nil, err
	}
	resp.Body = newRegistryDeadlineBody(resp.Body, idleTimeout, cancel)
	return resp, nil
}

func (r *Registry) doRegistryRequest(ctx context.Context, client *http.Client, req *http.Request, auth *RegistryAuth, repo string) (*http.Response, error) {
	resp, err := r.doHTTPAttempt(client, req)
	if err != nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	if challenge == "" || auth == nil || auth.Username == "" {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	scheme, params := parseAuthChallenge(challenge)
	retry := req.Clone(ctx)
	retry.Header = req.Header.Clone()
	retry.Header.Del("Authorization")
	switch strings.ToLower(scheme) {
	case "bearer":
		token, err := r.getBearerTokenFromChallenge(ctx, client, params, repo, auth)
		if err != nil {
			return nil, err
		}
		retry.Header.Set("Authorization", "Bearer "+token)
	case "basic":
		retry.SetBasicAuth(auth.Username, auth.Password)
	default:
		retry.SetBasicAuth(auth.Username, auth.Password)
	}
	return r.doHTTPAttempt(client, retry)
}

func parseAuthChallenge(challenge string) (string, map[string]string) {
	challenge = strings.TrimSpace(challenge)
	if challenge == "" {
		return "", nil
	}
	scheme := challenge
	rest := ""
	if i := strings.IndexAny(challenge, " \t"); i >= 0 {
		scheme = challenge[:i]
		rest = strings.TrimSpace(challenge[i+1:])
	}
	params := map[string]string{}
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " ,")
		if rest == "" {
			break
		}
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimSpace(rest[eq+1:])
		val := ""
		if strings.HasPrefix(rest, `"`) {
			unquoted, err := strconv.Unquote(rest[:quotedPrefixLen(rest)])
			if err == nil {
				val = unquoted
			}
			rest = rest[quotedPrefixLen(rest):]
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				val = strings.TrimSpace(rest)
				rest = ""
			} else {
				val = strings.TrimSpace(rest[:end])
				rest = rest[end+1:]
			}
		}
		params[key] = val
	}
	return scheme, params
}

func quotedPrefixLen(s string) int {
	escaped := false
	for i := 1; i < len(s); i++ {
		switch {
		case escaped:
			escaped = false
		case s[i] == '\\':
			escaped = true
		case s[i] == '"':
			return i + 1
		}
	}
	return len(s)
}

func (r *Registry) getBearerTokenFromChallenge(ctx context.Context, client *http.Client, params map[string]string, repo string, auth *RegistryAuth) (string, error) {
	realm := params["realm"]
	if realm == "" {
		return "", fmt.Errorf("bearer auth challenge missing realm")
	}
	u, err := url.Parse(realm)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if service := params["service"]; service != "" && q.Get("service") == "" {
		q.Set("service", service)
	}
	if scope := params["scope"]; scope != "" && q.Get("scope") == "" {
		q.Set("scope", scope)
	} else if q.Get("scope") == "" {
		q.Set("scope", "repository:"+repo+":pull")
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(auth.Username, auth.Password)
	resp, err := r.doHTTPAttempt(client, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := readLimitedBody(resp.Body, maxRegistryErrorBodyBytes)
		return "", fmt.Errorf("auth HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	}
	var tokenResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	body, err := readLimitedBody(resp.Body, maxRegistryAuthBodyBytes)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", err
	}
	if tokenResp.Token != "" {
		return tokenResp.Token, nil
	}
	if tokenResp.AccessToken != "" {
		return tokenResp.AccessToken, nil
	}
	return "", fmt.Errorf("auth response missing token")
}

func mirrorHostKey(host string) string {
	u, err := url.Parse(host)
	if err != nil || u.Host == "" {
		return normalizeRegistryHost(host)
	}
	return normalizeRegistryHost(u.Host)
}

// getAuthTokenWithClientAuth 获取认证 token
func (r *Registry) getAuthTokenWithClientAuth(ctx context.Context, client *http.Client, authURLTemplate, name string, auth *RegistryAuth) (string, error) {
	authURL := fmt.Sprintf(authURLTemplate, name)

	req, err := http.NewRequestWithContext(ctx, "GET", authURL, nil)
	if err != nil {
		return "", err
	}
	if auth != nil && auth.Username != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}

	resp, err := r.doHTTPAttempt(client, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := readLimitedBody(resp.Body, maxRegistryErrorBodyBytes)
		return "", fmt.Errorf("auth HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	}

	var tokenResp struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	body, err := readLimitedBody(resp.Body, maxRegistryAuthBodyBytes)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", err
	}

	if tokenResp.Token != "" {
		return tokenResp.Token, nil
	}
	return tokenResp.AccessToken, nil
}

// fetchManifestWithClientAuth 获取镜像 manifest（自动处理 manifest list）
func (r *Registry) fetchManifestWithClientAuth(ctx context.Context, client *http.Client, host, name, tag, token string, auth *RegistryAuth) (*oci.Manifest, error) {
	url := fmt.Sprintf("%s/v2/%s/manifests/%s", host, name, tag)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	authorizeRegistryRequest(req, token, auth)
	// 接受所有 manifest 格式
	req.Header.Set("Accept", strings.Join([]string{
		"application/vnd.docker.distribution.manifest.v2+json",
		"application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json",
		"application/vnd.oci.image.index.v1+json",
	}, ", "))

	resp, err := r.doRegistryRequest(ctx, client, req, auth, name)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := readLimitedBody(resp.Body, maxRegistryErrorBodyBytes)
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body[:min(len(body), 200)]))
	}

	body, err := readLimitedBody(resp.Body, maxRegistryManifestBytes)
	if err != nil {
		return nil, err
	}

	contentType := resp.Header.Get("Content-Type")

	// 如果是 manifest list / image index，需要选择对应架构的 manifest
	if strings.Contains(contentType, "manifest.list") || strings.Contains(contentType, "image.index") {
		return r.resolveManifestListWithClientAuth(ctx, client, host, name, token, auth, body)
	}

	// 直接是单个 manifest
	var manifest oci.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, fmt.Errorf("unmarshal manifest: %w", err)
	}
	if err := validateRegistryManifest(&manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}

	return &manifest, nil
}

// resolveManifestListWithClientAuth 从 manifest list 中选择当前架构的 manifest
func (r *Registry) resolveManifestListWithClientAuth(ctx context.Context, client *http.Client, host, name, token string, auth *RegistryAuth, listBody []byte) (*oci.Manifest, error) {
	var index oci.Index
	if err := json.Unmarshal(listBody, &index); err != nil {
		// 尝试 Docker manifest list 格式
		var dockerList struct {
			Manifests []struct {
				Digest   oci.Digest `json:"digest"`
				Size     int64      `json:"size"`
				Platform struct {
					Architecture string `json:"architecture"`
					OS           string `json:"os"`
				} `json:"platform"`
			} `json:"manifests"`
		}
		if err2 := json.Unmarshal(listBody, &dockerList); err2 != nil {
			return nil, fmt.Errorf("unmarshal manifest list: %w", err)
		}
		if len(dockerList.Manifests) > maxRegistryDescriptors {
			return nil, fmt.Errorf("manifest list has %d entries, limit is %d", len(dockerList.Manifests), maxRegistryDescriptors)
		}
		for i, manifest := range dockerList.Manifests {
			desc := oci.Descriptor{Digest: manifest.Digest, Size: manifest.Size}
			if err := validateRegistryDescriptor(fmt.Sprintf("manifest descriptor %d", i+1), desc, maxRegistryManifestBytes); err != nil {
				return nil, fmt.Errorf("invalid manifest list: %w", err)
			}
		}

		platform := r.preferredPlatform()
		for _, m := range dockerList.Manifests {
			if strings.EqualFold(m.Platform.OS, platform.OS) && strings.EqualFold(m.Platform.Architecture, platform.Arch) {
				return r.fetchManifestByDigestWithClientAuth(ctx, client, host, name, m.Digest, token, auth)
			}
		}
		if r.platform == "" && !paths.GuestArchExplicit() && platform.Arch != "amd64" {
			for _, m := range dockerList.Manifests {
				if strings.EqualFold(m.Platform.OS, "linux") && strings.EqualFold(m.Platform.Architecture, "amd64") {
					return r.fetchManifestByDigestWithClientAuth(ctx, client, host, name, m.Digest, token, auth)
				}
			}
		}
		return nil, fmt.Errorf("no matching manifest for %s/%s", platform.OS, platform.Arch)
	}
	if err := validateRegistryIndex(&index); err != nil {
		return nil, fmt.Errorf("invalid OCI index: %w", err)
	}

	// OCI index 格式
	platform := r.preferredPlatform()
	for _, m := range index.Manifests {
		if m.Platform != nil && strings.EqualFold(m.Platform.OS, platform.OS) && strings.EqualFold(m.Platform.Architecture, platform.Arch) {
			return r.fetchManifestByDigestWithClientAuth(ctx, client, host, name, m.Digest, token, auth)
		}
	}
	if r.platform == "" && !paths.GuestArchExplicit() && platform.Arch != "amd64" {
		for _, m := range index.Manifests {
			if m.Platform != nil && strings.EqualFold(m.Platform.OS, "linux") && strings.EqualFold(m.Platform.Architecture, "amd64") {
				return r.fetchManifestByDigestWithClientAuth(ctx, client, host, name, m.Digest, token, auth)
			}
		}
	}

	return nil, fmt.Errorf("no matching manifest for %s/%s", platform.OS, platform.Arch)
}

func (r *Registry) preferredPlatform() loadPlatform {
	if p, explicit, err := parseLoadPlatform(r.platform); err == nil && explicit {
		return p
	}
	arch, err := paths.ResolveGuestArch()
	if err != nil {
		return loadPlatform{OS: "linux"}
	}
	return loadPlatform{OS: "linux", Arch: arch}
}

// fetchManifestByDigestWithClientAuth 通过 digest 获取具体的 manifest
func (r *Registry) fetchManifestByDigestWithClientAuth(ctx context.Context, client *http.Client, host, name string, dgst oci.Digest, token string, auth *RegistryAuth) (*oci.Manifest, error) {
	if err := dgst.Validate(); err != nil {
		return nil, fmt.Errorf("manifest digest: %w", err)
	}
	url := fmt.Sprintf("%s/v2/%s/manifests/%s", host, name, dgst)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	authorizeRegistryRequest(req, token, auth)
	req.Header.Set("Accept", "application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json")

	resp, err := r.doRegistryRequest(ctx, client, req, auth, name)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := readLimitedBody(resp.Body, maxRegistryErrorBodyBytes)
		return nil, fmt.Errorf("HTTP %d fetching manifest %s: %s", resp.StatusCode, dgst, string(body[:min(len(body), 200)]))
	}

	body, err := readLimitedBody(resp.Body, maxRegistryManifestBytes)
	if err != nil {
		return nil, err
	}

	var manifest oci.Manifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		return nil, fmt.Errorf("unmarshal manifest: %w", err)
	}
	if err := validateRegistryManifest(&manifest); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}

	return &manifest, nil
}

// pullMock 模拟镜像拉取（用于测试）
func (r *Registry) pullMock(ctx context.Context, name, tag string, store *Store) (*oci.Manifest, error) {
	configData := []byte(`{"architecture":"amd64","os":"linux","created":"2024-01-01T00:00:00Z","config":{"Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"Cmd":["/bin/sh"]}}`)
	configDigest := oci.FromBytes(configData)

	layer1Data := []byte("layer 1 data for testing")
	layer1Digest := oci.FromBytes(layer1Data)

	manifest := &oci.Manifest{
		Config: oci.Descriptor{
			MediaType: "application/vnd.oci.image.config.v1+json",
			Digest:    configDigest,
			Size:      int64(len(configData)),
		},
		Layers: []oci.Descriptor{
			{
				MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
				Digest:    layer1Digest,
				Size:      int64(len(layer1Data)),
			},
		},
	}
	if store != nil {
		if err := store.SaveBlob(ctx, configDigest, configData); err != nil {
			return nil, err
		}
		if err := store.SaveBlob(ctx, layer1Digest, layer1Data); err != nil {
			return nil, err
		}
	}
	return manifest, nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

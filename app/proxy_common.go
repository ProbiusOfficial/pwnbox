package main

// 出站代理按「设置模式 → 环境变量/系统代理 → 本地常见端口」解析。
//
// 代理选择不缓存成功结果：设置保存后，已有 client 的下一次请求也会重新读取设置。
// 自动模式只为连接失败的候选记录一次跳过标记，下一次解析仍会重新探测，避免失效的
// 系统代理或本地端口在整个进程生命周期内粘住。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	proxyModeAuto   = "auto"
	proxyModeDirect = "direct"
	proxyModeManual = "manual"

	proxySchemeHTTP   = "http"
	proxySchemeSOCKS5 = "socks5"

	proxyProbeTimeout = 120 * time.Millisecond
)

// proxySelection 是一次请求实际使用的代理。auto 标记只用于失败反馈。
type proxySelection struct {
	addr string
	auto bool
}

type proxySelectionContextKey struct{}

type proxyFailure struct {
	skipNext bool
}

var proxyFailures = struct {
	sync.Mutex
	items map[string]proxyFailure
}{items: make(map[string]proxyFailure)}

// proxyConfigGeneration 只表示配置版本，不包含代理地址或密码，可安全进入缓存 key。
var proxyConfigGeneration atomic.Uint64

func currentProxyGeneration() uint64 {
	return proxyConfigGeneration.Load()
}

func advanceProxyGeneration() uint64 {
	return proxyConfigGeneration.Add(1)
}

func normalizeProxyMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case proxyModeDirect, "none", "off", "no_proxy", "no-proxy":
		return proxyModeDirect
	case proxyModeManual, "custom", "use":
		return proxyModeManual
	default:
		return proxyModeAuto
	}
}

func normalizeProxyScheme(scheme string) string {
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case proxySchemeSOCKS5, "socks5h":
		return proxySchemeSOCKS5
	case proxySchemeHTTP, "https":
		// HTTPS_PROXY describes an HTTP CONNECT proxy in the system settings.
		// Manual mode exposes the two protocols promised by the UI.
		return proxySchemeHTTP
	default:
		return ""
	}
}

func configuredProxyScheme(s appSettings) string {
	if scheme := normalizeProxyScheme(s.ProxyScheme); scheme != "" {
		return scheme
	}
	return normalizeProxyScheme(s.ProxyType)
}

func configuredProxyUsername(s appSettings) string {
	if s.ProxyUsername != "" {
		return s.ProxyUsername
	}
	return s.ProxyUser
}

// manualProxyURL 用结构化字段构造 URL。不要用字符串拼接用户名密码：@、:、/
// 等字符必须由 net/url 正确转义。
func manualProxyURL(s appSettings) (*url.URL, error) {
	scheme := configuredProxyScheme(s)
	if scheme == "" {
		return nil, errors.New("代理类型必须是 HTTP 或 SOCKS5")
	}
	host, err := normalizeManualProxyHost(s.ProxyHost)
	if err != nil {
		return nil, err
	}
	portText := strings.TrimSpace(s.ProxyPort)
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("代理端口不合法：%s", portText)
	}

	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(host, strconv.Itoa(port)),
	}
	username := configuredProxyUsername(s)
	if username != "" || s.ProxyPassword != "" {
		u.User = url.UserPassword(username, s.ProxyPassword)
	}
	return u, nil
}

func manualProxyAddress(s appSettings) (string, error) {
	u, err := manualProxyURL(s)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func normalizeManualProxyHost(raw string) (string, error) {
	host := strings.TrimSpace(raw)
	if host == "" {
		return "", errors.New("代理主机不能为空")
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if len(host) < 2 || !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return "", fmt.Errorf("代理主机格式不合法：%s", host)
		}
		host = host[1 : len(host)-1]
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@?#\\") {
		return "", fmt.Errorf("代理主机格式不合法：%s", host)
	}
	// 字段中只允许主机名或 IP；带冒号的值必须是 IPv6（可带 zone）。
	if strings.Contains(host, ":") {
		ipPart := host
		if i := strings.LastIndexByte(ipPart, '%'); i >= 0 {
			if i == 0 || i == len(ipPart)-1 {
				return "", fmt.Errorf("代理主机格式不合法：%s", host)
			}
			ipPart = ipPart[:i]
		}
		if net.ParseIP(ipPart) == nil {
			return "", fmt.Errorf("代理主机格式不合法：%s", host)
		}
	}
	return host, nil
}

// normalizeProxyAddress 把环境变量或系统设置中的地址变成合法 URL。
func normalizeProxyAddress(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = proxySchemeHTTP + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != proxySchemeHTTP && scheme != "https" && scheme != proxySchemeSOCKS5 {
		return "", false
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if !validProxyURLPort(u) {
		return "", false
	}
	u.Scheme = scheme
	return u.String(), true
}

func validProxyURLPort(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := u.Host
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return false
		}
		rest := host[end+1:]
		if rest == "" {
			return true
		}
		if !strings.HasPrefix(rest, ":") {
			return false
		}
		return validProxyPort(rest[1:])
	}
	if strings.Count(host, ":") > 1 {
		// IPv6 literals must be bracketed in a URL.
		return false
	}
	if i := strings.LastIndexByte(host, ':'); i >= 0 {
		return validProxyPort(host[i+1:])
	}
	return true
}

func validProxyPort(port string) bool {
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func autoEnvProxyCandidates() ([]proxyCandidate, bool) {
	out := make([]proxyCandidate, 0, 4)
	seen := make(map[string]bool)
	for _, key := range []string{
		"PWNBOX_PROXY",
		"HTTPS_PROXY", "https_proxy",
		"HTTP_PROXY", "http_proxy",
		"ALL_PROXY", "all_proxy",
	} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		if strings.EqualFold(raw, "direct") || strings.EqualFold(raw, "none") {
			return []proxyCandidate{{direct: true}}, true
		}
		addr, ok := normalizeProxyAddress(raw)
		if !ok || seen[addr] {
			continue
		}
		seen[addr] = true
		out = append(out, proxyCandidate{addr: addr})
	}
	return out, false
}

type proxyCandidate struct {
	addr   string
	direct bool
}

func systemProxyCandidate() []proxyCandidate {
	raw := strings.TrimSpace(readSystemProxy())
	if raw == "" {
		return nil
	}
	if strings.EqualFold(raw, "direct") || strings.EqualFold(raw, "none") {
		return []proxyCandidate{{direct: true}}
	}
	addr, ok := normalizeProxyAddress(raw)
	if !ok {
		return nil
	}
	return []proxyCandidate{{addr: addr}}
}

var localProxyCandidates = []struct {
	port   string
	scheme string
}{
	{port: "7890", scheme: proxySchemeHTTP},
	{port: "7891", scheme: proxySchemeSOCKS5},
	{port: "10809", scheme: proxySchemeHTTP},
	{port: "10808", scheme: proxySchemeSOCKS5},
	{port: "1080", scheme: proxySchemeSOCKS5},
	{port: "8888", scheme: proxySchemeHTTP},
}

func localProxyCandidatesNow() []proxyCandidate {
	type result struct {
		index int
		addr  string
		open  bool
	}
	results := make(chan result, len(localProxyCandidates))
	var wg sync.WaitGroup
	for i, candidate := range localProxyCandidates {
		wg.Add(1)
		go func(index int, port, scheme string) {
			defer wg.Done()
			addr := scheme + "://127.0.0.1:" + port
			results <- result{index: index, addr: addr, open: portOpen("127.0.0.1:" + port)}
		}(i, candidate.port, candidate.scheme)
	}
	wg.Wait()
	close(results)

	ordered := make([]string, len(localProxyCandidates))
	for result := range results {
		if result.open {
			ordered[result.index] = result.addr
		}
	}
	out := make([]proxyCandidate, 0, len(ordered))
	for _, addr := range ordered {
		if addr != "" {
			out = append(out, proxyCandidate{addr: addr})
		}
	}
	return out
}

func autoProxyCandidates(includeLocal bool) []proxyCandidate {
	env, explicitDirect := autoEnvProxyCandidates()
	if explicitDirect {
		return env
	}
	out := append([]proxyCandidate{}, env...)
	seen := make(map[string]bool, len(out)+2)
	for _, candidate := range out {
		if candidate.addr != "" {
			seen[candidate.addr] = true
		}
	}
	for _, candidate := range systemProxyCandidate() {
		if candidate.direct {
			return []proxyCandidate{candidate}
		}
		if !seen[candidate.addr] {
			seen[candidate.addr] = true
			out = append(out, candidate)
		}
	}
	if includeLocal {
		for _, candidate := range localProxyCandidatesNow() {
			if !seen[candidate.addr] {
				seen[candidate.addr] = true
				out = append(out, candidate)
			}
		}
	}
	return out
}

// detectProxy 返回当前探测到的第一个自动代理，不消费失败标记。
func detectProxy() string {
	for _, candidate := range autoProxyCandidates(true) {
		if candidate.direct {
			return ""
		}
		return candidate.addr
	}
	return ""
}

func proxyCandidateAllowed(addr string, skipped map[string]bool) bool {
	if addr == "" || skipped[addr] {
		return false
	}
	proxyFailures.Lock()
	defer proxyFailures.Unlock()
	failure, ok := proxyFailures.items[addr]
	if !ok {
		return true
	}
	if failure.skipNext {
		failure.skipNext = false
		proxyFailures.items[addr] = failure
		skipped[addr] = true
		return false
	}
	delete(proxyFailures.items, addr)
	return true
}

func resolveAutoProxy() string {
	base := autoProxyCandidates(false)
	for _, candidate := range base {
		if candidate.direct {
			return ""
		}
	}
	skipped := make(map[string]bool)
	for _, candidate := range base {
		if proxyCandidateAllowed(candidate.addr, skipped) {
			return candidate.addr
		}
	}
	// 只有环境/系统候选都不可用时才探测本地端口；失败候选在同一轮中
	// 通过 skipped 去重，避免它既被环境命中又被本地探测重新选回。
	for _, candidate := range localProxyCandidatesNow() {
		if proxyCandidateAllowed(candidate.addr, skipped) {
			return candidate.addr
		}
	}
	return ""
}

func markProxyFailure(addr string) {
	if strings.TrimSpace(addr) == "" {
		return
	}
	proxyFailures.Lock()
	proxyFailures.items[addr] = proxyFailure{skipNext: true}
	proxyFailures.Unlock()
}

func markProxySuccess(addr string) {
	if strings.TrimSpace(addr) == "" {
		return
	}
	proxyFailures.Lock()
	delete(proxyFailures.items, addr)
	proxyFailures.Unlock()
}

// resetProxyCache 保留给旧调用方和测试使用；现在只清理线程安全的失败状态，
// 不再重置一次性的全局解析器，也不存在解析状态与地址之间的竞态。
func resetProxyCache() {
	proxyFailures.Lock()
	proxyFailures.items = make(map[string]proxyFailure)
	proxyFailures.Unlock()
}

// resolveProxy 返回代理地址，空字符串表示直连。
func resolveProxy() string {
	selection := resolveProxySelection()
	return selection.addr
}

func resolveProxySelection() proxySelection {
	settings := loadSettings()
	switch normalizeProxyMode(settings.ProxyMode) {
	case proxyModeDirect:
		// 这一分支必须先于任何环境变量读取，确保 direct 压过坏掉的
		// HTTP_PROXY/HTTPS_PROXY/PWNBOX_PROXY。
		return proxySelection{}
	case proxyModeManual:
		if addr, err := manualProxyAddress(settings); err == nil {
			return proxySelection{addr: addr}
		}
		return proxySelection{}
	default:
		return proxySelection{addr: resolveAutoProxy(), auto: true}
	}
}

// proxyFunc 给 http.Transport 用；返回 nil 表示直连。若请求来自
// proxyRoundTripper，使用它在 RoundTrip 开始时就确定的候选，避免 Proxy 函数
// 与失败统计各解析一次。
func proxyFunc() func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		selection, ok := proxySelectionFromRequest(req)
		if !ok {
			selection = resolveProxySelection()
		}
		if selection.addr == "" {
			return nil, nil
		}
		u, err := url.Parse(selection.addr)
		if err != nil || u.Host == "" {
			return nil, nil
		}
		return u, nil
	}
}

func proxySelectionFromRequest(req *http.Request) (proxySelection, bool) {
	if req == nil {
		return proxySelection{}, false
	}
	selection, ok := req.Context().Value(proxySelectionContextKey{}).(proxySelection)
	return selection, ok
}

// proxyRoundTripper 在请求级别记录自动代理的连接结果。Transport 本身只负责
//
//	dial/CONNECT；在这里才能捕获完整的 proxyconnect 错误。
type proxyRoundTripper struct {
	transport *http.Transport
}

func (t *proxyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	selection := resolveProxySelection()
	ctx := context.WithValue(req.Context(), proxySelectionContextKey{}, selection)
	resp, err := t.transport.RoundTrip(req.WithContext(ctx))
	if selection.auto && selection.addr != "" {
		if err != nil {
			markProxyFailure(selection.addr)
		} else {
			markProxySuccess(selection.addr)
		}
	}
	return resp, err
}

func (t *proxyRoundTripper) CloseIdleConnections() {
	if t != nil && t.transport != nil {
		t.transport.CloseIdleConnections()
	}
}

func checkDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("下载重定向次数过多")
	}
	if len(via) > 0 && via[0].URL != nil && via[0].URL.Scheme == "https" && req.URL != nil && req.URL.Scheme != "https" {
		return errors.New("下载被重定向到明文 HTTP，已拒绝")
	}
	return nil
}

func newHTTPClientWithTransport(tr *http.Transport, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     &proxyRoundTripper{transport: tr},
		CheckRedirect: checkDownloadRedirect,
	}
}

// newTransport 在默认 Transport 上挂动态代理，保留连接池与超时等默认行为。
func newTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	tr := base.Clone()
	tr.Proxy = proxyFunc()
	return tr
}

func portOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, proxyProbeTimeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// redactProxyURL 只用于界面和日志；真正的 Transport 仍使用带密码的 URL。
func redactProxyURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<proxy>"
	}
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	return u.String()
}

func redactProxyText(text string) string {
	settings := loadSettings()
	secrets := []string{settings.ProxyPassword}
	if settings.ProxyPassword != "" {
		secrets = append(secrets, url.QueryEscape(settings.ProxyPassword), url.PathEscape(settings.ProxyPassword))
	}
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	if addr, err := manualProxyAddress(settings); err == nil && addr != "" {
		text = strings.ReplaceAll(text, addr, redactProxyURL(addr))
	}
	return text
}

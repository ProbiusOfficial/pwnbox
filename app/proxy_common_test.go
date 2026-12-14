package main

import (
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func isolateProxySettings(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg-config"))
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	for _, key := range []string{
		"PWNBOX_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy",
		"ALL_PROXY", "all_proxy",
	} {
		t.Setenv(key, "")
	}
	portable := portableSettingsPath()
	user := userSettingsPath()
	_ = os.Remove(portable)
	if user != "" {
		_ = os.Remove(user)
	}
	resetProxyCache()
	t.Cleanup(func() {
		_ = os.Remove(portable)
		if user != "" {
			_ = os.Remove(user)
		}
		resetProxyCache()
	})
}

func TestManualProxyURLUsesStructuredCredentials(t *testing.T) {
	settings := appSettings{
		ProxyMode:     proxyModeManual,
		ProxyScheme:   proxySchemeSOCKS5,
		ProxyHost:     "::1",
		ProxyPort:     "1080",
		ProxyUsername: "alice:name",
		ProxyPassword: "p@ss:/?",
	}
	u, err := manualProxyURL(settings)
	if err != nil {
		t.Fatalf("manualProxyURL: %v", err)
	}
	if u.Scheme != proxySchemeSOCKS5 || u.Host != "[::1]:1080" {
		t.Fatalf("URL = %q, host/scheme 不正确", u.String())
	}
	if got := u.User.Username(); got != settings.ProxyUsername {
		t.Fatalf("username = %q, want %q", got, settings.ProxyUsername)
	}
	if got, ok := u.User.Password(); !ok || got != settings.ProxyPassword {
		t.Fatalf("password = %q, %v, want %q", got, ok, settings.ProxyPassword)
	}
	if strings.Contains(u.String(), "p@ss:/?") {
		t.Fatalf("密码没有被 URL 转义: %q", u.String())
	}
}

func TestProxyDirectOverridesBadEnvironment(t *testing.T) {
	isolateProxySettings(t)
	t.Setenv("PWNBOX_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:2")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:3")

	if err := (&App{}).SaveProxySettings(ProxySettingsView{Mode: proxyModeDirect}); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}
	if got := resolveProxy(); got != "" {
		t.Fatalf("direct 模式解析到代理 %q", got)
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct")
	}))
	defer target.Close()
	resp, err := newFetchClient().Get(target.URL)
	if err != nil {
		t.Fatalf("direct 请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "direct" {
		t.Fatalf("响应 = %q", body)
	}
}

func TestManualHTTPProxyAuth(t *testing.T) {
	isolateProxySettings(t)
	authCh := make(chan string, 1)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCh <- r.Header.Get("Proxy-Authorization")
		_, _ = io.WriteString(w, "through proxy")
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	username := "alice"
	password := "p@ss:/?"
	if err := (&App{}).SaveProxySettings(ProxySettingsView{
		Mode:     proxyModeManual,
		Scheme:   proxySchemeHTTP,
		Host:     proxyURL.Hostname(),
		Port:     proxyURL.Port(),
		Username: username,
		Password: password,
	}); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}

	resp, err := newFetchClient().Get("http://destination.invalid/resource")
	if err != nil {
		t.Fatalf("经 HTTP proxy 请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "through proxy" {
		t.Fatalf("响应 = %q", body)
	}
	select {
	case got := <-authCh:
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
		if got != want {
			t.Fatalf("Proxy-Authorization = %q, want %q", got, want)
		}
	default:
		t.Fatal("proxy 没有收到请求")
	}
}

func TestProxySaveTakesEffectOnExistingClient(t *testing.T) {
	isolateProxySettings(t)
	dead := unusedProxyURL(t)
	t.Setenv("PWNBOX_PROXY", dead)
	client := newFetchClient()
	if _, err := client.Get("http://destination.invalid/before"); err == nil {
		t.Fatal("坏代理请求应当失败")
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "after save")
	}))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	if err := (&App{}).SaveProxySettings(ProxySettingsView{
		Mode:   proxyModeManual,
		Scheme: proxySchemeHTTP,
		Host:   proxyURL.Hostname(),
		Port:   proxyURL.Port(),
	}); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}

	resp, err := client.Get("http://destination.invalid/after")
	if err != nil {
		t.Fatalf("保存后旧 client 未立即切换代理: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "after save" {
		t.Fatalf("响应 = %q", body)
	}
}

func TestAutoProxyReprobesAfterConnectFailure(t *testing.T) {
	isolateProxySettings(t)
	t.Setenv("PWNBOX_PROXY", unusedProxyURL(t))
	client := newFetchClient()
	if _, err := client.Get("http://destination.invalid/first"); err == nil {
		t.Fatal("失效系统/环境代理请求应当失败")
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "recovered")
	}))
	defer proxy.Close()
	t.Setenv("PWNBOX_PROXY", proxy.URL)

	resp, err := client.Get("http://destination.invalid/second")
	if err != nil {
		t.Fatalf("下一次请求没有重新探测可用代理: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "recovered" {
		t.Fatalf("响应 = %q", body)
	}
}

func TestProxyResolutionConcurrent(t *testing.T) {
	isolateProxySettings(t)
	t.Setenv("PWNBOX_PROXY", "http://127.0.0.1:1")
	req, err := http.NewRequest(http.MethodGet, "http://destination.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				selection := resolveProxySelection()
				if selection.addr != "" {
					markProxyFailure(selection.addr)
					markProxySuccess(selection.addr)
				}
				_, _ = proxyFunc()(req)
				resetProxyCache()
			}
		}()
	}
	wg.Wait()
}

func TestProxySettingsPersistAndUseRestrictivePermissions(t *testing.T) {
	isolateProxySettings(t)
	input := ProxySettingsView{
		Mode:     proxyModeManual,
		Scheme:   proxySchemeHTTP,
		Host:     "proxy.example",
		Port:     "8080",
		Username: "alice",
		Password: "secret",
	}
	if err := (&App{}).SaveProxySettings(input); err != nil {
		t.Fatalf("SaveProxySettings: %v", err)
	}
	loaded := loadSettings()
	if loaded.ProxyMode != proxyModeManual || loaded.ProxyHost != input.Host || loaded.ProxyPort != input.Port || loaded.ProxyPassword != input.Password {
		t.Fatalf("设置未持久化: %+v", loaded)
	}
	var path string
	for _, candidate := range settingsCandidates() {
		if _, err := os.Stat(candidate); err == nil {
			path = candidate
			break
		}
	}
	if path == "" {
		t.Fatal("找不到设置文件")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got&0o077 != 0 {
			t.Fatalf("设置文件权限过宽: %o", got)
		}
	}
}

func unusedProxyURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

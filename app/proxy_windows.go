//go:build windows

package main

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"
)

// 国内直连 GitHub 经常被打断（CONNECT reset / 超时），所以下载栈需要代理。
// 这里按「显式设置 → 系统代理 → 本地常见代理端口」逐级探测：
//   - PWNBOX_PROXY=http://127.0.0.1:7890   指定代理
//   - PWNBOX_PROXY=direct                  强制直连
//   - 未设置                              用系统代理；都没有就探本地端口
//
// 探测只在第一次下载时做一次，之后缓存。
var (
	proxyOnce sync.Once
	proxyAddr string // 空 = 不走代理
)

// resolveProxy 返回代理地址，空字符串表示直连。
func resolveProxy() string {
	proxyOnce.Do(func() { proxyAddr = detectProxy() })
	return proxyAddr
}

// resetProxyCache 让下一次下载重新探测（改过环境变量或代理后调用）。
func resetProxyCache() {
	proxyOnce = sync.Once{}
	proxyAddr = ""
}

func detectProxy() string {
	for _, key := range []string{"PWNBOX_PROXY", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			continue
		}
		if strings.EqualFold(v, "direct") || strings.EqualFold(v, "none") {
			return ""
		}
		if !strings.Contains(v, "://") {
			v = "http://" + v
		}
		return v
	}

	if v := readSystemProxy(); v != "" {
		return v
	}

	// 常见本地代理端口：Clash / v2rayN / SS / Fiddler
	for _, port := range []string{"7890", "7891", "10809", "10808", "1080", "8888"} {
		if portOpen("127.0.0.1:" + port) {
			return "http://127.0.0.1:" + port
		}
	}
	return ""
}

func portOpen(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 120*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// readSystemProxy 读 IE/WinINET 的代理设置（就是"设置 → 网络 → 代理"那个）。
func readSystemProxy() string {
	key, err := registry.OpenKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()

	enabled, _, err := key.GetIntegerValue("ProxyEnable")
	if err != nil || enabled == 0 {
		return ""
	}
	server, _, err := key.GetStringValue("ProxyServer")
	if err != nil || strings.TrimSpace(server) == "" {
		return ""
	}
	server = strings.TrimSpace(server)

	// 可能是 "127.0.0.1:7890"，也可能是按协议分开写的 "http=...;https=..."
	if strings.Contains(server, "=") {
		for _, part := range strings.Split(server, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(strings.ToLower(part), "https=") {
				return "http://" + strings.TrimSpace(part[len("https="):])
			}
		}
		return ""
	}
	if !strings.Contains(server, ":") {
		server += ":80"
	}
	return "http://" + server
}

// proxyFunc 给 http.Transport 用；返回 nil 表示直连。
func proxyFunc() func(*http.Request) (*url.URL, error) {
	addr := resolveProxy()
	if addr == "" {
		return nil
	}
	u, err := url.Parse(addr)
	if err != nil || u.Host == "" {
		return nil
	}
	return http.ProxyURL(u)
}

// newTransport 在默认 Transport 上挂代理，保留连接池与超时等默认行为。
func newTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	tr := base.Clone()
	tr.Proxy = proxyFunc()
	// GitHub 的 302 会跳到 objects.githubusercontent.com，交给 CheckRedirect 管
	return tr
}

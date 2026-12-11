package main

// 国内直连 GitHub 经常被打断（CONNECT reset / 超时），所以下载栈需要代理。
// 这里按「显式设置 → 系统代理 → 本地常见代理端口」逐级探测：
//   - PWNBOX_PROXY=http://127.0.0.1:7890   指定代理
//   - PWNBOX_PROXY=direct                  强制直连
//   - 未设置                              用系统代理；都没有就探本地端口
//
// 系统代理的读取方式各平台不同（Windows 注册表 / macOS scutil），其余逻辑共用。

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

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

//go:build windows

package main

import (
	"net"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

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
	if err != nil {
		return ""
	}
	return parseWindowsProxyServer(server)
}

// parseWindowsProxyServer 解析 WinINET ProxyServer 字符串：
//   - 全局："127.0.0.1:7890"、"proxy.corp:8080"、"[::1]:7890"
//   - 按协议："http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:1080"
//
// 按协议配置与 macOS 一致按 HTTPS → HTTP → SOCKS 的顺序选取；HTTP(S) 走 HTTP CONNECT，
// SOCKS 保留 socks5:// scheme（Go http.Transport 原生支持）。
func parseWindowsProxyServer(server string) string {
	server = strings.TrimSpace(server)
	if server == "" {
		return ""
	}
	if !strings.Contains(server, "=") {
		return normalizeProxyAddr(server, "http", "80")
	}

	entries := map[string]string{}
	for _, part := range strings.Split(server, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k != "" && v != "" {
			entries[k] = v
		}
	}
	for _, candidate := range []struct {
		key    string
		scheme string
		port   string
	}{
		{key: "https", scheme: "http", port: "80"},
		{key: "http", scheme: "http", port: "80"},
		{key: "socks", scheme: "socks5", port: "1080"},
	} {
		if raw, ok := entries[candidate.key]; ok {
			if proxy := normalizeProxyAddr(raw, candidate.scheme, candidate.port); proxy != "" {
				return proxy
			}
		}
	}
	return ""
}

// normalizeProxyAddr 把 host / host:port / [ipv6]:port / 带 scheme 的地址规整为合法代理 URL。
func normalizeProxyAddr(raw, defaultScheme, defaultPort string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		if u.Port() == "" {
			u.Host = net.JoinHostPort(u.Hostname(), defaultPort)
		}
		return u.String()
	}

	host, port, err := net.SplitHostPort(raw)
	if err == nil && host != "" && port != "" {
		if _, perr := strconv.Atoi(port); perr != nil {
			return ""
		}
		return defaultScheme + "://" + net.JoinHostPort(host, port)
	}
	// 裸主机名 / IPv4 / 裸 IPv6（未带端口）：补默认端口并用 JoinHostPort 处理 IPv6 方括号。
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = raw[1 : len(raw)-1]
	}
	if net.ParseIP(raw) == nil && strings.Contains(raw, ":") {
		return ""
	}
	return defaultScheme + "://" + net.JoinHostPort(raw, defaultPort)
}

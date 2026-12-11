//go:build darwin

package main

import (
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// readSystemProxy 读 macOS「系统设置 → 网络 → 代理」里生效的 HTTP(S) 代理。
//
// 用 scutil --proxy 而不是解析 plist：它已经把「按网络服务择优」这一步做完了，
// 和浏览器看到的是同一份结果。输出的字典形如：
//
//	HTTPEnable : 1
//	HTTPPort : 7890
//	HTTPProxy : 127.0.0.1
func readSystemProxy() string {
	scutil := "/usr/sbin/scutil"
	if _, err := os.Stat(scutil); err != nil {
		scutil = "scutil"
	}
	out, err := exec.Command(scutil, "--proxy").Output()
	if err != nil {
		return ""
	}
	return parseDarwinSystemProxy(out)
}

// parseDarwinSystemProxy 按 HTTPS → HTTP → SOCKS 的优先级取第一个可用的静态代理。
// PAC（ProxyAutoConfigEnable）需要 JS 引擎求值，Go 的 http.Transport 不支持，这里跳过，
// 交由 proxy_common.go 的环境变量与本地端口探测兜底。
func parseDarwinSystemProxy(out []byte) string {
	get := func(key string) string {
		for _, line := range strings.Split(string(out), "\n") {
			name, value, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(name) != key {
				continue
			}
			return strings.TrimSpace(value)
		}
		return ""
	}

	for _, candidate := range []struct {
		key    string
		scheme string
	}{
		{key: "HTTPS", scheme: "http"},
		{key: "HTTP", scheme: "http"},
		{key: "SOCKS", scheme: "socks5"},
	} {
		if get(candidate.key+"Enable") != "1" {
			continue
		}
		host := normalizeProxyHost(get(candidate.key + "Proxy"))
		port, ok := normalizeProxyPort(get(candidate.key + "Port"))
		if host == "" || !ok {
			continue
		}
		// 走 url.URL 构造而不是字符串拼接：IPv6 zone（fe80::1%en0）里的 %
		// 必须编码成 %25，否则 url.Parse 会报 invalid URL escape 并静默退回直连。
		return (&url.URL{
			Scheme: candidate.scheme,
			Host:   net.JoinHostPort(host, port),
		}).String()
	}
	return ""
}

func normalizeProxyHost(host string) string {
	bracketed := strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && len(host) >= 2
	if bracketed {
		host = host[1 : len(host)-1]
	}
	if host == "" || strings.ContainsAny(host, " \t\r\n/@?#\\") {
		return ""
	}
	if bracketed && !strings.Contains(host, ":") {
		return ""
	}
	if ip, _, ok := strings.Cut(host, "%"); ok {
		if ip == "" || net.ParseIP(ip) == nil {
			return ""
		}
	} else if strings.Contains(host, ":") && net.ParseIP(host) == nil {
		return ""
	}
	return host
}

func normalizeProxyPort(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(n), true
}

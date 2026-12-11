//go:build darwin

package main

import (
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
	out, err := exec.Command("scutil", "--proxy").Output()
	if err != nil {
		return ""
	}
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

	for _, scheme := range []string{"HTTPS", "HTTP", "SOCKS"} {
		if get(scheme+"Enable") != "1" {
			continue
		}
		host := get(scheme + "Proxy")
		port := get(scheme + "Port")
		if host == "" || port == "" {
			continue
		}
		if _, err := strconv.Atoi(port); err != nil {
			continue
		}
		return "http://" + host + ":" + port
	}
	return ""
}

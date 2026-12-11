//go:build windows

package main

import (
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

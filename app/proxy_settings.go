package main

import (
	"strings"
)

// ProxySettingsView 是设置页使用的网络代理模型。
// Password 只在 Wails 设置表单与后端之间传递，不会用于日志或状态文本。
type ProxySettingsView struct {
	Mode     string `json:"mode"`
	Scheme   string `json:"scheme"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Port     string `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`

	Effective      string `json:"effective"`
	EffectiveProxy string `json:"effectiveProxy"`
}

func proxySettingsViewFromSettings(s appSettings) ProxySettingsView {
	mode := normalizeProxyMode(s.ProxyMode)
	scheme := configuredProxyScheme(s)
	if scheme == "" {
		scheme = proxySchemeHTTP
	}
	username := configuredProxyUsername(s)
	view := ProxySettingsView{
		Mode:     mode,
		Scheme:   scheme,
		Type:     scheme,
		Host:     s.ProxyHost,
		Port:     s.ProxyPort,
		Username: username,
		Password: s.ProxyPassword,
	}
	view.Effective = effectiveProxyLabel(s)
	view.EffectiveProxy = view.Effective
	return view
}

func effectiveProxyLabel(s appSettings) string {
	switch normalizeProxyMode(s.ProxyMode) {
	case proxyModeDirect:
		return proxyModeDirect
	case proxyModeManual:
		if addr, err := manualProxyAddress(s); err == nil {
			return redactProxyURL(addr)
		}
		return "manual"
	default:
		if addr := resolveProxy(); addr != "" {
			return redactProxyURL(addr)
		}
		return proxyModeDirect
	}
}

// ProxySettings 读取当前网络代理设置。
func (a *App) ProxySettings() ProxySettingsView {
	return proxySettingsViewFromSettings(loadSettings())
}

// SaveProxySettings 校验并保存网络代理设置。保存后解析器不再使用旧的失败状态，
// 已有 HTTP client 的下一次请求会读取到新设置。
func (a *App) SaveProxySettings(in ProxySettingsView) error {
	mode := normalizeProxyMode(in.Mode)
	scheme := normalizeProxyScheme(in.Scheme)
	if scheme == "" {
		scheme = normalizeProxyScheme(in.Type)
	}
	if scheme == "" {
		scheme = proxySchemeHTTP
	}

	host := strings.TrimSpace(in.Host)
	port := strings.TrimSpace(in.Port)
	username := in.Username
	password := in.Password
	candidate := appSettings{
		ProxyMode:     mode,
		ProxyScheme:   scheme,
		ProxyType:     scheme,
		ProxyHost:     host,
		ProxyPort:     port,
		ProxyUsername: username,
		ProxyUser:     username,
		ProxyPassword: password,
	}
	if mode == proxyModeManual {
		if _, err := manualProxyURL(candidate); err != nil {
			return err
		}
	}

	if err := updateSettings(func(next *appSettings) error {
		next.ProxyMode = mode
		next.ProxyScheme = scheme
		next.ProxyType = scheme
		next.ProxyHost = host
		next.ProxyPort = port
		next.ProxyUsername = username
		next.ProxyUser = username
		next.ProxyPassword = password
		return nil
	}); err != nil {
		return err
	}
	advanceProxyGeneration()
	resetProxyCache()
	return nil
}

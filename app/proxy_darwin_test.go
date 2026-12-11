//go:build darwin

package main

import (
	"net/http"
	"net/url"
	"testing"
)

func TestParseDarwinSystemProxy(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want string
	}{
		{
			name: "https proxy uses HTTP CONNECT",
			out: `<dictionary> {
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
}`,
			want: "http://127.0.0.1:7890",
		},
		{
			name: "https preferred over http and socks",
			out: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 8080
  HTTPProxy : 127.0.0.1
  HTTPSEnable : 1
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : 127.0.0.1
}`,
			want: "http://127.0.0.1:7890",
		},
		{
			name: "http fallback when https disabled",
			out: `<dictionary> {
  HTTPSEnable : 0
  HTTPSPort : 7890
  HTTPSProxy : 127.0.0.1
  HTTPEnable : 1
  HTTPPort : 8080
  HTTPProxy : proxy.local
}`,
			want: "http://proxy.local:8080",
		},
		{
			name: "socks proxy keeps socks scheme",
			out: `<dictionary> {
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : ::1
}`,
			want: "socks5://[::1]:1080",
		},
		{
			name: "bracketed ipv6 is not double bracketed",
			out: `<dictionary> {
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : [::1]
}`,
			want: "socks5://[::1]:1080",
		},
		{
			name: "ipv6 zone is percent encoded",
			out: `<dictionary> {
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : fe80::1%en0
}`,
			want: "socks5://[fe80::1%25en0]:1080",
		},
		{
			name: "invalid https port falls through to socks",
			out: `<dictionary> {
  HTTPSEnable : 1
  HTTPSPort : 0
  HTTPSProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : 127.0.0.1
}`,
			want: "socks5://127.0.0.1:1080",
		},
		{
			name: "leading zeros in port normalized",
			out: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 07890
  HTTPProxy : 127.0.0.1
}`,
			want: "http://127.0.0.1:7890",
		},
		{
			name: "crlf line endings",
			out:  "<dictionary> {\r\n  HTTPEnable : 1\r\n  HTTPPort : 7890\r\n  HTTPProxy : 127.0.0.1\r\n}\r\n",
			want: "http://127.0.0.1:7890",
		},
		{
			name: "disabled proxy",
			out: `<dictionary> {
  HTTPEnable : 0
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1
}`,
			want: "",
		},
		{
			name: "pac only is skipped",
			out: `<dictionary> {
  ProxyAutoConfigEnable : 1
  ProxyAutoConfigURLString : http://127.0.0.1:7890/proxy.pac
  SOCKSEnable : 0
}`,
			want: "",
		},
		{
			name: "out of range and non numeric ports",
			out: `<dictionary> {
  HTTPSEnable : 1
  HTTPSPort : 70000
  HTTPSProxy : 127.0.0.1
  HTTPEnable : 1
  HTTPPort : -1
  HTTPProxy : 127.0.0.1
  SOCKSEnable : 1
  SOCKSPort : abc
  SOCKSProxy : 127.0.0.1
}`,
			want: "",
		},
		{
			name: "port zero",
			out: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 0
  HTTPProxy : 127.0.0.1
}`,
			want: "",
		},
		{
			name: "missing host",
			out: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 7890
}`,
			want: "",
		},
		{
			name: "host with url delimiter rejected",
			out: `<dictionary> {
  HTTPEnable : 1
  HTTPPort : 7890
  HTTPProxy : 127.0.0.1@evil.example
}`,
			want: "",
		},
		{
			name: "invalid ipv6 literal rejected",
			out: `<dictionary> {
  SOCKSEnable : 1
  SOCKSPort : 1080
  SOCKSProxy : [not-an-ip]
}`,
			want: "",
		},
		{
			name: "empty scutil output",
			out:  "",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseDarwinSystemProxy([]byte(tt.out))
			if got != tt.want {
				t.Fatalf("parseDarwinSystemProxy() = %q, want %q", got, tt.want)
			}
			if got == "" {
				return
			}
			u, err := url.Parse(got)
			if err != nil || u.Host == "" {
				t.Fatalf("解析结果 %q 不是合法代理 URL: %v", got, err)
			}
			req, err := http.NewRequest(http.MethodGet, "https://github.com/", nil)
			if err != nil {
				t.Fatal(err)
			}
			proxied, err := http.ProxyURL(u)(req)
			if err != nil || proxied == nil {
				t.Fatalf("http.ProxyURL 不接受 %q: %v", got, err)
			}
		})
	}
}

func TestReadSystemProxyReturnsValidURL(t *testing.T) {
	got := readSystemProxy()
	if got == "" {
		return
	}
	u, err := url.Parse(got)
	if err != nil || u.Host == "" {
		t.Fatalf("readSystemProxy() = %q, 不是合法 URL: %v", got, err)
	}
	if u.Scheme != "http" && u.Scheme != "socks5" {
		t.Fatalf("readSystemProxy() scheme = %q, 期望 http 或 socks5", u.Scheme)
	}
}

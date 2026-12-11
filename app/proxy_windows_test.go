//go:build windows

package main

import "testing"

func TestParseWindowsProxyServer(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "blank", in: "   ", want: ""},
		{name: "single host port", in: "127.0.0.1:7890", want: "http://127.0.0.1:7890"},
		{name: "single host default port", in: "proxy.corp", want: "http://proxy.corp:80"},
		{name: "single bracketed ipv6", in: "[::1]:7890", want: "http://[::1]:7890"},
		{name: "single bare ipv6", in: "::1", want: "http://[::1]:80"},
		{name: "per protocol https preferred", in: "http=127.0.0.1:8080;https=127.0.0.1:8443", want: "http://127.0.0.1:8443"},
		{name: "per protocol http fallback when https empty", in: "http=127.0.0.1:8080;https=", want: "http://127.0.0.1:8080"},
		{name: "per protocol http only", in: "http=127.0.0.1:8080", want: "http://127.0.0.1:8080"},
		{name: "per protocol socks keeps socks5 scheme", in: "socks=127.0.0.1:1080", want: "socks5://127.0.0.1:1080"},
		{name: "per protocol socks default port", in: "socks=::1", want: "socks5://[::1]:1080"},
		{name: "per protocol case insensitive keys", in: "HTTPS=proxy.corp:8443;HTTP=proxy.corp:8080", want: "http://proxy.corp:8443"},
		{name: "explicit scheme not double prefixed", in: "https=socks5://127.0.0.1:1080", want: "socks5://127.0.0.1:1080"},
		{name: "explicit http scheme with auth", in: "http://user:pass@127.0.0.1:8080", want: "http://user:pass@127.0.0.1:8080"},
		{name: "trailing semicolon", in: "http=127.0.0.1:7890;", want: "http://127.0.0.1:7890"},
		{name: "invalid port rejected", in: "http=127.0.0.1:notaport", want: ""},
		{name: "unknown protocol only", in: "ftp=127.0.0.1:2121", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWindowsProxyServer(tc.in); got != tc.want {
				t.Fatalf("parseWindowsProxyServer(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

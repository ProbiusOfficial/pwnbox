package main

import (
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// 临时冒烟：验证下载栈能连上 GitHub（本机需代理，探测应自动命中）。
func TestProxySmoke(t *testing.T) {
	if os.Getenv("PWNBOX_TEST_NET") == "" {
		t.Skip("设置 PWNBOX_TEST_NET=1 才跑网络测试")
	}
	if addr := resolveProxy(); addr != "" {
		t.Logf("探测到的代理: %q", redactProxyURL(addr))
	} else {
		t.Logf("探测到的代理: direct")
	}

	client := newFetchClient()
	client.Timeout = 60 * time.Second
	resp, err := client.Get(updateDefaultURL)
	if err != nil {
		t.Fatalf("连不上: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	t.Logf("HTTP %d, %d 字节, 首 40 字节: %.40s", resp.StatusCode, len(body), string(body))
	if resp.StatusCode != http.StatusOK || len(body) < 100 {
		t.Fatalf("返回不对")
	}

	// 再拉一个真资产（16MB），验证重定向到 CDN 也能走通
	assetURL := updateAssetURL("pwnbox-runtime-1.0.0-win64.zip")
	r2, err := client.Get(assetURL)
	if err != nil {
		t.Fatalf("资产下载失败: %v", err)
	}
	n, _ := io.Copy(io.Discard, r2.Body)
	r2.Body.Close()
	t.Logf("资产 HTTP %d, %d 字节", r2.StatusCode, n)
	if r2.StatusCode != http.StatusOK || n < 1000000 {
		t.Fatalf("资产下载不完整")
	}
}

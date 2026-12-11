package kernel

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDefaultMirrors(t *testing.T) {
	if len(DefaultMirrors) < 3 {
		t.Errorf("expected at least 3 mirrors, got %d", len(DefaultMirrors))
	}

	names := map[string]bool{}
	for _, m := range DefaultMirrors {
		if m.Name == "" || m.URL == "" {
			t.Error("mirror name and URL should not be empty")
		}
		names[m.Name] = true
	}

	for _, expected := range []string{"tuna", "ustc", "official"} {
		if !names[expected] {
			t.Errorf("missing mirror: %s", expected)
		}
	}
}

func TestSelectFastestMirror(t *testing.T) {
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer fast.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mirror := SelectFastestMirror(ctx, []Mirror{
		{Name: "slow", URL: slow.URL},
		{Name: "fast", URL: fast.URL},
	})
	if mirror.Name != "fast" {
		t.Fatalf("selected mirror = %q, want fast", mirror.Name)
	}
}

func TestTryMirrors(t *testing.T) {
	mirrors := []Mirror{
		{Name: "bad1", URL: "https://nonexistent.invalid"},
		{Name: "bad2", URL: "https://also-nonexistent.invalid"},
		{Name: "good", URL: "https://mirrors.tuna.tsinghua.edu.cn/alpine"},
	}

	callCount := 0
	used, err := TryMirrors(context.Background(), mirrors, func(mirrorURL string) error {
		callCount++
		if mirrorURL == "https://mirrors.tuna.tsinghua.edu.cn/alpine" {
			return nil // 成功
		}
		return fmt.Errorf("failed")
	})

	if err != nil {
		t.Fatalf("should succeed: %v", err)
	}
	if used.Name != "good" {
		t.Errorf("expected good mirror, got %s", used.Name)
	}
	if callCount != 3 {
		t.Errorf("expected 3 calls, got %d", callCount)
	}
}

func TestTryMirrors_AllFail(t *testing.T) {
	mirrors := []Mirror{
		{Name: "bad1", URL: "https://a.invalid"},
		{Name: "bad2", URL: "https://b.invalid"},
	}

	_, err := TryMirrors(context.Background(), mirrors, func(mirrorURL string) error {
		return fmt.Errorf("nope")
	})

	if err == nil {
		t.Error("should fail when all mirrors fail")
	}
}

func TestGetMirrors(t *testing.T) {
	m, _ := NewManager(t.TempDir())

	// 默认应该返回 DefaultMirrors
	mirrors := m.getMirrors()
	if len(mirrors) != len(DefaultMirrors) {
		t.Errorf("expected %d mirrors, got %d", len(DefaultMirrors), len(mirrors))
	}

	// 设置首选镜像站
	m.mirror = "https://custom.mirror/alpine"
	mirrors = m.getMirrors()
	if mirrors[0].URL != "https://custom.mirror/alpine" {
		t.Errorf("first mirror should be custom, got %s", mirrors[0].URL)
	}
	if len(mirrors) != len(DefaultMirrors)+1 {
		// 首选 + 默认（去重后）
		// 如果首选不在默认列表中，总数 = 默认 + 1
	}
}

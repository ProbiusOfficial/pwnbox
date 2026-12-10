package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 用真实发布清单验证状态判定：空目录下四个组件都该是 missing；
// 把文件按清单大小放好后应转为 ok。顺带验证 schema 3 能被解析。
func TestComponentsStatusAgainstRealManifest(t *testing.T) {
	raw, err := os.ReadFile("../dist/components/manifest.json")
	if err != nil {
		t.Skip("尚未生成发布清单")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifest.json") {
			_, _ = w.Write(raw)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("PWNBOX_UPDATE_URL", srv.URL+"/manifest.json")

	installRoot := t.TempDir()
	dataRoot := t.TempDir()
	restore := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	defer func() { componentRoots = restore }()

	a := &App{}
	got := a.ComponentsStatus()
	if len(got) != 4 {
		t.Fatalf("期望 4 个组件，实际 %d", len(got))
	}
	for _, c := range got {
		if c.State != "missing" {
			t.Errorf("%s 在空目录下应当是 missing，实际 %s", c.ID, c.State)
		}
	}
	if !got[0].Required || got[3].Required {
		t.Errorf("必需标记不对：runtime=%v image=%v", got[0].Required, got[3].Required)
	}

	// 放一个大小对得上的空文件，状态机应判为已就绪（它只查存在性与大小）
	var m ManifestV3
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Components[0].Files {
		p := safeJoin(installRoot, f.Path)
		if p == "" {
			t.Fatalf("路径非法：%s", f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, f.Size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	after := a.ComponentsStatus()
	if after[0].State != "ok" {
		t.Errorf("文件到位后 runtime 应当 ok，实际 %s（%s）", after[0].State, after[0].Detail)
	}
	if after[1].State != "missing" {
		t.Errorf("qemu 仍然缺失，不该变成 %s", after[1].State)
	}
}

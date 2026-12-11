package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// 用真实发布清单验证状态判定：空目录下四个组件都该是 missing；
// 把文件按清单大小放好后应转为 ok。顺带验证 schema 3 能被解析。
func TestComponentsStatusAgainstRealManifest(t *testing.T) {
	if goruntime.GOOS != "windows" || goruntime.GOARCH != "amd64" {
		t.Skip("当前发布清单仍是 Windows/amd64 文件清单")
	}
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

// 同版本、不同构建（字节数不同）不能被判成「未安装」。
// 这是真实事故：runtime 换机器/换 Go 版本重编后大小变了，组件页一直红，
// 首页却显示「已找到运行时」。判据必须是版本号，字节数只用来提示差异。
func TestComponentsStatusToleratesOtherBuild(t *testing.T) {
	official := []byte("official build of runtime")
	other := []byte("locally rebuilt runtime, different length")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Tier: 1, Required: true,
			Asset: "pwnbox-runtime-1.0.0-win64.zip", Size: 100,
			Kind: "zip", Target: "install",
			Files: []ManifestFile{{
				Path: runtimeFileName(),
				Size: int64(len(official)), Sha256: sumOf(official),
			}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	p := filepath.Join(installRoot, runtimeFileName())
	if err := os.WriteFile(p, other, 0o755); err != nil {
		t.Fatal(err)
	}
	// 已登记成同版本（用户从本地包导入过）
	if err := saveComponentRecord(componentRecord{
		ID: "runtime", Version: "1.0.0", Sha256: "x",
	}); err != nil {
		t.Fatal(err)
	}

	st := (&App{}).ComponentsStatus()
	if len(st) != 1 || st[0].State != "ok" {
		t.Fatalf("同版本不同构建应当 ok，实际 %+v", st)
	}
	if !strings.Contains(st[0].Detail, "不同") {
		t.Errorf("应当提示与官方包不同，实际：%q", st[0].Detail)
	}

	// 首页自检同理：能找到就可用，差异只作为说明
	if note := runtimeDiffNote(p); !strings.Contains(note, "不同") {
		t.Errorf("首页应给出构建差异说明，实际：%q", note)
	}
}

// 文件真的缺了才算未安装。
func TestComponentsStatusMissingWhenAbsent(t *testing.T) {
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Kind: "zip", Target: "install",
			Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Files:     []ManifestFile{{Path: runtimeFileName(), Size: 5, Sha256: sumOf([]byte("abcde"))}},
		}},
	}
	installRoot, _ := setupImportEnv(t, manifest)
	_ = installRoot

	st := (&App{}).ComponentsStatus()
	if len(st) != 1 || st[0].State != "missing" {
		t.Fatalf("文件不存在应当 missing，实际 %+v", st)
	}
	if !strings.Contains(st[0].Detail, runtimeFileName()) {
		t.Errorf("应当说明缺哪个文件，实际：%q", st[0].Detail)
	}
}

func TestComponentsStatusSelectsCurrentPlatformVariant(t *testing.T) {
	payload := []byte("current plugin")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{
			{ID: "plugin", Version: "wrong", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
				Kind: "zip", Target: "data", Files: []ManifestFile{{Path: "plugins/wrong", Size: 5, Sha256: sumOf([]byte("wrong"))}}},
			{ID: "plugin", Version: "current", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
				Kind: "zip", Target: "data", Files: []ManifestFile{{Path: "plugins/current", Size: int64(len(payload)), Sha256: sumOf(payload)}}},
		},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	if err := os.MkdirAll(filepath.Join(dataRoot, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "plugins", "current"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	st := (&App{}).ComponentsStatus()
	if len(st) != 1 || st[0].Version != "current" || st[0].State != "ok" {
		t.Fatalf("状态页应选择当前平台变体，实际 %+v", st)
	}
}

func TestComponentsStatusDoesNotAcceptWrongPlatformFiles(t *testing.T) {
	payload := []byte("wrong platform")
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1.0.0", Platforms: []string{differentComponentOS() + "-" + goruntime.GOARCH},
			Kind: "zip", Target: "data",
			Files: []ManifestFile{{Path: "plugins/plugin.bin", Size: int64(len(payload)), Sha256: sumOf(payload)}},
		}},
	}
	_, dataRoot := setupImportEnv(t, manifest)
	if err := os.MkdirAll(filepath.Join(dataRoot, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataRoot, "plugins", "plugin.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	st := (&App{}).ComponentsStatus()
	if len(st) != 1 || st[0].State != "missing" || !strings.Contains(st[0].Detail, "平台") {
		t.Fatalf("错误平台的同名文件不应判为就绪，实际 %+v", st)
	}
}

func TestComponentsStatusReportsLegacyWindowsOnUnix(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("仅验证 Unix 对旧 Windows 清单的提示")
	}
	manifest := &ManifestV3{
		Schema: 3,
		Components: []ManifestComponent{{
			ID: "runtime", Version: "1.0.0", Kind: "zip", Target: "install",
			Files: []ManifestFile{{Path: "runtime_windows_amd64.exe", Size: 5, Sha256: sumOf([]byte("abcde"))}},
		}},
	}
	setupImportEnv(t, manifest)
	st := (&App{}).ComponentsStatus()
	if len(st) != 1 || st[0].State != "missing" || !strings.Contains(st[0].Detail, "Windows/amd64") {
		t.Fatalf("Unix 应明确提示旧 Windows/amd64 变体，实际 %+v", st)
	}
}

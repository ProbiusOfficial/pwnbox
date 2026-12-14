package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func withManifestTestRoots(t *testing.T) (string, string) {
	t.Helper()
	installRoot, dataRoot := t.TempDir(), t.TempDir()
	oldRoots := componentRoots
	componentRoots = func() (string, string) { return installRoot, dataRoot }
	resetManifestMemoryCache()
	t.Cleanup(func() {
		resetManifestMemoryCache()
		componentRoots = oldRoots
	})
	return installRoot, dataRoot
}

func testOnlineManifest() ManifestV3 {
	return ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9",
			Asset:   appExeName(),
			Sha256:  sum([]byte("new")),
		},
		Components: []ManifestComponent{{
			ID:        "plugin",
			Version:   "1",
			Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind:      "file",
			Target:    "data",
			Files:     []ManifestFile{{Path: "plugin.bin", Size: 1, Sha256: sum([]byte("x"))}},
		}},
	}
}

func TestManifestSingleflightCountsOneRequest(t *testing.T) {
	_, _ = withManifestTestRoots(t)
	resetManifestRequestCount()
	t.Cleanup(resetManifestRequestCount)

	manifest := testOnlineManifest()
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var serverRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/manifest.json" {
			http.NotFound(w, r)
			return
		}
		serverRequests.Add(1)
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	t.Setenv("PWNBOX_UPDATE_URL", server.URL+"/manifest.json")
	t.Setenv("PWNBOX_OFFLINE", "")

	const callers = 12
	var wg sync.WaitGroup
	wg.Add(callers)
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			m, err := loadManifest()
			if err == nil && (m == nil || m.App.Version != manifest.App.Version) {
				err = os.ErrInvalid
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("loadManifest: %v", err)
		}
	}
	if got := serverRequests.Load(); got != 1 {
		t.Fatalf("并发 manifest 请求 = %d，期望 1", got)
	}
	if got := manifestRequestCount(); got != 1 {
		t.Fatalf("manifest 请求计数 = %d，期望 1", got)
	}
}

func TestCheckUpdateReusesManifestForComponentStatus(t *testing.T) {
	withManifestTestRoots(t)
	resetManifestRequestCount()
	t.Cleanup(resetManifestRequestCount)
	manifest := testOnlineManifest()
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(body)
	}))
	defer server.Close()
	t.Setenv("PWNBOX_UPDATE_URL", server.URL+"/manifest.json")
	t.Setenv("PWNBOX_OFFLINE", "")

	status := (&App{}).checkUpdateIn(t.TempDir())
	if !status.HasUpdate {
		t.Fatalf("测试 manifest 应显示应用更新：%+v", status)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("一次 CheckUpdate manifest 请求 = %d，期望 1", got)
	}
}

func TestApplyUpdateReusesCheckedManifest(t *testing.T) {
	if goruntime.GOOS == "darwin" {
		t.Skip("macOS schema 3 资产走手动归档更新")
	}
	installRoot, _ := withManifestTestRoots(t)
	resetManifestRequestCount()
	t.Cleanup(resetManifestRequestCount)
	oldPayload := []byte("old")
	newPayload := []byte("new")
	if err := os.WriteFile(filepath.Join(installRoot, appExeName()), oldPayload, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := ManifestV3{
		Schema: 3,
		App: ManifestApp{
			Version: "9.9.9", Asset: appExeName(), Size: int64(len(newPayload)), Sha256: sum(newPayload),
		},
		Components: []ManifestComponent{{
			ID: "plugin", Version: "1", Platforms: []string{goruntime.GOOS + "-" + goruntime.GOARCH},
			Kind: "file", Target: "data", Files: []ManifestFile{{Path: "plugin.bin", Size: 1, Sha256: sum([]byte("x"))}},
		}},
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var manifestRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			manifestRequests.Add(1)
			_, _ = w.Write(body)
		case "/" + appExeName():
			_, _ = w.Write(newPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("PWNBOX_UPDATE_URL", server.URL+"/manifest.json")
	t.Setenv("PWNBOX_OFFLINE", "")

	if err := (&App{}).applyUpdateTo(installRoot, false); err != nil {
		t.Fatalf("applyUpdateTo: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(installRoot, appExeName()))
	if err != nil || !bytes.Equal(got, newPayload) {
		t.Fatalf("更新结果 = %q, err=%v", got, err)
	}
	if got := manifestRequests.Load(); got != 1 {
		t.Fatalf("ApplyUpdate manifest 请求 = %d，期望 1", got)
	}
}

func TestManifestCacheWriteIsAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run", "manifest.json")
	first := []byte(`{"schema":3,"app":{"version":"1","asset":"pwnbox","sha256":"` + sum([]byte("x")) + `"}}`)
	second := []byte(`{"schema":3,"app":{"version":"2","asset":"pwnbox","sha256":"` + sum([]byte("y")) + `"}}`)
	if err := writeManifestCacheAtomic(path, first); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			if err := writeManifestCacheAtomic(path, second); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			raw, err := readFileConsistent(path)
			if err != nil {
				errs <- err
				return
			}
			var m ManifestV3
			if err := json.Unmarshal(raw, &m); err != nil {
				errs <- err
				return
			}
			if m.App.Version != "1" && m.App.Version != "2" {
				errs <- os.ErrInvalid
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("atomic cache: %v", err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".manifest-*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("atomic write 留下临时文件: %v (err=%v)", matches, err)
	}
}

func TestImageComponentRequiresCurrentImageRef(t *testing.T) {
	_, dataRoot := withManifestTestRoots(t)
	comp := &ManifestComponent{ID: "image", Kind: "file", Target: "data/incoming"}
	wrong := filepath.Join(dataRoot, "images", "manifests", "other", "image", "latest.json")
	if err := os.MkdirAll(filepath.Dir(wrong), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrong, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if present, _, _ := checkComponentFiles(comp); present {
		t.Fatal("其它 image ref 的 manifest 不应让当前 image 就绪")
	}

	current := filepath.Join(dataRoot, "images", "manifests", "pwnbox", "pwn", "ubuntu24.json")
	if err := os.MkdirAll(filepath.Dir(current), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if present, _, why := checkComponentFiles(comp); !present {
		t.Fatalf("当前 image ref 的 manifest 应就绪：%s", why)
	}

	if err := os.WriteFile(filepath.Join(dataRoot, "pwnbox-image"), []byte("other/image:next\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if present, _, _ := checkComponentFiles(comp); present {
		t.Fatal("切换当前 image ref 后，旧 ref manifest 不应继续就绪")
	}
	custom := filepath.Join(dataRoot, "images", "manifests", "other", "image", "next.json")
	if err := os.WriteFile(custom, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if present, _, why := checkComponentFiles(comp); !present {
		t.Fatalf("当前自定义 image ref 的 manifest 应就绪：%s", why)
	}
}

func TestReplaceExeRestoresInterruptedBackupAndCleansExactOld(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, appExeName())
	backup := target + ".old"
	other := filepath.Join(dir, "keep.old")
	if err := os.WriteFile(backup, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := restoreInterruptedUpdate(dir); err != nil {
		t.Fatalf("restoreInterruptedUpdate: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "old" {
		t.Fatalf("中断备份未恢复：%q err=%v", got, err)
	}
	removeOldBackups(dir)
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("精确 pwnbox 备份应清理，err=%v", err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "keep" {
		t.Fatalf("其它 .old 文件不应清理：%q err=%v", got, err)
	}
}

func TestReplaceExeContinuesFromInterruptedTransaction(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, appExeName())
	backup := target + ".old"
	next := filepath.Join(dir, "next")
	if err := os.WriteFile(backup, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceExe(target, next); err != nil {
		t.Fatalf("replaceExe: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "new" {
		t.Fatalf("中断事务未继续完成：%q err=%v", got, err)
	}
	if got, err := os.ReadFile(backup); err != nil || string(got) != "old" {
		t.Fatalf("旧版本备份丢失：%q err=%v", got, err)
	}
}

func BenchmarkFileSHASum(b *testing.B) {
	path := filepath.Join(b.TempDir(), "payload")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 1<<20), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := fileSHASum(path); err != nil {
			b.Fatal(err)
		}
	}
}

func TestFileSHASumAllocationBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(20, func() {
		if _, err := fileSHASum(path); err != nil {
			t.Fatal(err)
		}
	})
	if allocs > 32 {
		t.Fatalf("fileSHASum allocs/run = %.1f，缓冲池未生效或分配过多", allocs)
	}
}

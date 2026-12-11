package main

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// 一个 500MB 的镜像 tar 配十几个小文件的离线包很常见。
// 以前解压进度按「第几个文件」报，这种包在界面上就只有 5% 一动不动；
// 现在按已解压字节数报，这里用「一个大文件」把这条性质钉死。
func TestUnzipIntoReportsByteProgress(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "one-big-entry.zip")

	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("incoming/image.tar")
	if err != nil {
		t.Fatal(err)
	}
	// 全零，压缩比很高，但未压缩体积是真实的：进度必须跟着这个体积走。
	chunk := make([]byte, 4<<20)
	const rounds = 64 // 256MB
	for i := 0; i < rounds; i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	type ev struct {
		pct int
		msg string
	}
	var got []ev
	old := compEmit
	compEmit = func(_ context.Context, _ string, phase string, pct int, msg string) {
		if phase == "install" {
			got = append(got, ev{pct, msg})
		}
	}
	defer func() { compEmit = old }()

	app := &App{ctx: context.Background()}
	if err := app.unzipInto(zipPath, t.TempDir(), "image", 65, 25); err != nil {
		t.Fatalf("解压失败：%v", err)
	}

	if len(got) < 2 {
		t.Fatalf("只有一个文件却只报了 %d 次进度，还是按文件计数：%+v", len(got), got)
	}
	if got[0].pct != 65 {
		t.Fatalf("首帧应从 65%% 起，实际 %d", got[0].pct)
	}
	if last := got[len(got)-1]; last.pct != 90 {
		t.Fatalf("末帧应到 90%%，实际 %d", last.pct)
	}
	mid := 0
	for i, e := range got {
		if e.pct < 65 || e.pct > 90 {
			t.Fatalf("进度越界：%+v", e)
		}
		if i > 0 && e.pct < got[i-1].pct {
			t.Fatalf("进度回退：%+v", got)
		}
		if e.pct > 65 && e.pct < 90 {
			mid++
		}
	}
	if mid == 0 {
		t.Fatalf("中间没有字节级进度帧，界面仍会长时间钉在 65%%：%+v", got)
	}
}

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func withInitTestEnv(t *testing.T, start time.Time) *time.Time {
	t.Helper()
	oldHub := initHub
	oldNow := initNow
	oldThreshold := initReminderThreshold
	oldInterval := initReminderInterval
	now := start
	initHub = &initTracker{runs: make(map[string]*initRun), seq: make(map[string]int64)}
	initNow = func() time.Time { return now }
	initReminderThreshold = 90 * time.Second
	initReminderInterval = 120 * time.Second
	t.Cleanup(func() {
		initHub = oldHub
		initNow = oldNow
		initReminderThreshold = oldThreshold
		initReminderInterval = oldInterval
	})
	return &now
}

func TestInitTrackerLifecycleAndReminder(t *testing.T) {
	base := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	now := withInitTestEnv(t, base)
	vm := "helloctf-vm"

	initHub.begin(vm)
	st := initHub.status(vm, 0)
	if !st.Active || st.Phase != "running" || st.ElapsedMS != 0 || st.ReminderDue {
		t.Fatalf("after begin: %+v", st)
	}
	if st.ThresholdS != 90 || len(st.Lines) != 0 {
		t.Fatalf("threshold/lines after begin: %+v", st)
	}

	initHub.add(vm, "vm", "vm", "", "ping-wait", "第 1 次 Ping 失败")
	initHub.add(vm, "vm", "init", "ok", "", "[init] VM ready.")
	st = initHub.status(vm, 0)
	if len(st.Lines) != 2 || st.Lines[0].Seq != 1 || st.Lines[1].Seq != 2 {
		t.Fatalf("lines after add: %+v", st.Lines)
	}
	if st.Lines[0].Key != "ping-wait" || st.Lines[0].Source != "vm" || st.Lines[1].Level != "ok" {
		t.Fatalf("line metadata: %+v", st.Lines[0])
	}
	if got := initHub.status(vm, 1); len(got.Lines) != 1 || got.Lines[0].Seq != 2 {
		t.Fatalf("after=1 lines = %+v", got.Lines)
	}

	// 未到 90s：不提醒
	*now = base.Add(89 * time.Second)
	if st = initHub.status(vm, 2); st.ReminderDue {
		t.Fatalf("reminder due before threshold: %+v", st)
	}

	// 到 90s：首次提醒
	*now = base.Add(90 * time.Second)
	st = initHub.status(vm, 2)
	if !st.ReminderDue || st.ReminderCount != 0 {
		t.Fatalf("reminder at 90s: %+v", st)
	}

	// 继续等待：确认后 +120s 内不再提醒；计数 +1
	count, ok := initHub.ack(vm)
	if !ok || count != 1 {
		t.Fatalf("ack = (%d,%v), want (1,true)", count, ok)
	}
	if st = initHub.status(vm, 2); st.ReminderDue || st.ReminderCount != 1 {
		t.Fatalf("after ack: %+v", st)
	}
	*now = base.Add(209 * time.Second)
	if st = initHub.status(vm, 2); st.ReminderDue {
		t.Fatalf("reminder due before 90+120: %+v", st)
	}
	*now = base.Add(210 * time.Second)
	st = initHub.status(vm, 2)
	if !st.ReminderDue || st.ReminderCount != 1 {
		t.Fatalf("second reminder at 210s: %+v", st)
	}
	if count, ok = initHub.ack(vm); !ok || count != 2 {
		t.Fatalf("second ack = (%d,%v), want (2,true)", count, ok)
	}

	// finish：非 active 后不再透出日志与提醒，elapsed 冻结
	*now = base.Add(220 * time.Second)
	initHub.finish(vm, "")
	frozen := initHub.status(vm, 0)
	if frozen.Active || frozen.Phase != "done" || frozen.ReminderDue || len(frozen.Lines) != 0 {
		t.Fatalf("after finish: %+v", frozen)
	}
	*now = base.Add(500 * time.Second)
	later := initHub.status(vm, 0)
	if later.ElapsedMS != frozen.ElapsedMS {
		t.Fatalf("elapsed not frozen: %d -> %d", frozen.ElapsedMS, later.ElapsedMS)
	}

	// 新一次 begin 重置计时，但 seq 保持单调（否则 App 轮询 after 游标会错位丢日志）
	initHub.begin(vm)
	initHub.add(vm, "vm", "host", "", "", "new run line")
	st = initHub.status(vm, frozen.LastSeq)
	if !st.Active || st.ElapsedMS != 0 || len(st.Lines) != 1 {
		t.Fatalf("after restart: %+v", st)
	}
	if st.Lines[0].Seq <= frozen.LastSeq {
		t.Fatalf("seq not monotonic across runs: new=%d old=%d", st.Lines[0].Seq, frozen.LastSeq)
	}
	// 旧游标之后的第一次状态查询也不能把上一轮日志带出来
	if st = initHub.status(vm, 0); !st.Active || len(st.Lines) != 1 || st.Lines[0].Text != "new run line" {
		t.Fatalf("new run leaked old lines: %+v", st.Lines)
	}
}

func TestInitTrackerFinishFailedAndAckInactive(t *testing.T) {
	now := withInitTestEnv(t, time.Unix(1000, 0))
	vm := "vm-fail"
	initHub.begin(vm)
	initHub.add(vm, "image", "image", "warn", "", "镜像准备失败")
	*now = now.Add(5 * time.Second)
	initHub.finish(vm, "ensure VM: boom")
	st := initHub.status(vm, 0)
	if st.Active || st.Phase != "failed" || st.Error != "ensure VM: boom" {
		t.Fatalf("failed status: %+v", st)
	}
	if st.ElapsedMS != 5000 {
		t.Fatalf("elapsed = %d, want 5000", st.ElapsedMS)
	}
	if count, ok := initHub.ack(vm); ok || count != 0 {
		t.Fatalf("ack inactive = (%d,%v), want (0,false)", count, ok)
	}
}

func TestInitHTTPHandlers(t *testing.T) {
	withInitTestEnv(t, time.Unix(2000, 0))
	vm := "helloctf-vm"
	initHub.begin(vm)
	initHub.add(vm, "vm", "vm", "", "", "QEMU 已启动")
	ds := &daemonServer{}

	req := httptest.NewRequest(http.MethodGet, "/v1/init/status?vm="+vm+"&after=0", nil)
	rec := httptest.NewRecorder()
	ds.handleInitStatus(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", rec.Code, rec.Body.String())
	}
	var st initStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Active || len(st.Lines) != 1 || st.Lines[0].Text != "QEMU 已启动" {
		t.Fatalf("status response: %+v", st)
	}

	ackReq := httptest.NewRequest(http.MethodPost, "/v1/init/ack", strings.NewReader(fmt.Sprintf(`{"vm":%q}`, vm)))
	ackRec := httptest.NewRecorder()
	ds.handleInitAck(ackRec, ackReq)
	if ackRec.Code != http.StatusOK || !strings.Contains(ackRec.Body.String(), `"reminder_count":1`) {
		t.Fatalf("ack response: %d %s", ackRec.Code, ackRec.Body.String())
	}

	finReq := httptest.NewRequest(http.MethodPost, "/v1/init/finish", strings.NewReader(fmt.Sprintf(`{"vm":%q}`, vm)))
	finRec := httptest.NewRecorder()
	ds.handleInitFinish(finRec, finReq)
	if finRec.Code != http.StatusOK {
		t.Fatalf("finish code = %d", finRec.Code)
	}
	if st = initHub.status(vm, 0); st.Active {
		t.Fatalf("still active after finish: %+v", st)
	}
}

func TestSanitizeAndClassifyVMLogLine(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		source string
	}{
		{"\x1b[32m[init] Starting containerd...\x1b[0m\r", "[init] Starting containerd...", "init"},
		{"[    0.184226] virtio_blk virtio1: [vda] 16777216 512-byte logical blocks", "[    0.184226] virtio_blk virtio1: [vda] 16777216 512-byte logical blocks", "kernel"},
		{"2026/12/17 14:03:25 [guest-agent] Guest Agent v0.1.0 listening on 0.0.0.0:9090", "2026/12/17 14:03:25 [guest-agent] Guest Agent v0.1.0 listening on 0.0.0.0:9090", "agent"},
		{"[containerd] time=\"2026-12-17T14:03:18+08:00\" level=info msg=\"loading plugin\"", "[containerd] time=\"2026-12-17T14:03:18+08:00\" level=info msg=\"loading plugin\"", "containerd"},
		{"random guest line", "random guest line", "guest"},
	}
	for _, tc := range cases {
		got := sanitizeVMLogLine(tc.in)
		if got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if src := classifyVMLogLine(got); src != tc.source {
			t.Errorf("classify(%q) = %q, want %q", got, src, tc.source)
		}
	}
	if !isVMLogNoise("QEMU argv: qemu-system-x86_64 ...") || !isVMLogNoise("QEMU accel: tcg") {
		t.Fatal("QEMU header lines should be noise")
	}
	if isVMLogNoise("[init] VM ready.") {
		t.Fatal("init line classified as noise")
	}
	long := strings.Repeat("x", initLogMaxLineBytes+200)
	if got := sanitizeVMLogLine(long); !strings.Contains(got, "已截断") {
		t.Fatalf("long line not truncated: len=%d", len(got))
	}
}

func TestTailVMLogForwardsAndClassifies(t *testing.T) {
	now := withInitTestEnv(t, time.Unix(3000, 0))
	_ = now
	vm := "helloctf-vm"
	initHub.begin(vm)
	dir := t.TempDir()
	path := filepath.Join(dir, "vm.log")
	content := strings.Join([]string{
		"QEMU binary: /usr/bin/qemu-system-x86_64",
		"QEMU accel: tcg",
		"QEMU argv: qemu -nographic",
		"",
		"[    0.000000] Linux version 6.12.0-pwnbox",
		"[    0.146000] virtio_blk virtio1: [vda] 16777216 blocks",
		"[init] Starting containerd...",
		"[containerd] time=\"t\" level=info msg=\"starting containerd\"",
		"2026/12/17 14:03:25 [guest-agent] Guest Agent v0.1.0 listening on 0.0.0.0:9090",
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tailVMLog(vm, path, stop)
	}()

	filteredTexts := func() []string {
		st := initHub.status(vm, 0)
		out := make([]string, 0, len(st.Lines))
		for _, l := range st.Lines {
			if l.Source == "kernel" && strings.Contains(l.Text, "已省略") {
				continue
			}
			out = append(out, l.Source+"|"+l.Text)
		}
		return out
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := filteredTexts()
		joined := strings.Join(got, "\n")
		if strings.Contains(joined, "init|[init] Starting containerd...") &&
			strings.Contains(joined, "containerd|[containerd]") &&
			strings.Contains(joined, "agent|2026/12/17") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for tailed lines: %v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 追加写入应被增量读到
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[init] VM ready.\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	deadline = time.Now().Add(2 * time.Second)
	for {
		if strings.Contains(strings.Join(filteredTexts(), "\n"), "init|[init] VM ready.") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("appended line not tailed: %v", filteredTexts())
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	<-done

	st := initHub.status(vm, 0)
	for _, l := range st.Lines {
		if l.Text == "QEMU argv: qemu -nographic" || l.Text == "QEMU accel: tcg" || l.Source == "" {
			t.Fatalf("noise leaked into init log: %+v", l)
		}
	}
}

func TestTailVMLogKernelRateLimitAndTruncate(t *testing.T) {
	withInitTestEnv(t, time.Unix(4000, 0))
	vm := "helloctf-vm"
	initHub.begin(vm)
	dir := t.TempDir()
	path := filepath.Join(dir, "vm.log")
	var b strings.Builder
	for i := 0; i < 14; i++ {
		fmt.Fprintf(&b, "[    0.%06d] kernel line %d\n", i, i)
	}
	b.WriteString("[init] after kernel burst\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tailVMLog(vm, path, stop)
	}()
	deadline := time.Now().Add(3 * time.Second)
	found := false
	for !found {
		for _, l := range initHub.status(vm, 0).Lines {
			if l.Source == "init" && l.Text == "[init] after kernel burst" {
				found = true
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("init line after kernel burst not received: %+v", initHub.status(vm, 0).Lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop)
	<-done
	kernelCount := 0
	omitted := false
	for _, l := range initHub.status(vm, 0).Lines {
		if l.Source == "kernel" {
			if strings.Contains(l.Text, "已省略") {
				omitted = true
			} else {
				kernelCount++
			}
		}
	}
	if kernelCount > vmKernelLinesPerSecond || !omitted {
		t.Fatalf("kernel lines = %d, omitted=%v; want <=%d and omitted summary", kernelCount, omitted, vmKernelLinesPerSecond)
	}

	// 截断重写后从头读取
	if err := os.WriteFile(path, []byte("[init] rewritten after truncate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop2 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		tailVMLog(vm, path, stop2)
	}()
	deadline = time.Now().Add(2 * time.Second)
	for {
		texts := ""
		for _, l := range initHub.status(vm, 0).Lines {
			texts += l.Text + "\n"
		}
		if strings.Contains(texts, "rewritten after truncate") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("truncated rewrite not tailed: %q", texts)
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(stop2)
	<-done2
}

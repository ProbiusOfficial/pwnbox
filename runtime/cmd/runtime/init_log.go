package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	initLogLimit           = 800
	initLogMaxLineBytes    = 4096
	initLogPollInterval    = 120 * time.Millisecond
	vmKernelLinesPerSecond = 6
)

// 变量而非 const：测试可注入时钟与阈值，避免真实 sleep 90s。
var (
	initNow               = time.Now
	initReminderThreshold = 90 * time.Second
	initReminderInterval  = 120 * time.Second
)

type initLogEntry struct {
	Seq    int64  `json:"seq"`
	TS     int64  `json:"ts"`
	Stage  string `json:"stage,omitempty"`
	Source string `json:"source"`
	Level  string `json:"level,omitempty"`
	Key    string `json:"key,omitempty"`
	Text   string `json:"text"`
}

type initStatusResponse struct {
	VM            string         `json:"vm"`
	Active        bool           `json:"active"`
	Phase         string         `json:"phase"`
	Stage         string         `json:"stage,omitempty"`
	ElapsedMS     int64          `json:"elapsed_ms"`
	ThresholdS    int            `json:"threshold_s"`
	ReminderDue   bool           `json:"reminder_due"`
	ReminderCount int            `json:"reminder_count"`
	Error         string         `json:"error,omitempty"`
	LastSeq       int64          `json:"last_seq"`
	Lines         []initLogEntry `json:"lines"`
}

type initRun struct {
	vm             string
	active         bool
	startedAt      time.Time
	finishedAt     time.Time
	nextReminderAt time.Duration
	reminderCount  int
	seq            int64
	stage          string
	errMsg         string
	lines          []initLogEntry
}

type initTracker struct {
	mu   sync.Mutex
	runs map[string]*initRun
	// seq 每次初始化都重置会与 App 轮询的 after 游标错位（旧 run 的 seq 比新 run 大），
	// 因此按 VM 保持单调递增。
	seq map[string]int64
}

var initHub = &initTracker{runs: make(map[string]*initRun), seq: make(map[string]int64)}

func initVMName(raw string) string {
	vm := strings.TrimSpace(raw)
	if vm == "" || vm == "default" {
		return defaultVMName()
	}
	return vm
}

// begin 重置并开始一次新的初始化记录（新一次启动重新计时、清空旧日志）。
func (t *initTracker) begin(vm string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seq == nil {
		t.seq = make(map[string]int64)
	}
	t.runs[vm] = &initRun{
		vm:             vm,
		active:         true,
		startedAt:      initNow(),
		nextReminderAt: initReminderThreshold,
		stage:          "daemon",
		seq:            t.seq[vm],
	}
}

func (t *initTracker) ensureRunLocked(vm string) *initRun {
	run := t.runs[vm]
	if run == nil {
		run = &initRun{
			vm:             vm,
			active:         true,
			startedAt:      initNow(),
			nextReminderAt: initReminderThreshold,
			stage:          "daemon",
		}
		t.runs[vm] = run
	}
	return run
}

func (t *initTracker) add(vm, stage, source, level, key, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if source == "" {
		source = "host"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.ensureRunLocked(vm)
	if stage != "" {
		run.stage = stage
	}
	if t.seq == nil {
		t.seq = make(map[string]int64)
	}
	t.seq[vm]++
	run.seq = t.seq[vm]
	entry := initLogEntry{
		Seq:    run.seq,
		TS:     initNow().UnixMilli(),
		Stage:  run.stage,
		Source: source,
		Level:  level,
		Key:    key,
		Text:   text,
	}
	run.lines = append(run.lines, entry)
	if len(run.lines) > initLogLimit {
		run.lines = append([]initLogEntry(nil), run.lines[len(run.lines)-initLogLimit:]...)
	}
}

func (t *initTracker) finish(vm, errMsg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[vm]
	if run == nil {
		run = &initRun{vm: vm, stage: "daemon"}
		t.runs[vm] = run
	}
	now := initNow()
	if run.startedAt.IsZero() {
		run.startedAt = now
	}
	if run.active || run.finishedAt.IsZero() {
		run.finishedAt = now
	}
	run.active = false
	run.errMsg = strings.TrimSpace(errMsg)
}

// ack 确认当前提醒（用户选择继续等待）：从当前已用时间起再过一个间隔才会再次提醒。
func (t *initTracker) ack(vm string) (int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[vm]
	if run == nil || !run.active {
		return 0, false
	}
	elapsed := initNow().Sub(run.startedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	run.reminderCount++
	run.nextReminderAt = elapsed + initReminderInterval
	return run.reminderCount, true
}

func (t *initTracker) status(vm string, afterSeq int64) initStatusResponse {
	t.mu.Lock()
	defer t.mu.Unlock()
	resp := initStatusResponse{
		VM:         vm,
		Phase:      "idle",
		ThresholdS: int(initReminderThreshold / time.Second),
		Lines:      []initLogEntry{},
	}
	run := t.runs[vm]
	if run == nil {
		return resp
	}
	now := initNow()
	elapsed := time.Duration(0)
	if !run.startedAt.IsZero() {
		end := now
		if !run.active && !run.finishedAt.IsZero() {
			end = run.finishedAt
		}
		elapsed = end.Sub(run.startedAt)
		if elapsed < 0 {
			elapsed = 0
		}
	}
	resp.Active = run.active
	resp.Stage = run.stage
	resp.ElapsedMS = elapsed.Milliseconds()
	resp.ReminderCount = run.reminderCount
	resp.LastSeq = run.seq
	resp.Error = run.errMsg
	switch {
	case run.active:
		resp.Phase = "running"
	case run.errMsg != "":
		resp.Phase = "failed"
	default:
		resp.Phase = "done"
	}
	resp.ReminderDue = run.active && elapsed >= run.nextReminderAt
	// 只透出进行中的初始化日志，避免新一次启动的轮询把上一次的旧日志重放出来。
	if run.active {
		for _, entry := range run.lines {
			if entry.Seq > afterSeq {
				resp.Lines = append(resp.Lines, entry)
			}
		}
	}
	return resp
}

// ---- VM 串口日志 tailer ----

var (
	ansiEscapeRE   = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	vmKernelLineRE = regexp.MustCompile(`^\[\s*\d+\.\d+\]`)
)

func sanitizeVMLogLine(line string) string {
	line = strings.ReplaceAll(line, "\r", "")
	line = ansiEscapeRE.ReplaceAllString(line, "")
	var b strings.Builder
	truncated := false
	for _, r := range line {
		if r == '\t' || (r >= 0x20 && r != 0x7f) {
			if b.Len()+len(string(r)) > initLogMaxLineBytes {
				truncated = true
				break
			}
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if truncated {
		out += " …（已截断）"
	}
	return out
}

func classifyVMLogLine(line string) string {
	switch {
	case vmKernelLineRE.MatchString(line):
		return "kernel"
	case strings.HasPrefix(line, "[init]"):
		return "init"
	case strings.Contains(line, "[guest-agent]"):
		return "agent"
	case strings.HasPrefix(line, "[containerd]"):
		return "containerd"
	default:
		return "guest"
	}
}

func isVMLogNoise(line string) bool {
	if line == "" {
		return true
	}
	if strings.HasPrefix(line, "QEMU binary:") ||
		strings.HasPrefix(line, "QEMU accel:") ||
		strings.HasPrefix(line, "QEMU argv:") ||
		strings.HasPrefix(line, "Retrying QEMU with accel:") {
		return true
	}
	if strings.Contains(line, "QEMU accel ") && strings.Contains(line, "start failed:") {
		return true
	}
	return false
}

// tailVMLog 跟随 QEMU 串口日志文件，把 kernel / init / guest-agent / containerd 输出
// 清理后转发进初始化日志中心；stop 关闭（VM 退出）时结束。内核输出做每秒限频。
func tailVMLog(vm, path string, stop <-chan struct{}) {
	ticker := time.NewTicker(initLogPollInterval)
	defer ticker.Stop()

	var offset int64
	var pending string
	second := initNow().Unix()
	kernelBudget := vmKernelLinesPerSecond
	kernelDropped := 0

	flushDropped := func() {
		if kernelDropped > 0 {
			initHub.add(vm, "", "kernel", "", "", fmt.Sprintf("… 已省略 %d 行 VM 串口输出（每秒最多 %d 行）", kernelDropped, vmKernelLinesPerSecond))
			kernelDropped = 0
		}
	}

	handleLine := func(raw string) {
		line := sanitizeVMLogLine(raw)
		if isVMLogNoise(line) {
			return
		}
		source := classifyVMLogLine(line)
		nowSec := initNow().Unix()
		if nowSec != second {
			flushDropped()
			second = nowSec
			kernelBudget = vmKernelLinesPerSecond
		}
		if source == "kernel" {
			if kernelBudget <= 0 {
				kernelDropped++
				return
			}
			kernelBudget--
		}
		initHub.add(vm, "", source, "", "", line)
	}

	readNew := func() {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return
		}
		if st.Size() < offset {
			// 文件被截断（重新开始写入）：从头读
			offset = 0
			pending = ""
		}
		if st.Size() == offset {
			return
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return
		}
		buf := make([]byte, 32*1024)
		for {
			n, readErr := f.Read(buf)
			if n > 0 {
				offset += int64(n)
				pending += string(buf[:n])
				for {
					idx := strings.IndexByte(pending, '\n')
					if idx < 0 {
						break
					}
					line := pending[:idx]
					pending = pending[idx+1:]
					handleLine(line)
				}
				// 超长无换行输出：截断丢弃，避免内存无限增长
				if len(pending) > initLogMaxLineBytes*4 {
					pending = pending[len(pending)-initLogMaxLineBytes:]
				}
			}
			if readErr != nil {
				break
			}
		}
	}

	for {
		readNew()
		if kernelDropped > 0 && initNow().Unix() != second {
			flushDropped()
			second = initNow().Unix()
			kernelBudget = vmKernelLinesPerSecond
		}
		select {
		case <-stop:
			readNew()
			flushDropped()
			return
		case <-ticker.C:
		}
	}
}

// ---- daemon HTTP 接口 ----

type initVMRequest struct {
	VM    string `json:"vm,omitempty"`
	Error string `json:"error,omitempty"`
}

func decodeInitVMRequest(r *http.Request) (initVMRequest, error) {
	var req initVMRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		return req, err
	}
	req.VM = initVMName(req.VM)
	return req, nil
}

func (s *daemonServer) handleInitStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	vm := initVMName(r.URL.Query().Get("vm"))
	var after int64
	if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			after = parsed
		}
	}
	writeJSON(w, http.StatusOK, initHub.status(vm, after))
}

func (s *daemonServer) handleInitAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	req, err := decodeInitVMRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	count, ok := initHub.ack(req.VM)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "reminder_count": count})
}

func (s *daemonServer) handleInitFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	req, err := decodeInitVMRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	initHub.finish(req.VM, req.Error)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *daemonServer) handleInitCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	req, err := decodeInitVMRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	s.cancelInitJob(req.VM)
	if stopErr := getDaemon().Stop(req.VM); stopErr != nil {
		msg := strings.ToLower(stopErr.Error())
		if !strings.Contains(msg, "not running") && !strings.Contains(msg, "not found") && !strings.Contains(msg, "stale state") {
			log.Printf("init cancel: stop VM %s: %v", req.VM, stopErr)
		}
	}
	initHub.finish(req.VM, "已停止初始化")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---- 每次交互式启动的 job context（独立于 HTTP request ctx，客户端断开不会终止启动） ----

type initJob struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (s *daemonServer) initJobContext(vm string) context.Context {
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if s.initJobs == nil {
		s.initJobs = make(map[string]*initJob)
	}
	if job := s.initJobs[vm]; job != nil && job.ctx.Err() == nil {
		return job.ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.initJobs[vm] = &initJob{ctx: ctx, cancel: cancel}
	return ctx
}

func (s *daemonServer) cancelInitJob(vm string) {
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if job := s.initJobs[vm]; job != nil {
		job.cancel()
	}
}

func (s *daemonServer) cancelAllInitJobs() {
	s.initMu.Lock()
	defer s.initMu.Unlock()
	for _, job := range s.initJobs {
		if job != nil {
			job.cancel()
		}
	}
}

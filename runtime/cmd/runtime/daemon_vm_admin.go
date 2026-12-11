package main

// 虚拟机管理端点：让桌面端能「看见并关掉」还在跑的 QEMU。
//
// 典型场景：装过好几份、或者上一次直接被杀进程/崩溃退出，桌面端的沙箱已经不在了，
// 但 QEMU 还占着端口与磁盘镜像 —— 下一次安装/启动就会撞上「虚拟机起不来」。
// 这里不自动杀任何东西，只如实汇报，由用户在界面上确认后再关。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	gbconfig "pwnbox/runtime/pkg/config"
	vmlib "pwnbox/runtime/pkg/vm"
)

type vmProcessView struct {
	Name      string `json:"name,omitempty"`
	PID       int    `json:"pid"`
	Exe       string `json:"exe,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
	// Source 表示这条记录从哪来：state = 本数据目录的状态文件，scan = 系统进程扫描。
	Source string `json:"source"`
	// Ours 表示能确认它属于当前 PWNBOX_HOME；扫描到的陌生 QEMU 只能标 false。
	Ours      bool   `json:"ours"`
	Alive     bool   `json:"alive"`
	Arch      string `json:"arch,omitempty"`
	AgentPort int    `json:"agentPort,omitempty"`
}

type vmProcessReport struct {
	Home string `json:"home"`
	// VMs 来自状态文件（含已死但状态未清的条目，Alive=false 便于界面区分）。
	VMs []vmProcessView `json:"vms"`
	// Orphans 是扫描到、但没有任何状态文件认领的 QEMU 进程。
	Orphans []vmProcessView `json:"orphans"`
}

func formatUnixTime(ts int64) string {
	if ts <= 0 {
		return ""
	}
	return time.Unix(ts, 0).Format("2006-01-02 15:04:05")
}

func (s *daemonServer) handleVMProcesses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	d := getDaemon()
	states := d.List()

	claimed := make(map[int]bool, len(states))
	report := vmProcessReport{Home: gbconfig.BaseDir(), VMs: make([]vmProcessView, 0, len(states))}
	for _, st := range states {
		if st == nil {
			continue
		}
		claimed[st.PID] = true
		report.VMs = append(report.VMs, vmProcessView{
			Name:      st.Name,
			PID:       st.PID,
			StartedAt: formatUnixTime(st.StartedAt.Unix()),
			Source:    "state",
			Ours:      true,
			Alive:     d.IsAlive(st.PID),
			Arch:      st.Arch,
			AgentPort: st.AgentPort,
		})
	}

	report.Orphans = make([]vmProcessView, 0)
	for _, p := range vmlib.ListQEMUProcesses() {
		if claimed[p.PID] {
			continue
		}
		report.Orphans = append(report.Orphans, vmProcessView{
			PID:       p.PID,
			Exe:       p.Exe,
			StartedAt: formatUnixTime(p.StartedAt),
			Source:    "scan",
			Ours:      false,
			Alive:     true,
		})
	}
	writeJSON(w, http.StatusOK, report)
}

type vmKillRequest struct {
	// Names / PIDs 来自 handleVMProcesses 的结果，正常路径只按名字停（能优雅关机）。
	Names []string `json:"names"`
	PIDs  []int    `json:"pids"`
	// Foreign 为 true 才允许关「无法确认归属」的 QEMU（界面上是二次确认过的）。
	Foreign bool `json:"foreign"`
}

type vmKillFailure struct {
	Target string `json:"target"`
	Error  string `json:"error"`
}

func (s *daemonServer) handleVMKill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed"))
		return
	}
	var req vmKillRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if len(req.Names) == 0 && len(req.PIDs) == 0 {
		writeError(w, http.StatusBadRequest, fmt.Errorf("names or pids required"))
		return
	}

	d := getDaemon()
	nameByPID := map[int]string{}
	for _, st := range d.List() {
		if st != nil {
			nameByPID[st.PID] = st.Name
		}
	}

	stopped := 0
	failures := []vmKillFailure{}
	record := func(target string, err error) {
		if err != nil {
			failures = append(failures, vmKillFailure{Target: target, Error: err.Error()})
			return
		}
		stopped++
	}

	for _, name := range req.Names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		record("vm:"+name, d.Stop(name))
	}
	for _, pid := range req.PIDs {
		if pid <= 0 {
			continue
		}
		// 有状态文件的走 Stop：它能先 sync 再让来宾自己关机，硬杀会丢 page cache。
		if name, ok := nameByPID[pid]; ok {
			record("vm:"+name, d.Stop(name))
			continue
		}
		if !req.Foreign {
			failures = append(failures, vmKillFailure{Target: fmt.Sprintf("pid:%d", pid), Error: "无法确认归属，未关闭（需要显式允许）"})
			continue
		}
		record(fmt.Sprintf("pid:%d", pid), vmlib.KillQEMUProcess(pid))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"stopped":  stopped,
		"failed":   failures,
		"reported": len(req.Names) + len(req.PIDs),
	})
}

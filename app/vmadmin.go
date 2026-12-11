package main

// 虚拟机管理：桌面端「专业设置」中的虚拟机面板。
//
// 用途：多次安装 pwnbox，或上次进程被强制结束/崩溃退出后，QEMU 可能在后台继续运行，
// 占用 agent 端口与磁盘镜像，导致下一次启动或安装失败，且界面无任何提示。
// 本模块负责两件事：列出运行中的 QEMU（区分当前数据目录归属与来源不明），
// 以及按名称优雅关闭（先 sync 再让来宾关机，强制终止会丢失 page cache）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// VMProcess 一条虚拟机/QEMU 进程记录。
type VMProcess struct {
	Name      string `json:"name"`      // VM 名（仅状态文件来源有值）
	PID       int    `json:"pid"`       // 主机进程 ID
	Exe       string `json:"exe"`       // 可执行文件路径（仅进程扫描来源有值）
	StartedAt string `json:"startedAt"` // 启动时间（仅状态文件来源有值）
	Source    string `json:"source"`    // state = 本数据目录状态文件；scan = 系统进程扫描
	Ours      bool   `json:"ours"`      // 是否确认属于当前数据目录
	Alive     bool   `json:"alive"`     // 进程是否仍在运行
	Arch      string `json:"arch"`      // 来宾架构
	AgentPort int    `json:"agentPort"` // 来宾 agent 端口
}

// VMProcessReport 是面板要的全部数据。
type VMProcessReport struct {
	Home    string      `json:"home"`
	VMs     []VMProcess `json:"vms"`
	Orphans []VMProcess `json:"orphans"`
}

// VMStopFailure 关不掉的那一条及原因。
type VMStopFailure struct {
	Target string `json:"target"`
	Error  string `json:"error"`
}

// VMStopResult 关闭结果：成功几条、失败哪几条。
type VMStopResult struct {
	Stopped  int             `json:"stopped"`
	Failed   []VMStopFailure `json:"failed"`
	Reported int             `json:"reported"`
}

// vmEndpointErr 将「旧版运行时缺少该接口」转换为可理解的提示：
// 桌面端已更新而本地服务仍为旧版本时，用户不应只看到一个 404。
func vmEndpointErr(err error) error {
	msg := err.Error()
	if strings.Contains(msg, "404") || strings.Contains(strings.ToLower(msg), "not found") {
		return fmt.Errorf("本地服务版本较旧，没有虚拟机管理接口：请先更新组件（或重启应用让它换用新运行时）")
	}
	return err
}

// VMProcesses 列出当前还在跑的虚拟机与认不出来的 QEMU 进程。
func (a *App) VMProcesses() (VMProcessReport, error) {
	var rep VMProcessReport
	if err := a.ensureDaemon(); err != nil {
		return rep, err
	}
	body, err := a.doJSON(http.MethodGet, "/v1/vm/processes", nil, 20*time.Second)
	if err != nil {
		return rep, vmEndpointErr(err)
	}
	if err := json.Unmarshal(body, &rep); err != nil {
		return rep, fmt.Errorf("解析虚拟机列表失败: %w", err)
	}
	return rep, nil
}

// StopVMProcesses 关闭指定的虚拟机/进程。
// foreign=false 时拒绝关闭无法确认归属的 QEMU —— 界面上要用户再确认一次才传 true。
func (a *App) StopVMProcesses(names []string, pids []int, foreign bool) (VMStopResult, error) {
	var res VMStopResult
	if err := a.ensureDaemon(); err != nil {
		return res, err
	}
	payload := map[string]any{"names": names, "pids": pids, "foreign": foreign}
	// 每台 VM 优雅关机最多 6 秒，另加强制终止等待；多台同时关闭时需留足超时时间。
	body, err := a.doJSON(http.MethodPost, "/v1/vm/kill", payload, 120*time.Second)
	if err != nil {
		return res, vmEndpointErr(err)
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return res, fmt.Errorf("解析关闭结果失败: %w", err)
	}
	return res, nil
}

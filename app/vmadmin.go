package main

// 虚拟机管理：桌面端「专业设置」里的那块面板。
//
// 为什么需要它：装过几份 pwnbox、或上一次直接被杀进程/崩溃退出后，QEMU 可能还在后台跑，
// 占着 agent 端口与磁盘镜像。下一次启动/安装就会撞上「虚拟机起不来」，而界面上什么都看不到。
// 这里做两件事：如实列出还在跑的 QEMU（分清「本数据目录的」和「认不出来的」），
// 以及按名字优雅关闭（先 sync 再让来宾自己关机，硬杀会丢 page cache）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// VMProcess 一条虚拟机/QEMU 进程记录。
type VMProcess struct {
	Name      string `json:"name"`      // VM 名（只有状态文件那一路有）
	PID       int    `json:"pid"`       //
	Exe       string `json:"exe"`       // 可执行文件路径（扫描那一路才有）
	StartedAt string `json:"startedAt"` //
	Source    string `json:"source"`    // state = 本数据目录状态文件；scan = 系统进程扫描
	Ours      bool   `json:"ours"`      // 是否确认属于当前数据目录
	Alive     bool   `json:"alive"`     // 进程是否还活着
	Arch      string `json:"arch"`      //
	AgentPort int    `json:"agentPort"` //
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

// vmEndpointErr 把「旧运行时没有这个接口」翻译成人话：
// 桌面端更新了但本地服务还是老版本时，用户看到的不能只是一句 404。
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
	// 每台 VM 优雅关机最多 6 秒 + 硬杀等待，多台一起关时给足时间。
	body, err := a.doJSON(http.MethodPost, "/v1/vm/kill", payload, 120*time.Second)
	if err != nil {
		return res, vmEndpointErr(err)
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return res, fmt.Errorf("解析关闭结果失败: %w", err)
	}
	return res, nil
}

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// agentTraceEnabled 仅当 PWNBOX_DEBUG 为明确开启值时为 true（避免误设任意字符串也打开追踪）。
// 接受：1、true、yes、on（大小写不敏感）；未设置或其它值均关闭。
func agentTraceEnabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv("PWNBOX_DEBUG")))
	switch v {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// agentTracef 将主机侧与 agent 相关的步骤打到 stderr，便于对照访客内 [guest-agent] 日志排查。
// 仅当设置 PWNBOX_DEBUG 时输出。
func agentTracef(format string, args ...interface{}) {
	if !agentTraceEnabled() {
		return
	}
	fmt.Fprintf(os.Stderr, "[DEBUG] "+format+"\n", args...)
}

// agentTraceVMLog 打印当前 VM 的 QEMU 串口日志路径（内含 guest-agent 的 log 输出）。
// 仅当设置 PWNBOX_DEBUG 时输出。
func agentTraceVMLog(vmName string) {
	if !agentTraceEnabled() {
		return
	}
	if vmName == "" {
		return
	}
	d := getDaemon()
	st, err := d.GetState(vmName)
	if err != nil || st.LogFile == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "[DEBUG] guest serial log (VM %s): %s\n", vmName, st.LogFile)
}

// agentTraceTCPProbe 在 PWNBOX_DEBUG 下对 agent 地址做一次短 TCP 连接，区分「端口可达」与「gRPC 卡住」。
func agentTraceTCPProbe(hostPort string) {
	if !agentTraceEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		agentTracef("TCP probe %s failed: %v", hostPort, err)
		return
	}
	_ = c.Close()
	agentTracef("TCP probe %s OK", hostPort)
}

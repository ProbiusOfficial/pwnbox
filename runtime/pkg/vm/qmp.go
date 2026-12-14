package vm

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	qmpDialTimeout = 5 * time.Second
	qmpIOTimeout   = 10 * time.Second
)

// qmpError QMP 错误响应。
type qmpError struct {
	Class string `json:"class"`
	Desc  string `json:"desc"`
}

// qmpLine 解析 QMP 返回的任意一行 JSON。
type qmpLine struct {
	Return json.RawMessage `json:"return"`
	Error  *qmpError       `json:"error"`
	Event  string          `json:"event"`
	Data   json.RawMessage `json:"data"`
}

// qmpClient QEMU QMP 协议极简客户端（仅用于 snapshot 流程）。
type qmpClient struct {
	conn      net.Conn
	reader    *bufio.Reader
	mu        sync.Mutex
	idSeq     int
	ioTimeout time.Duration
}

// newQMPClient 连接并协商 QMP 能力。
func newQMPClient(conn net.Conn) (*qmpClient, error) {
	return newQMPClientWithTimeout(conn, qmpIOTimeout)
}

func newQMPClientWithTimeout(conn net.Conn, ioTimeout time.Duration) (*qmpClient, error) {
	if conn == nil {
		return nil, fmt.Errorf("QMP connection is nil")
	}
	if ioTimeout <= 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("invalid QMP I/O timeout %v", ioTimeout)
	}
	c := &qmpClient{
		conn:      conn,
		reader:    bufio.NewReader(conn),
		ioTimeout: ioTimeout,
	}
	if err := c.setDeadline(); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("set qmp greeting deadline: %w", err)
	}
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read qmp greeting: %w", err)
	}
	var greeting map[string]json.RawMessage
	if err := json.Unmarshal(line, &greeting); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("parse qmp greeting: %w", err)
	}
	if _, ok := greeting["QMP"]; !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected qmp greeting: %s", strings.TrimSpace(string(line)))
	}
	if _, err := c.execute("qmp_capabilities", nil); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("qmp capabilities: %w", err)
	}
	return c, nil
}

func (c *qmpClient) setDeadline() error {
	return c.conn.SetDeadline(time.Now().Add(c.ioTimeout))
}

// execute 发送命令并等待返回（忽略期间的异步事件）。
func (c *qmpClient) execute(cmd string, args map[string]any) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.setDeadline(); err != nil {
		return nil, fmt.Errorf("set qmp command deadline: %w", err)
	}
	defer c.conn.SetDeadline(time.Time{})

	c.idSeq++
	req := map[string]any{
		"execute": cmd,
		"id":      c.idSeq,
	}
	if len(args) > 0 {
		req["arguments"] = args
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := c.conn.Write(append(data, '\n')); err != nil {
		return nil, err
	}

	for {
		line, err := c.reader.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("read qmp response: %w", err)
		}
		var r qmpLine
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("parse qmp response: %w", err)
		}
		if r.Event != "" {
			// 异步事件与同步响应无关，继续读取。
			continue
		}
		if r.Error != nil {
			return nil, fmt.Errorf("qmp error %s: %s", r.Error.Class, r.Error.Desc)
		}
		var out map[string]any
		if len(r.Return) > 0 {
			_ = json.Unmarshal(r.Return, &out)
		}
		return out, nil
	}
}

// close 关闭连接。
func (c *qmpClient) close() {
	_ = c.conn.Close()
}

// waitForMigrate 轮询 query-migrate，直到完成或失败。
func (c *qmpClient) waitForMigrate(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()

	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("migrate timeout after %v", timeout)
		}
		<-ticker.C
		resp, err := c.execute("query-migrate", nil)
		if err != nil {
			return fmt.Errorf("query-migrate: %w", err)
		}
		status, _ := resp["status"].(string)
		switch status {
		case "completed":
			return nil
		case "failed", "cancelled":
			return fmt.Errorf("migrate %s", status)
		case "setup", "active", "pre-switchover", "device", "postcopy-active":
			continue
		default:
			// 未知状态继续等待。
			continue
		}
	}
}

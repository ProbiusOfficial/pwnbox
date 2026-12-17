package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// runLogRelay 处理 `guest-agent --log-relay --prefix containerd --tee /var/log/containerd.log`
// 模式：在 guest 里由 /init 直接挂在 containerd 管道末端，逐行把输出同时写入落盘文件
// 与串口（带 [prefix] 前缀），使 containerd 启动过程在 guest-agent 就绪前就能实时可见。
// 返回 true 表示当前进程是 relay 模式（已处理完并应退出）。
func runLogRelay(args []string) bool {
	enabled := false
	prefix := "relay"
	teePath := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--log-relay":
			enabled = true
		case "--prefix":
			if i+1 < len(args) {
				prefix = args[i+1]
				i++
			}
		case "--tee":
			if i+1 < len(args) {
				teePath = args[i+1]
				i++
			}
		}
	}
	if !enabled {
		return false
	}
	if err := relayLogs(os.Stdin, os.Stdout, teePath, prefix); err != nil {
		fmt.Fprintf(os.Stderr, "[log-relay] %v\n", err)
		os.Exit(1)
	}
	return true
}

// relayLogs 把 in 的每一行原始内容追加到 teePath（若非空），并以 "[prefix] line" 写到 out。
func relayLogs(in io.Reader, out io.Writer, teePath, prefix string) error {
	var tee *os.File
	if teePath != "" {
		if dir := filepath.Dir(teePath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create tee dir: %w", err)
			}
		}
		f, err := os.OpenFile(teePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("open tee file: %w", err)
		}
		defer f.Close()
		tee = f
	}
	reader := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			raw := strings.TrimRight(line, "\r\n")
			if raw != "" {
				if tee != nil {
					if _, werr := fmt.Fprintln(tee, raw); werr != nil {
						return fmt.Errorf("write tee file: %w", werr)
					}
				}
				if prefix != "" {
					if _, werr := fmt.Fprintf(out, "[%s] %s\n", prefix, raw); werr != nil {
						return fmt.Errorf("write console: %w", werr)
					}
				} else {
					if _, werr := fmt.Fprintln(out, raw); werr != nil {
						return fmt.Errorf("write console: %w", werr)
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read input: %w", err)
		}
	}
}

//go:build linux

package vm

import (
	"os"
	"strconv"
	"strings"
)

// isZombieProcess 读取 /proc/<pid>/stat 的 state 字段；comm 可含空格与 ')'，须从最后一个 ')' 后解析。
func isZombieProcess(pid int) bool {
	if pid <= 0 {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+2 >= len(s) {
		return false
	}
	state := s[idx+2]
	return state == 'Z' || state == 'X'
}

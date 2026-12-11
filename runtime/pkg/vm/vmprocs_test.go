package vm

import (
	"os"
	"testing"
)

// 列表必须返回非 nil（JSON 里要序列化成 []，不能是 null，前端才不用判空）。
func TestListQEMUProcessesReturnsSlice(t *testing.T) {
	if ListQEMUProcesses() == nil {
		t.Fatal("ListQEMUProcesses 不应返回 nil")
	}
}

// 关闭接口必须拒绝非 qemu-system 进程：PID 复用或调用方传错时，
// 绝不能把别人的进程杀掉（这里用测试进程自己当靶子）。
func TestKillQEMUProcessRejectsNonQEMU(t *testing.T) {
	if err := KillQEMUProcess(os.Getpid()); err == nil {
		t.Fatal("非 qemu 进程应当被拒绝，而不是被杀")
	}
	if err := KillQEMUProcess(0); err == nil {
		t.Fatal("非法 PID 应当报错")
	}
}

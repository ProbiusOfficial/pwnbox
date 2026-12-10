//go:build !windows

package vm

import "os/exec"

func killQemuAccelProbe(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
}

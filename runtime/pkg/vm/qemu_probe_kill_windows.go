//go:build windows

package vm

import (
	"fmt"
	"os"
	"os/exec"
)

func killQemuAccelProbe(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	accel := "accel"
	for i := 0; i < len(cmd.Args)-1; i++ {
		if cmd.Args[i] == "-accel" {
			accel = cmd.Args[i+1]
			break
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to kill %s probe process (PID %d): %v\n", accel, cmd.Process.Pid, err)
	}
	_ = cmd.Wait()
}

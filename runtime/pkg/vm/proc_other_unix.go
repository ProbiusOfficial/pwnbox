//go:build !windows && !linux && !darwin

package vm

func isZombieProcess(pid int) bool { return false }

//go:build !windows

package vm

func probeWHPXWorks(qemuBin string) bool { return false }
func probeHAXMWorks(qemuBin string) bool { return false }

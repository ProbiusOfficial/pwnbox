//go:build !linux

package main

// mountContainerdDisk is a no-op when compiling for non-Linux (e.g. host `go test`).
func mountContainerdDisk() {}

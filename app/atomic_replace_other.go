//go:build !windows

package main

import "os"

func replaceFileAtomic(source, destination string) error {
	return os.Rename(source, destination)
}

func readFileConsistent(path string) ([]byte, error) {
	return os.ReadFile(path)
}

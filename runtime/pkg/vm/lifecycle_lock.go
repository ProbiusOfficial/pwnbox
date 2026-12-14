package vm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func vmLifecycleLockPath(stateDir, name string) (string, error) {
	base, err := filepath.Abs(stateDir)
	if err != nil {
		return "", err
	}
	lockDir := filepath.Join(base, ".locks")
	if strings.TrimSpace(stateDir) == "" {
		lockDir = filepath.Join(os.TempDir(), "pwnbox-vm-locks")
	}
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(lockDir, 0o700)
	identity := stateDirKey(base) + "\x00" + vmStateKey(name)
	sum := sha256.Sum256([]byte(identity))
	path := filepath.Join(lockDir, hex.EncodeToString(sum[:])+".lock")
	if strings.TrimSpace(stateDir) != "" {
		if _, ok := (&Daemon{stateDir: base}).pathInStateDir(path); !ok {
			return "", fmt.Errorf("VM lifecycle lock path escapes state directory")
		}
	}
	return path, nil
}

func lockVMLifecycleFile(stateDir, name string) (func(), error) {
	path, err := vmLifecycleLockPath(stateDir, name)
	if err != nil {
		return nil, err
	}
	return lockVMLifecycleFileAt(path)
}

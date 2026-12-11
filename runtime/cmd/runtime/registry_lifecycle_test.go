package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEnsureRegistryOnPortKeepsExistingRegistries(t *testing.T) {
	registryMu.Lock()
	oldRegistries := registries
	oldRegistryPort := registryPort
	registries = nil
	registryPort = 0
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		for _, srv := range registries {
			srv.Stop()
		}
		registries = oldRegistries
		registryPort = oldRegistryPort
		registryMu.Unlock()
	})

	home := t.TempDir()
	t.Setenv("PWNBOX_HOME", filepath.Join(home, ".helloctf"))
	if err := os.MkdirAll(filepath.Join(home, ".helloctf", "images"), 0700); err != nil {
		t.Fatal(err)
	}

	if err := ensureRegistryOnPort(0); err != nil {
		t.Fatal(err)
	}
	first := registryPort
	if first == 0 {
		t.Fatal("dynamic registry port was not recorded")
	}

	second := freeTCPPort(t)
	if err := ensureRegistryOnPort(second); err != nil {
		t.Fatal(err)
	}

	for _, port := range []int{first, second} {
		client := &http.Client{Timeout: time.Second}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/v2/", port))
		if err != nil {
			t.Fatalf("registry on port %d is not reachable: %v", port, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("registry on port %d status = %d", port, resp.StatusCode)
		}
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	lis, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer lis.Close()
	return lis.Addr().(*net.TCPAddr).Port
}

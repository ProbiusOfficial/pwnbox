package container

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStateStore_ContainerCRUD(t *testing.T) {
	store, err := NewStateStore(t.TempDir())
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}

	// Save
	state := &PersistedState{
		ID:        "abc123def456",
		Name:      "abc123def456",
		Image:     "alpine:latest",
		Command:   []string{"/bin/sh"},
		Status:    "created",
		CreatedAt: time.Now(),
	}
	if err := store.SaveContainer(state); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Get by full ID
	got, err := store.GetContainer("abc123def456")
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Image != "alpine:latest" {
		t.Errorf("expected alpine:latest, got %s", got.Image)
	}

	// Get by short ID (prefix match)
	got2, err := store.GetContainer("abc123")
	if err != nil {
		t.Fatalf("get by short ID failed: %v", err)
	}
	if got2.ID != state.ID {
		t.Errorf("expected %s, got %s", state.ID, got2.ID)
	}

	// List
	list, err := store.ListContainers()
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if len(list) != 1 {
		t.Errorf("expected 1, got %d", len(list))
	}

	// Update status
	got2.Status = "running"
	if err := store.SaveContainer(got2); err != nil {
		t.Fatalf("update failed: %v", err)
	}
	got3, _ := store.GetContainer("abc123def456")
	if got3.Status != "running" {
		t.Errorf("expected running, got %s", got3.Status)
	}

	// Delete
	if err := store.DeleteContainer("abc123def456"); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
	list2, _ := store.ListContainers()
	if len(list2) != 0 {
		t.Errorf("expected 0 after delete, got %d", len(list2))
	}
}

func TestStateStore_WritesPrivateStateFiles(t *testing.T) {
	root := t.TempDir()
	store, err := NewStateStore(root)
	if err != nil {
		t.Fatalf("failed to create store: %v", err)
	}
	state := &PersistedState{
		ID:         "abc123def456",
		Name:       "abc123def456",
		Image:      "alpine:latest",
		Status:     "created",
		AgentToken: "secret",
		CreatedAt:  time.Now(),
	}
	path := filepath.Join(root, "containers", state.ID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveContainer(state); err != nil {
		t.Fatalf("save failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0600 {
		t.Fatalf("state file mode = %o, want 0600", got)
	}
}

func TestStateStore_GetNonExistent(t *testing.T) {
	store, _ := NewStateStore(t.TempDir())

	_, err := store.GetContainer("nonexistent")
	if err == nil {
		t.Error("expected error")
	}
}

func TestStateStore_RejectsUnsafeKeys(t *testing.T) {
	store, _ := NewStateStore(t.TempDir())

	if err := store.SaveContainer(&PersistedState{ID: "../escape", Status: "created"}); err == nil {
		t.Fatal("expected unsafe container ID to be rejected")
	}
	if err := store.DeleteContainer("../escape"); err == nil {
		t.Fatal("expected unsafe delete ID to be rejected")
	}
	if err := store.SaveNetwork(&NetworkState{Name: "bad/name", Subnet: "172.20.0.0/16"}); err == nil {
		t.Fatal("expected unsafe network name to be rejected")
	}
	if err := store.SaveProxy(&ProxyState{ID: "..", VMName: "vm", HostPort: 8080}); err == nil {
		t.Fatal("expected unsafe proxy ID to be rejected")
	}
}

func TestStateStore_AmbiguousShortContainerID(t *testing.T) {
	store, _ := NewStateStore(t.TempDir())
	for _, id := range []string{"abcdef111111", "abcdef222222"} {
		if err := store.SaveContainer(&PersistedState{
			ID:        id,
			Image:     "alpine:latest",
			Status:    "created",
			CreatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("save %s: %v", id, err)
		}
	}
	_, err := store.GetContainer("abcdef")
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous short ID error, got %v", err)
	}
}

func TestStateStore_NetworkCRUD(t *testing.T) {
	store, _ := NewStateStore(t.TempDir())

	// Save
	net := &NetworkState{
		Name:    "mynet",
		Subnet:  "172.20.0.0/16",
		Gateway: "172.20.0.1",
		Driver:  "bridge",
	}
	if err := store.SaveNetwork(net); err != nil {
		t.Fatalf("save failed: %v", err)
	}

	// Get
	got, err := store.GetNetwork("mynet")
	if err != nil {
		t.Fatalf("get failed: %v", err)
	}
	if got.Subnet != "172.20.0.0/16" {
		t.Errorf("expected 172.20.0.0/16, got %s", got.Subnet)
	}

	// List
	list, _ := store.ListNetworks()
	if len(list) != 1 {
		t.Errorf("expected 1, got %d", len(list))
	}

	// Delete
	store.DeleteNetwork("mynet")
	_, err = store.GetNetwork("mynet")
	if err == nil {
		t.Error("expected error after delete")
	}
}

func TestStateStore_MultipleContainers(t *testing.T) {
	store, _ := NewStateStore(t.TempDir())

	for i := 0; i < 5; i++ {
		store.SaveContainer(&PersistedState{
			ID:        fmt.Sprintf("container%d", i),
			Image:     "alpine:latest",
			Status:    "created",
			CreatedAt: time.Now(),
		})
	}

	list, _ := store.ListContainers()
	if len(list) != 5 {
		t.Errorf("expected 5, got %d", len(list))
	}
}

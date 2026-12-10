package vm

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDaemonStopCleansStaleState(t *testing.T) {
	d := NewDaemon(t.TempDir())
	name := "gone"
	state := &VMState{Name: name, PID: 192938293, StartedAt: time.Now(), LogFile: filepath.Join(t.TempDir(), name+".log")}
	if err := d.saveState(state); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	err := d.Stop(name)
	if err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("Stop = %v, want stale cleaned error", err)
	}
	if _, err := d.GetState(name); err == nil {
		t.Fatal("expected state removed")
	}
}

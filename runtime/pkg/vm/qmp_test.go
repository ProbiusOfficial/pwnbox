package vm

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
)

func TestQMPClientGreetingDeadline(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()

	start := time.Now()
	_, err := newQMPClientWithTimeout(client, 30*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "read qmp greeting") {
		t.Fatalf("newQMPClientWithTimeout error = %v", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond || elapsed > time.Second {
		t.Fatalf("greeting deadline elapsed = %v", elapsed)
	}
}

func TestQMPClientCommandDeadline(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	releaseServer := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		encoder := json.NewEncoder(serverConn)
		_ = encoder.Encode(map[string]any{"QMP": map[string]any{}})
		decoder := json.NewDecoder(serverConn)
		var request map[string]any
		if err := decoder.Decode(&request); err != nil {
			return
		}
		_ = encoder.Encode(map[string]any{"return": map[string]any{}, "id": request["id"]})
		if err := decoder.Decode(&request); err != nil {
			return
		}
		<-releaseServer
	}()
	defer func() {
		_ = serverConn.Close()
		close(releaseServer)
		<-serverDone
	}()

	client, err := newQMPClientWithTimeout(clientConn, 30*time.Millisecond)
	if err != nil {
		t.Fatalf("newQMPClientWithTimeout: %v", err)
	}
	defer client.close()

	start := time.Now()
	_, err = client.execute("query-migrate", nil)
	if err == nil || !strings.Contains(err.Error(), "read qmp response") {
		t.Fatalf("execute error = %v", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond || elapsed > time.Second {
		t.Fatalf("command deadline elapsed = %v", elapsed)
	}
}

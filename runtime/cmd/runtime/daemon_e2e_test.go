package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestDaemonE2EContainerLifecycle(t *testing.T) {
	if os.Getenv("PWNBOX_DAEMON_E2E") != "1" {
		t.Skip("set PWNBOX_DAEMON_E2E=1 and PWNBOX_SOCK to a running daemon socket to run this test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if _, err := daemonRequest(ctx, http.MethodGet, "/v1/health", nil); err != nil {
		t.Fatalf("daemon health: %v", err)
	}

	image := strings.TrimSpace(os.Getenv("PWNBOX_E2E_IMAGE"))
	if image == "" {
		image = "busybox:latest"
	}

	suffix := time.Now().UnixNano()
	networkName := fmt.Sprintf("e2e-%d", suffix)
	containerName := fmt.Sprintf("e2e-%d", suffix)

	if _, err := daemonRequest(ctx, http.MethodPost, "/v1/networks/create", networkCreateRequest{Name: networkName}); err != nil {
		t.Fatalf("create network %q: %v", networkName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		_, _ = daemonRequest(cleanupCtx, http.MethodDelete, "/v1/networks/"+url.PathEscape(networkName), nil)
	})

	createReq := containerCreateRequest{
		Name:          containerName,
		Image:         image,
		Command:       []string{"/bin/sh", "-c", "mkdir -p /www && echo daemon-proxy-ok > /www/index.html && httpd -f -p 8080 -h /www"},
		Network:       networkName,
		Ports:         []string{"0:8080/tcp"},
		AllowInternet: true,
	}
	data, err := daemonRequest(ctx, http.MethodPost, "/v1/containers/create", createReq)
	if err != nil {
		t.Fatalf("create container with image %q: %v", image, err)
	}
	var created containerResponse
	if err := json.Unmarshal(data, &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("created container has empty id: %#v", created)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cleanupCancel()
		_, _ = daemonRequest(cleanupCtx, http.MethodDelete, "/v1/containers/"+url.PathEscape(created.ID), nil)
	})

	data, err = daemonRequest(ctx, http.MethodPost, "/v1/containers/"+url.PathEscape(created.ID)+"/start", nil)
	if err != nil {
		t.Fatalf("start container %s: %v", created.ID, err)
	}
	var started containerResponse
	if err := json.Unmarshal(data, &started); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if len(started.PublishedPorts) != 1 {
		t.Fatalf("published ports = %#v, want one port", started.PublishedPorts)
	}
	if started.PublishedPorts[0].HostPort == 0 || started.PublishedPorts[0].ContainerPort != 8080 {
		t.Fatalf("published port = %#v, want host:8080/tcp", started.PublishedPorts[0])
	}

	proxyURL := "http://" + started.PublishedPorts[0].URL
	if err := waitForHTTPBody(ctx, proxyURL, "daemon-proxy-ok"); err != nil {
		t.Fatalf("published port %s did not forward to container httpd: %v", proxyURL, err)
	}

	execReq := execRequest{Command: []string{"/bin/sh", "-c", "echo daemon-e2e-ok"}}
	data, err = daemonRequest(ctx, http.MethodPost, "/v1/containers/"+url.PathEscape(created.ID)+"/exec", execReq)
	if err != nil {
		t.Fatalf("exec in container %s: %v", created.ID, err)
	}
	var execResp execResponse
	if err := json.Unmarshal(data, &execResp); err != nil {
		t.Fatalf("decode exec response: %v", err)
	}
	if execResp.ExitCode != 0 {
		t.Fatalf("exec exit code = %d, stderr=%q error=%q", execResp.ExitCode, execResp.Stderr, execResp.Error)
	}
	if !strings.Contains(execResp.Stdout, "daemon-e2e-ok") {
		t.Fatalf("exec stdout = %q, want daemon-e2e-ok", execResp.Stdout)
	}
}

func waitForHTTPBody(ctx context.Context, targetURL, want string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(30 * time.Second)
	var lastErr error
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
		} else {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(string(body), want) {
				return nil
			} else {
				lastErr = fmt.Errorf("status=%d body=%q", resp.StatusCode, strings.TrimSpace(string(body)))
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return lastErr
}

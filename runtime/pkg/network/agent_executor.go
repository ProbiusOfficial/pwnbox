package network

import (
	"context"
	"fmt"
	"strings"

	agentv1 "pwnbox/runtime/api/agent/v1"
)

// GuestAgentExecutor runs bridge/ip commands inside the guest VM via AgentService.ExecInVM.
type GuestAgentExecutor struct {
	Client agentv1.AgentServiceClient
}

// Execute runs the batch in a single shell inside the guest to avoid one gRPC
// round trip per ip/iptables command on bridge hot paths.
func (e *GuestAgentExecutor) Execute(ctx context.Context, commands []string) error {
	if e.Client == nil {
		return fmt.Errorf("guest agent client is nil")
	}
	if len(commands) == 0 {
		return nil
	}
	script := "set -e\n" + strings.Join(commands, "\n")
	resp, err := e.Client.ExecInVM(ctx, &agentv1.ExecCommandRequest{
		Command: []string{"sh", "-c", script},
	})
	if err != nil {
		return fmt.Errorf("network command batch: %w", err)
	}
	if resp != nil && resp.ExitCode != 0 {
		msg := strings.TrimSpace(resp.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(resp.Stdout)
		}
		return fmt.Errorf("network command batch: exit %d: %s", resp.ExitCode, msg)
	}
	return nil
}

package embedded

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
	"pwnbox/runtime/pkg/paths"
)

//go:embed guest_agent_linux_arm64.zst
var GuestAgentArm64 []byte

//go:embed guest_agent_linux_amd64.zst
var GuestAgentAmd64 []byte

// GuestAgent returns the embedded guest-agent for the requested architecture.
func GuestAgent(arch string) ([]byte, error) {
	target, err := paths.ResolveGuestArch(arch)
	if err != nil {
		return nil, fmt.Errorf("resolve guest-agent architecture: %w", err)
	}

	var data []byte
	switch target {
	case paths.ArchARM64:
		data = GuestAgentArm64
	case paths.ArchAMD64:
		data = GuestAgentAmd64
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("embedded guest-agent for %s is empty", target)
	}

	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decompress guest-agent for %s: %w", target, err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("decompress guest-agent for %s: %w", target, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("embedded guest-agent for %s is empty", target)
	}
	return out, nil
}

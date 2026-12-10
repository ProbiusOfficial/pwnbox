package embedded

import (
	"bytes"
	_ "embed"
	"io"
	"runtime"

	"github.com/klauspost/compress/zstd"
)

//go:embed guest_agent_linux_arm64.zst
var GuestAgentArm64 []byte

//go:embed guest_agent_linux_amd64.zst
var GuestAgentAmd64 []byte

func GuestAgent(arch string) []byte {
	if arch == "" {
		arch = runtime.GOARCH
	}
	var data []byte
	switch arch {
	case "arm64":
		data = GuestAgentArm64
	case "amd64":
		data = GuestAgentAmd64
	default:
		data = GuestAgentAmd64
	}
	zr, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		panic(err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		panic(err)
	}
	return out
}

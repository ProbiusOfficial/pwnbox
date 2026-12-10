// Command export-layer streams a directory tree from the guest VM out to a
// local tar.gz file via the guest-agent ExecInVMInteractive gRPC stream.
// It bypasses the 64MB GetFileFromGuest limit and the unary exec buffer.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"pwnbox/runtime/pkg/vm"

	"google.golang.org/grpc"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:19094", "guest-agent host:port")
	token := flag.String("token", "", "guest-agent token")
	srcdir := flag.String("src", "/", "guest directory to archive")
	out := flag.String("out", "layer.tar.gz", "local output file")
	extra := flag.String("tar-args", "", "extra tar arguments (space separated, e.g. --exclude=./root/.cache)")
	timeout := flag.Int("timeout", 900, "overall timeout in seconds")
	flag.Parse()

	if *token == "" {
		fmt.Fprintln(os.Stderr, "-token is required")
		os.Exit(2)
	}

	var conn *grpc.ClientConn
	var err error
	conn, err = vm.DialGuestAgentWithToken(*addr, *token)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dial: %v\n", err)
		os.Exit(1)
	}
	defer conn.Close()

	client := agentv1.NewAgentServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeout)*time.Second)
	defer cancel()

	stream, err := client.ExecInVMInteractive(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open stream: %v\n", err)
		os.Exit(1)
	}

	// Build tar command wrapped in a shell so PATH resolution works in the guest.
	tarCmd := "cd " + *srcdir + " && tar czf - " + strings.TrimSpace(*extra) + " ."
	args := []string{"/bin/sh", "-c", tarCmd}
	fmt.Fprintf(os.Stderr, "guest cmd: %s\n", tarCmd)

	if err := stream.Send(&agentv1.ExecInteractiveRequest{
		Payload: &agentv1.ExecInteractiveRequest_Start{
			Start: &agentv1.ExecInteractiveStart{
				Command: args,
				Tty:     false,
			},
		},
	}); err != nil {
		fmt.Fprintf(os.Stderr, "send start: %v\n", err)
		os.Exit(1)
	}

	f, err := os.Create(*out)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create %s: %v\n", *out, err)
		os.Exit(1)
	}
	defer f.Close()

	h := sha256.New()
	mw := io.MultiWriter(f, h)
	var total int64
	var stderrBuf strings.Builder
	exitSeen := false
	exitCode := 0

	for {
		resp, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "recv: %v\n", err)
			os.Exit(1)
		}
		switch p := resp.Payload.(type) {
		case *agentv1.ExecInteractiveResponse_StdoutData:
			n, werr := mw.Write(p.StdoutData)
			total += int64(n)
			if werr != nil {
				fmt.Fprintf(os.Stderr, "write: %v\n", werr)
				os.Exit(1)
			}
			if total%(64<<20) < (4<<10) && total > 0 {
				fmt.Fprintf(os.Stderr, "progress: %.1f MB\n", float64(total)/(1<<20))
			}
		case *agentv1.ExecInteractiveResponse_StderrData:
			stderrBuf.Write(p.StderrData)
		case *agentv1.ExecInteractiveResponse_ExitCode:
			exitSeen = true
			exitCode = int(p.ExitCode)
		case *agentv1.ExecInteractiveResponse_Error:
			fmt.Fprintf(os.Stderr, "remote error: %s\n", p.Error)
		}
	}

	if stderrBuf.Len() > 0 {
		fmt.Fprintf(os.Stderr, "tar stderr: %s\n", stderrBuf.String())
	}
	if !exitSeen || exitCode != 0 {
		fmt.Fprintf(os.Stderr, "tar exit: seen=%v code=%d\n", exitSeen, exitCode)
		os.Exit(1)
	}
	if err := f.Sync(); err != nil {
		fmt.Fprintf(os.Stderr, "sync: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("OK bytes=%d sha256=%s file=%s\n", total, hex.EncodeToString(h.Sum(nil)), *out)
}

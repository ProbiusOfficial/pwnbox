package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	embedded "pwnbox/runtime/embed"
	"pwnbox/runtime/pkg/vm/kernel"
	"pwnbox/runtime/pkg/vm/rootfs"
)

type manifest struct {
	Kernel    string   `json:"kernel"`
	Arches    []string `json:"arches"`
	CreatedAt string   `json:"created_at"`
}

func main() {
	output := flag.String("output", "dist/pwnbox_assets", "asset output directory")
	kernelVersion := flag.String("kernel", kernel.DefaultVersion, "kernel version")
	flag.Parse()

	if err := run(*output, *kernelVersion); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(output, kernelVersion string) error {
	arches := []string{"amd64", "arm64"}
	kernelDir := filepath.Join(output, "kernels")
	initramfsDir := filepath.Join(output, "initramfs")
	if err := os.MkdirAll(kernelDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(initramfsDir, 0o755); err != nil {
		return err
	}

	kmgr, err := kernel.NewManager(kernelDir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	for _, arch := range arches {
		if _, err := kmgr.GetKernelPath(kernelVersion, arch); err != nil {
			if err := kmgr.Download(ctx, kernelVersion, arch); err != nil {
				return fmt.Errorf("download kernel %s/%s: %w", kernelVersion, arch, err)
			}
		}
		outputPath := filepath.Join(initramfsDir, fmt.Sprintf("initramfs-%s-%s.img", kernelVersion, arch))
		agentBin, err := embedded.GuestAgent(arch)
		if err != nil {
			return fmt.Errorf("select guest-agent %s: %w", arch, err)
		}
		if err := rootfs.Build(&rootfs.BuildConfig{
			Arch:          arch,
			KernelVersion: kernelVersion,
			GuestAgentBin: agentBin,
			OutputPath:    outputPath,
		}); err != nil {
			return fmt.Errorf("build initramfs %s/%s: %w", kernelVersion, arch, err)
		}
	}

	data, err := json.MarshalIndent(manifest{
		Kernel:    kernelVersion,
		Arches:    arches,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(output, "manifest.json"), append(data, '\n'), 0o644)
}

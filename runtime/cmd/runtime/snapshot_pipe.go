package main

import (
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
	"github.com/spf13/cobra"
)

// 以下两个命令是 runtime 二进制自带的快照迁移管道，QEMU exec: URI 可以直接调用，
// 避免依赖外部 gzip/zstd 命令（尤其是 Windows）。命令设为 Hidden，不在 help 中显示。

func newSnapshotPipeOutCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "__snapshot-pipe-out <state-file>",
		Short:  "Write compressed VM state to file (internal)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			f, err := os.Create(path)
			if err != nil {
				return fmt.Errorf("create state file: %w", err)
			}
			zw, err := zstd.NewWriter(f)
			if err != nil {
				_ = f.Close()
				return fmt.Errorf("create zstd writer: %w", err)
			}
			if _, err := io.Copy(zw, os.Stdin); err != nil {
				_ = zw.Close()
				_ = f.Close()
				return fmt.Errorf("compress state: %w", err)
			}
			if err := zw.Close(); err != nil {
				_ = f.Close()
				return fmt.Errorf("close zstd writer: %w", err)
			}
			return f.Close()
		},
	}
}

func newSnapshotPipeInCommand() *cobra.Command {
	return &cobra.Command{
		Use:    "__snapshot-pipe-in <state-file>",
		Short:  "Read compressed VM state from file (internal)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			f, err := os.Open(path)
			if err != nil {
				return fmt.Errorf("open state file: %w", err)
			}
			defer f.Close()
			zr, err := zstd.NewReader(f)
			if err != nil {
				return fmt.Errorf("create zstd reader: %w", err)
			}
			defer zr.Close()
			if _, err := io.Copy(os.Stdout, zr); err != nil {
				return fmt.Errorf("decompress state: %w", err)
			}
			return nil
		},
	}
}

package main

import (
	"context"
	"fmt"
	"io"
	"os"

	imagepkg "pwnbox/runtime/pkg/image"
	"github.com/spf13/cobra"
)

func newLoadCommand() *cobra.Command {
	var input string
	var tag string
	var platform string

	cmd := &cobra.Command{
		Use:   "load",
		Short: "Load a Docker or OCI image archive",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return fmt.Errorf("load does not accept positional arguments; use --input")
			}

			var r io.ReadCloser
			if input == "" || input == "-" {
				r = io.NopCloser(os.Stdin)
			} else {
				f, err := os.Open(input)
				if err != nil {
					return fmt.Errorf("open input archive: %w", err)
				}
				r = f
			}
			defer r.Close()

			resp, err := daemonImageLoad(context.Background(), r, imagepkg.LoadOptions{
				Tag:      tag,
				Platform: platform,
			})
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, img := range resp.Images {
				fmt.Fprintf(out, "Loaded image: %s:%s\n", img.Name, img.Tag)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&input, "input", "i", "", "Read image archive from file (default stdin)")
	cmd.Flags().StringVarP(&tag, "tag", "t", "", "Override imported image tag")
	cmd.Flags().StringVar(&platform, "platform", "", "Select platform for OCI multi-platform archives (os/arch[/variant])")
	return cmd
}

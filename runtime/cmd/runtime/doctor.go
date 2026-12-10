package main

import (
	"context"
	"fmt"
	"os"
	"text/tabwriter"

	"pwnbox/runtime/pkg/platform"
	"github.com/spf13/cobra"
)

func newDoctorCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check system dependencies and configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			d := platform.NewDetector()

			info := d.GetPlatformInfo()
			fmt.Printf("Platform: %s/%s\n\n", info.OS, info.Arch)

			results := d.CheckAll(ctx)

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)

			allOK := true
			for _, r := range results {
				icon := "OK"
				switch r.Status {
				case "ok":
					icon = "OK"
				case "warning":
					icon = "WARN"
					allOK = false
				case "missing":
					icon = "MISS"
					allOK = false
				}

				fmt.Fprintf(w, "  [%s]\t%s\t%s\n", icon, r.Name, r.Detail)
			}
			w.Flush()

			// 打印安装提示
			fmt.Println()
			for _, r := range results {
				if r.InstallHint != "" && r.Status != "ok" {
					fmt.Printf("  To fix %s:\n    %s\n\n", r.Name, r.InstallHint)
				}
			}

			if allOK {
				fmt.Println("All checks passed. Ready to go.")
			} else {
				fmt.Println("Some checks failed. Fix the issues above before using the runtime.")
				return fmt.Errorf("dependency check failed")
			}

			return nil
		},
	}
}

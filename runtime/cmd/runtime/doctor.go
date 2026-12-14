package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"pwnbox/runtime/pkg/paths"
	"pwnbox/runtime/pkg/platform"
)

// doctorCheck 是 --json 输出里的一条检查项。
type doctorCheck struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	Detail      string `json:"detail"`
	InstallHint string `json:"install_hint,omitempty"`
}

// doctorReport 是 `runtime doctor --json` 的稳定契约，桌面端「环境自检」直接消费它。
// 除了结论，还带上每条路径的命中来源与完整搜索顺序——出问题时不靠猜。
type doctorReport struct {
	Platform  string             `json:"platform"`
	GuestArch string             `json:"guest_arch"`
	Home      string             `json:"home"`
	OK        bool               `json:"ok"`
	Checks    []doctorCheck      `json:"checks"`
	Paths     []paths.Resolution `json:"paths"`
}

func newDoctorCommand() *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check system dependencies and configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			d := platform.NewDetector()

			info := d.GetPlatformInfo()
			results := d.CheckAll(ctx)

			resolver := paths.New()
			resolutions := resolver.All()

			allOK := true
			checks := make([]doctorCheck, 0, len(results))
			for _, r := range results {
				if r.Status != "ok" {
					allOK = false
				}
				checks = append(checks, doctorCheck{
					Name: r.Name, Status: r.Status, Detail: r.Detail, InstallHint: r.InstallHint,
				})
			}

			if jsonOut {
				report := doctorReport{
					Platform:  fmt.Sprintf("%s/%s", info.OS, info.Arch),
					GuestArch: info.GuestArch,
					Home:      resolver.Home,
					OK:        allOK,
					Checks:    checks,
					Paths:     resolutions,
				}
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(report); err != nil {
					return err
				}
				if !allOK {
					return fmt.Errorf("dependency check failed")
				}
				return nil
			}

			fmt.Printf("Platform: %s/%s\n", info.OS, info.Arch)
			fmt.Printf("Guest:    %s\n", info.GuestArch)
			fmt.Printf("Home:     %s\n\n", resolver.Home)

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			for _, r := range results {
				icon := "OK"
				switch r.Status {
				case "warning":
					icon = "WARN"
				case "missing":
					icon = "MISS"
				}
				fmt.Fprintf(w, "  [%s]\t%s\t%s\n", icon, r.Name, r.Detail)
			}
			w.Flush()

			// 路径解析：命中在哪、依据什么、还找过哪里
			fmt.Println("\nResolved paths:")
			pw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			for _, res := range resolutions {
				status := "OK"
				path := res.Path
				source := string(res.Source)
				if !res.Found {
					status, path, source = "MISS", "-", "-"
				}
				fmt.Fprintf(pw, "  [%s]\t%s\t%s\t(%s)\n", status, res.Kind, path, source)
			}
			pw.Flush()
			for _, res := range resolutions {
				if res.Found {
					continue
				}
				fmt.Printf("\n  %s not found, searched:\n", res.Kind)
				for _, p := range res.Searched {
					fmt.Printf("    %s\n", p)
				}
			}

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
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit a machine-readable report (checks + resolved paths)")
	return cmd
}

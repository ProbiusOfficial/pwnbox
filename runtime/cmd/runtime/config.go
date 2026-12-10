package main

import (
	"encoding/json"
	"fmt"
	"os"

	"pwnbox/runtime/pkg/config"
	"github.com/spf13/cobra"
)

func newConfigCommand() *cobra.Command {
	configCmd := &cobra.Command{
		Use:   "config",
		Short: "Manage configuration",
	}

	configCmd.AddCommand(&cobra.Command{
		Use:   "init",
		Short: "Initialize default configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Init()
			if err != nil {
				return err
			}

			fmt.Printf("Config initialized at %s\n", config.ConfigPath())
			data, _ := json.MarshalIndent(cfg, "", "  ")
			fmt.Println(string(data))
			return nil
		},
	})

	configCmd.AddCommand(&cobra.Command{
		Use:   "show",
		Short: "Show current configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			data, _ := json.MarshalIndent(cfg, "", "  ")
			fmt.Println(string(data))

			if _, err := os.Stat(config.ConfigPath()); os.IsNotExist(err) {
				fmt.Printf("\n(using defaults, run 'runtime config init' to create %s)\n", config.ConfigPath())
			}
			return nil
		},
	})

	configCmd.AddCommand(&cobra.Command{
		Use:   "path",
		Short: "Show config file path",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Println(config.ConfigPath())
		},
	})

	return configCmd
}

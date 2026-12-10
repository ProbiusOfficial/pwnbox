package main

import "github.com/spf13/cobra"

// attachRunCLIFlags registers Cobra flags for discoverability (`runtime run --help`).
// Parsing is still done in parseRunArgs because DisableFlagParsing preserves Docker-style argv order.
func attachRunCLIFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.String("vm", defaultVMName(), "VM to run the container in")
	f.String("network", "", "Network name (bridge)")
	f.String("cpus", "", "CPU limit (e.g. 1.5)")
	f.StringP("memory", "m", "", "Memory limit (e.g. 512m)")
	f.String("restart", "no", "Restart policy")
	f.StringArrayP("env", "e", nil, "Set environment variables")
	f.BoolP("detach", "d", false, "Run in background")
	f.Bool("it", false, "Interactive TTY (-it)")
	f.Bool("rm", false, "Remove container on exit")
	f.Bool("privileged", false, "Privileged container")
	f.Bool("internet", false, "Allow container to access the internet")
	f.StringArrayP("publish", "p", nil, "Publish ports host:container")
	f.String("registry-username", "", "Registry username for this pull")
	f.String("registry-password", "", "Registry password for this pull (may be visible in shell history)")
	f.Bool("registry-password-stdin", false, "Read registry password from stdin")
}

func attachCreateCLIFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.String("vm", defaultVMName(), "VM to create the container in")
	f.String("network", "", "Network name (bridge)")
	f.String("cpus", "", "CPU limit")
	f.StringP("memory", "m", "", "Memory limit")
	f.String("restart", "no", "Restart policy")
	f.StringArrayP("env", "e", nil, "Set environment variables")
	f.Bool("privileged", false, "Privileged container")
	f.Bool("internet", false, "Allow container to access the internet")
	f.StringArrayP("publish", "p", nil, "Publish ports host:container")
	f.String("registry-username", "", "Registry username for this pull")
	f.String("registry-password", "", "Registry password for this pull (may be visible in shell history)")
	f.Bool("registry-password-stdin", false, "Read registry password from stdin")
}

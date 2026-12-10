package main

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"
)

// errHelpPrinted stops RunE after -h/--help without failing.
var errHelpPrinted = errors.New("help")

// runCreateOpts collects flags shared by `run` and `create` (manual argv parsing).
type runCreateOpts struct {
	VMName        string
	Detach        bool
	Interactive   bool
	AutoRemove    bool
	Privileged    bool
	Internet      bool
	NetworkName   string
	RestartPolicy string
	CPULimit      string
	MemLimit      string
	EnvVars       []string
	PortPublish   []string // -p / --publish (host:container[/proto])
	RegistryUser  string
	RegistryPass  string
	RegistryStdin bool
}

// splitEqFlag splits `-x=y` / `--foo=bar` into key and value. Bare `-` or `=` with no value returns ok=false.
func splitEqFlag(a string) (key, val string, ok bool) {
	if !strings.HasPrefix(a, "-") {
		return "", "", false
	}
	i := strings.IndexByte(a, '=')
	if i <= 0 || i >= len(a)-1 {
		return "", "", false
	}
	return a[:i], a[i+1:], true
}

func truthyEq(v string) bool {
	return v == "" || v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

// parseRunArgs parses argv for `runtime run` (flags may appear before/after image).
func parseRunArgs(cmd *cobra.Command, rawArgs []string) (o runCreateOpts, args []string, err error) {
	return parseCommonArgs(cmd, rawArgs, true)
}

// parseCreateArgs parses argv for `runtime create` (no -d/-it/--rm).
func parseCreateArgs(cmd *cobra.Command, rawArgs []string) (o runCreateOpts, args []string, err error) {
	return parseCommonArgs(cmd, rawArgs, false)
}

// parseCommonArgs is the shared parser for run/create. allowRunFlags enables -d/-it/--rm.
func parseCommonArgs(cmd *cobra.Command, rawArgs []string, allowRunFlags bool) (o runCreateOpts, args []string, err error) {
	o.VMName = defaultVMName()
	o.RestartPolicy = "no"
	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		if k, v, ok := splitEqFlag(a); ok {
			switch k {
			case "--vm":
				o.VMName = v
				continue
			case "--network":
				o.NetworkName = v
				continue
			case "--cpus":
				o.CPULimit = v
				continue
			case "--restart":
				o.RestartPolicy = v
				continue
			case "-e", "--env":
				o.EnvVars = append(o.EnvVars, v)
				continue
			case "--memory", "-m":
				o.MemLimit = v
				continue
			case "--privileged":
				if truthyEq(v) {
					o.Privileged = true
				}
				continue
			case "--internet":
				if truthyEq(v) {
					o.Internet = true
				}
				continue
			case "-d", "--detach":
				if allowRunFlags && truthyEq(v) {
					o.Detach = true
				}
				continue
			case "-it", "-ti":
				if allowRunFlags && truthyEq(v) {
					o.Interactive = true
				}
				continue
			case "--rm":
				if allowRunFlags && truthyEq(v) {
					o.AutoRemove = true
				}
				continue
			case "-p", "--publish":
				o.PortPublish = append(o.PortPublish, v)
				continue
			case "--registry-username":
				o.RegistryUser = v
				continue
			case "--registry-password":
				o.RegistryPass = v
				continue
			case "--registry-password-stdin":
				if truthyEq(v) {
					o.RegistryStdin = true
				}
				continue
			case "-h", "--help":
				_ = cmd.Help()
				return o, nil, errHelpPrinted
			}
		}
		switch {
		case a == "--vm" && i+1 < len(rawArgs):
			o.VMName = rawArgs[i+1]
			i++
		case a == "--network" && i+1 < len(rawArgs):
			o.NetworkName = rawArgs[i+1]
			i++
		case a == "--cpus" && i+1 < len(rawArgs):
			o.CPULimit = rawArgs[i+1]
			i++
		case a == "--restart" && i+1 < len(rawArgs):
			o.RestartPolicy = rawArgs[i+1]
			i++
		case (a == "-e" || a == "--env") && i+1 < len(rawArgs):
			o.EnvVars = append(o.EnvVars, rawArgs[i+1])
			i++
		case a == "--memory" || a == "-m":
			if i+1 < len(rawArgs) {
				o.MemLimit = rawArgs[i+1]
				i++
			}
		case allowRunFlags && (a == "-d" || a == "--detach"):
			o.Detach = true
		case allowRunFlags && (a == "-it" || a == "-ti"):
			o.Interactive = true
		case allowRunFlags && a == "--rm":
			o.AutoRemove = true
		case a == "--privileged":
			o.Privileged = true
		case a == "--internet":
			o.Internet = true
		case a == "-p" || a == "--publish":
			if i+1 < len(rawArgs) {
				o.PortPublish = append(o.PortPublish, rawArgs[i+1])
				i++
			}
		case a == "--registry-username" && i+1 < len(rawArgs):
			o.RegistryUser = rawArgs[i+1]
			i++
		case a == "--registry-password" && i+1 < len(rawArgs):
			o.RegistryPass = rawArgs[i+1]
			i++
		case a == "--registry-password-stdin":
			o.RegistryStdin = true
		case a == "-h" || a == "--help":
			_ = cmd.Help()
			return o, nil, errHelpPrinted
		default:
			args = append(args, a)
		}
	}
	return o, args, nil
}

// parseExecArgs parses argv for `runtime exec`.
func parseExecArgs(cmd *cobra.Command, rawArgs []string) (vmOverride string, interactive bool, args []string, err error) {
	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		if k, v, ok := splitEqFlag(a); ok {
			switch k {
			case "--vm":
				vmOverride = v
				continue
			case "-h", "--help":
				_ = cmd.Help()
				return "", false, nil, errHelpPrinted
			}
		}
		switch a {
		case "--vm":
			if i+1 < len(rawArgs) {
				vmOverride = rawArgs[i+1]
				i++
			}
		case "-it", "-ti":
			interactive = true
		case "-h", "--help":
			_ = cmd.Help()
			return "", false, nil, errHelpPrinted
		default:
			args = append(args, a)
		}
	}
	return vmOverride, interactive, args, nil
}

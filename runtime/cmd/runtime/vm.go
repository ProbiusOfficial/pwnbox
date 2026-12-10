package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"text/tabwriter"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	"pwnbox/runtime/embed"
	"pwnbox/runtime/pkg/config"
	vmlib "pwnbox/runtime/pkg/vm"
	"pwnbox/runtime/pkg/vm/kernel"
	"pwnbox/runtime/pkg/vm/rootfs"
	"github.com/spf13/cobra"
)

func getDaemon() *vmlib.Daemon {
	return vmlib.NewDaemon(config.VMDir())
}

func newVMCommand() *cobra.Command {
	vmCmd := &cobra.Command{
		Use:   "vm",
		Short: "Manage virtual machines",
	}

	vmCmd.AddCommand(newVMStartCommand())
	vmCmd.AddCommand(newVMStopCommand())
	vmCmd.AddCommand(newVMStatusCommand())
	vmCmd.AddCommand(newVMListCommand())
	vmCmd.AddCommand(newVMLogsCommand())
	vmCmd.AddCommand(newVMBuildCommand())
	vmCmd.AddCommand(newVMExecCommand())
	vmCmd.AddCommand(newVMSnapshotCommand())

	return vmCmd
}

func newVMSnapshotCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "snapshot [name]",
		Short: "Save VM RAM snapshot for fast restore",
		RunE: func(cmd *cobra.Command, args []string) error {
			name := defaultVMName()
			if len(args) > 0 {
				name = args[0]
			}
			daemon := getDaemon()
			fmt.Printf("Saving snapshot of VM %s...\n", name)
			if err := daemon.Snapshot(name); err != nil {
				return err
			}
			fmt.Printf("VM %s snapshot saved\n", name)
			return nil
		},
	}
}

func newVMStartCommand() *cobra.Command {
	var (
		name       string
		memory     int64
		cpus       int
		arch       string
		initrdPath string
		diskSize   string
	)

	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start a VM",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			if name == "" {
				name = defaultVMName()
			}

			// 从配置或 flag 获取参数
			vmDef := cfg.GetVMDef(name)
			if !cmd.Flags().Changed("memory") {
				memory = vmDef.Memory
			}
			if !cmd.Flags().Changed("cpus") {
				cpus = vmDef.CPUs
			}
			if !cmd.Flags().Changed("arch") {
				arch = vmDef.Arch // 空字符串 = 当前主机架构
			}
			if !cmd.Flags().Changed("disk") && vmDef.DiskSize != "" {
				diskSize = vmDef.DiskSize
			}

			// 获取内核路径
			kmgr, err := kernel.NewManager(filepath.Join(config.BaseDir(), "kernels"))
			if err != nil {
				return err
			}

			kernelVer := kernel.DefaultVersion
			kernelPath, err := kmgr.GetKernelPath(kernelVer, arch)
			if err != nil {
				return fmt.Errorf("kernel %s not found for arch %s", kernelVer, resolvedArch(arch))
			}

			// 分配端口
			port := vmDef.Port
			if port == 0 || !agentPortAvailable(port) {
				port = nextAvailableAgentPort(cfg)
			}

			if initrdPath == "" {
				resolvedArch := arch
				if resolvedArch == "" {
					resolvedArch = goruntime.GOARCH
				}
				candidate := filepath.Join(config.BaseDir(), "initramfs", fmt.Sprintf("initramfs-%s-%s.img", kernelVer, resolvedArch))
				if _, err := os.Stat(candidate); err != nil {
					return fmt.Errorf("initramfs %s not found", candidate)
				}
				initrdPath = candidate
			}

			daemon := getDaemon()

			archLabel := arch
			if archLabel == "" {
				archLabel = "host"
			}
			fmt.Printf("Starting VM %s (kernel=%s, arch=%s, memory=%dMB, cpus=%d, port=%d)...\n",
				name, kernelVer, archLabel, memory, cpus, port)

			state, exited, err := daemon.Start(name, kernelPath, initrdPath, arch, memory, cpus, port, diskSize, currentRegistryPort())
			if err != nil {
				return err
			}

			// 保存 VM 定义到配置
			cfg.VMs[name] = &config.VMDef{
				Kernel:   kernelVer,
				Memory:   memory,
				CPUs:     cpus,
				Port:     port,
				DiskSize: diskSize,
				Arch:     arch,
			}
			config.Save(cfg)

			// 等待 Agent 就绪
			fmt.Printf("VM started (PID %d). Waiting for agent...\n", state.PID)
			if arch != "" && arch != goruntime.GOARCH {
				fmt.Printf("Cross-arch VM (%s on %s), this may take a while...\n", arch, goruntime.GOARCH)
			}

			// 最多等 2 秒检测 QEMU 是否立即崩溃
			select {
			case <-exited:
				fmt.Printf("VM %s process exited unexpectedly. Check logs: runtime vm logs %s\n", name, name)
				return nil
			case <-time.After(2 * time.Second):
			}

			client, conn, err := connectAgent(port)
			if err != nil {
				fmt.Printf("VM %s started but agent not responding. Check logs: runtime vm logs %s\n", name, name)
			} else {
				conn.Close()
				_ = client
				fmt.Printf("VM %s ready (agent on port %d)\n", name, port)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&name, "name", defaultVMName(), "VM name")
	cmd.Flags().Int64VarP(&memory, "memory", "m", 1024, "Memory in MB")
	cmd.Flags().IntVarP(&cpus, "cpus", "c", 2, "Number of CPUs")
	cmd.Flags().StringVar(&arch, "arch", "", "Architecture: amd64 or arm64 (default: host)")
	cmd.Flags().StringVar(&initrdPath, "initrd", "", "Path to initramfs image")
	cmd.Flags().StringVar(&diskSize, "disk", "8G", "Virtual disk size for containerd storage (e.g. 8G, 16G, 32G)")

	return cmd
}

func newVMStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop [name]",
		Short: "Stop a VM",
		RunE: func(cmd *cobra.Command, args []string) error {
			name := defaultVMName()
			if len(args) > 0 {
				name = args[0]
			}

			daemon := getDaemon()
			fmt.Printf("Stopping VM %s...\n", name)

			if err := daemon.Stop(name); err != nil {
				return err
			}

			fmt.Printf("VM %s stopped\n", name)
			return nil
		},
	}
}

func newVMStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status [name]",
		Short: "Show VM status",
		RunE: func(cmd *cobra.Command, args []string) error {
			name := defaultVMName()
			if len(args) > 0 {
				name = args[0]
			}

			daemon := getDaemon()

			// 如果指定了名称，只显示一个
			if len(args) > 0 {
				return showVMStatus(daemon, name)
			}

			// 没指定名称，显示所有 VM
			states := daemon.List()
			if len(states) == 0 {
				return showVMStatus(daemon, defaultVMName())
			}
			for i, s := range states {
				if i > 0 {
					fmt.Println("─────────────────────────────────")
				}
				showVMStatus(daemon, s.Name)
			}
			return nil
		},
	}
}

func showVMStatus(daemon *vmlib.Daemon, name string) error {
	state, err := daemon.GetState(name)
	if err != nil {
		fmt.Printf("VM %s: not running\n", name)
		return nil
	}

	status := "stopped"
	if daemon.IsRunning(name) {
		status = "running"
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "Name:\t%s\n", state.Name)
	fmt.Fprintf(w, "Status:\t%s\n", status)
	fmt.Fprintf(w, "Arch:\t%s\n", state.Arch)
	fmt.Fprintf(w, "PID:\t%d\n", state.PID)
	fmt.Fprintf(w, "Kernel:\t%s\n", state.Kernel)
	fmt.Fprintf(w, "Memory:\t%d MB\n", state.Memory)
	fmt.Fprintf(w, "CPUs:\t%d\n", state.CPUs)
	fmt.Fprintf(w, "Agent:\t127.0.0.1:%d\n", state.AgentPort)
	fmt.Fprintf(w, "Uptime:\t%s\n", state.Uptime())
	fmt.Fprintf(w, "Log:\t%s\n", state.LogFile)
	w.Flush()
	return nil
}

func newVMListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Short:   "List all VMs",
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, args []string) error {
			daemon := getDaemon()
			states := daemon.List()

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSTATUS\tARCH\tKERNEL\tMEMORY\tCPUs\tPORT\tPID\tUPTIME")

			for _, s := range states {
				status := "stopped"
				if daemon.IsRunning(s.Name) {
					status = "running"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%dMB\t%d\t%d\t%d\t%s\n",
					s.Name, status, s.Arch, s.Kernel, s.Memory, s.CPUs, s.AgentPort, s.PID, s.Uptime())
			}

			if len(states) == 0 {
				fmt.Fprintln(w, "(no VMs)")
			}

			w.Flush()
			return nil
		},
	}
}

func newVMLogsCommand() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [name]",
		Short: "Show VM logs",
		RunE: func(cmd *cobra.Command, args []string) error {
			name := defaultVMName()
			if len(args) > 0 {
				name = args[0]
			}

			daemon := getDaemon()
			state, err := daemon.GetState(name)
			if err != nil {
				return fmt.Errorf("VM %s not found", name)
			}

			var lines []string
			if follow {
				data, err := os.ReadFile(state.LogFile)
				if err != nil {
					return fmt.Errorf("read log: %w", err)
				}
				lines = splitLines(string(data))
			} else {
				var err error
				lines, err = readLastLogLines(state.LogFile, 50)
				if err != nil {
					return fmt.Errorf("read log: %w", err)
				}
			}
			for _, line := range lines {
				fmt.Println(line)
			}

			return nil
		},
	}
	cmd.Flags().BoolVarP(&follow, "all", "a", false, "Show all logs")
	return cmd
}

func readLastLogLines(path string, maxLines int) ([]string, error) {
	if maxLines <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if size == 0 {
		return nil, nil
	}

	const chunkSize int64 = 32 * 1024
	var (
		buf      []byte
		offset   = size
		newlines int
	)
	for offset > 0 && newlines <= maxLines {
		readSize := chunkSize
		if offset < readSize {
			readSize = offset
		}
		offset -= readSize

		chunk := make([]byte, readSize)
		if _, err := f.ReadAt(chunk, offset); err != nil && err != io.EOF {
			return nil, err
		}
		for _, b := range chunk {
			if b == '\n' {
				newlines++
			}
		}
		buf = append(chunk, buf...)
	}

	lines := splitLines(string(buf))
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return lines, nil
}

func splitLines(s string) []string {
	var lines []string
	for len(s) > 0 {
		i := 0
		for i < len(s) && s[i] != '\n' {
			i++
		}
		lines = append(lines, s[:i])
		if i < len(s) {
			i++
		}
		s = s[i:]
	}
	return lines
}

func newVMBuildCommand() *cobra.Command {
	var (
		arch         string
		forceRebuild bool
		noCacheBuild bool
	)

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build VM initramfs (guest-agent + containerd + Alpine rootfs)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}

			if arch == "" {
				vmDef := cfg.GetVMDef(defaultVMName())
				arch = vmDef.Arch
			}

			kernelVer := kernel.DefaultVersion
			resolvedArch := arch
			if resolvedArch == "" {
				resolvedArch = goruntime.GOARCH
			}
			outputPath := filepath.Join(config.BaseDir(), "initramfs", fmt.Sprintf("initramfs-%s-%s.img", kernelVer, resolvedArch))

			fmt.Fprintf(os.Stderr, "Building initramfs (kernel=%s, arch=%s)...\n", kernelVer, resolvedArch)

			if err := rootfs.Build(&rootfs.BuildConfig{
				Arch:          arch,
				KernelVersion: kernelVer,
				GuestAgentBin: embedded.GuestAgent(arch),
				OutputPath:    outputPath,
				ForceRebuild:  forceRebuild,
				NoCache:       noCacheBuild,
			}); err != nil {
				return err
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&arch, "arch", "", "Target architecture (default: host)")
	cmd.Flags().BoolVar(&forceRebuild, "force-rebuild", false, "Force rebuild even if initramfs exists")
	cmd.Flags().BoolVar(&noCacheBuild, "no-cache", false, "Don't use download cache")
	return cmd
}

func newVMExecCommand() *cobra.Command {
	return &cobra.Command{
		Use:                "exec [-it] [--name VM] COMMAND...",
		Short:              "Execute a command in the VM (not in a container)",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, rawArgs []string) error {
			vmName := defaultVMName()
			interactive := false
			var args []string
			for i := 0; i < len(rawArgs); i++ {
				switch rawArgs[i] {
				case "--name":
					if i+1 < len(rawArgs) {
						vmName = rawArgs[i+1]
						i++
					}
				case "-it", "-ti":
					interactive = true
				case "-h", "--help":
					return cmd.Help()
				default:
					args = append(args, rawArgs[i])
				}
			}

			if len(args) == 0 {
				return fmt.Errorf("command required")
			}

			agentPort, err := resolveVM(vmName)
			if err != nil {
				return err
			}

			client, conn, err := connectAgent(agentPort)
			if err != nil {
				return err
			}
			defer conn.Close()

			if interactive {
				exitCode, err := vmExecInteractive(context.Background(), client, args)
				if err != nil {
					return fmt.Errorf("vm exec failed: %v", err)
				}
				if exitCode != 0 {
					os.Exit(exitCode)
				}
				return nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := client.ExecInVM(ctx, &agentv1.ExecCommandRequest{
				Command: args,
			})
			if err != nil {
				return fmt.Errorf("vm exec failed: %v", err)
			}
			if resp.Stdout != "" {
				fmt.Print(resp.Stdout)
			}
			if resp.Stderr != "" {
				fmt.Fprint(os.Stderr, resp.Stderr)
			}
			if resp.ExitCode != 0 {
				os.Exit(int(resp.ExitCode))
			}
			return nil
		},
	}
}

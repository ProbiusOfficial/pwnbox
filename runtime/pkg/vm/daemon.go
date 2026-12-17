package vm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	gbconfig "pwnbox/runtime/pkg/config"
	"pwnbox/runtime/pkg/paths"
	sysprocess "pwnbox/runtime/pkg/sys/process"
	"pwnbox/runtime/pkg/vm/qemusetup"
)

// VMState VM 运行状态（持久化到磁盘）
type VMState struct {
	Name             string        `json:"name"`
	PID              int           `json:"pid"`
	Kernel           string        `json:"kernel"`
	KernelPath       string        `json:"kernel_path,omitempty"`
	InitrdPath       string        `json:"initrd_path,omitempty"`
	Arch             string        `json:"arch"`
	Memory           int64         `json:"memory"`
	CPUs             int           `json:"cpus"`
	AgentPort        int           `json:"agent_port"`
	AgentToken       string        `json:"agent_token,omitempty"`
	HostRegistryPort int           `json:"host_registry_port,omitempty"`
	QEMUBinary       string        `json:"qemu_binary,omitempty"`
	QEMUArgs         []string      `json:"qemu_args,omitempty"`
	QEMUAccel        string        `json:"qemu_accel,omitempty"`
	MonitorAddr      string        `json:"monitor_addr,omitempty"`
	StartedAt        time.Time     `json:"started_at"`
	LogFile          string        `json:"log_file"`
	DiskPath         string        `json:"disk_path,omitempty"`
	IdleTimeout      time.Duration `json:"idle_timeout"`
	LastActive       time.Time     `json:"last_active"`
}

// Daemon VM daemon 管理器
type Daemon struct {
	stateDir string // ~/.helloctf/vms/

	stateMu sync.RWMutex

	lifecycleMu sync.Mutex
	lifecycle   map[string]*sync.Mutex

	touchMu sync.Mutex
	touchAt map[string]time.Time // in-memory LastActive (debounced disk writes)
}

// OnVMTeardown 在 VM 停止、崩溃收割或过期状态被清理时回调（VM 名 + agent 端口），
// 供 daemon 进程清理该 VM 的缓存连接。由调用方按需赋值。
var OnVMTeardown func(name string, agentPort int)

var (
	daemonInstancesMu sync.Mutex
	daemonInstances   = map[string]*Daemon{}
)

func caseInsensitiveStatePlatform(goos string) bool {
	return goos == "windows" || goos == "darwin"
}

func vmStateKeyForGOOS(name, goos string) string {
	if caseInsensitiveStatePlatform(goos) {
		return strings.ToLower(name)
	}
	return name
}

func vmStateKey(name string) string {
	return vmStateKeyForGOOS(name, runtime.GOOS)
}

func VMStateKey(name string) string {
	return vmStateKey(name)
}

func sameVMName(a, b string) bool {
	if caseInsensitiveStatePlatform(runtime.GOOS) {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func sameStatePathForGOOS(a, b, goos string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if caseInsensitiveStatePlatform(goos) {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func sameStatePath(a, b string) bool {
	return sameStatePathForGOOS(a, b, runtime.GOOS)
}

func stateDirKeyForGOOS(stateDir, goos string) string {
	key, err := filepath.Abs(stateDir)
	if err != nil {
		key = filepath.Clean(stateDir)
	}
	if caseInsensitiveStatePlatform(goos) {
		key = strings.ToLower(key)
	}
	return key
}

func stateDirKey(stateDir string) string {
	return stateDirKeyForGOOS(stateDir, runtime.GOOS)
}

// NewDaemon 返回按 stateDir 复用的 daemon 单例：同一目录全进程共享一个实例，
// 避免每次调用都新起一个永不退出的 touchFlushLoop goroutine，
// 也避免多个实例各自 flushTouches→saveState 并发写同一 state JSON。
func NewDaemon(stateDir string) *Daemon {
	os.MkdirAll(stateDir, 0700)
	_ = os.Chmod(stateDir, 0700)
	key := stateDirKey(stateDir)
	daemonInstancesMu.Lock()
	defer daemonInstancesMu.Unlock()
	if d, ok := daemonInstances[key]; ok {
		return d
	}
	d := &Daemon{stateDir: stateDir}
	go d.touchFlushLoop()
	daemonInstances[key] = d
	return d
}

func (d *Daemon) lockVM(name string) (func(), error) {
	key := vmStateKey(name)
	d.lifecycleMu.Lock()
	if d.lifecycle == nil {
		d.lifecycle = make(map[string]*sync.Mutex)
	}
	lock := d.lifecycle[key]
	if lock == nil {
		lock = &sync.Mutex{}
		d.lifecycle[key] = lock
	}
	d.lifecycleMu.Unlock()

	lock.Lock()
	unlockFile, err := lockVMLifecycleFile(d.stateDir, name)
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		lock.Unlock()
	}, nil
}

func DefaultStateDir() string {
	return filepath.Join(gbconfig.BaseDir(), "vms")
}

func AgentTokenForPort(stateDir string, agentPort int) string {
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(stateDir, e.Name()))
		if err != nil {
			continue
		}
		var state VMState
		if err := json.Unmarshal(data, &state); err != nil {
			continue
		}
		if state.AgentPort == agentPort {
			return state.AgentToken
		}
	}
	return ""
}

// AgentTokenForPort 返回该 Daemon 对应 stateDir 中 agentPort 的 token。
func (d *Daemon) AgentTokenForPort(agentPort int) string {
	return AgentTokenForPort(d.stateDir, agentPort)
}

func writePrivateFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

func validateVMName(name string) error {
	if name == "" {
		return fmt.Errorf("VM name is required")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if i > 0 && (c == '-' || c == '_' || c == '.') {
			continue
		}
		return fmt.Errorf("invalid new VM name %q", name)
	}
	return nil
}

func validateExistingVMName(name string) error {
	if name == "" {
		return fmt.Errorf("VM name is required")
	}
	if name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsAny(name, "/\\") || strings.IndexByte(name, 0) >= 0 {
		return fmt.Errorf("invalid existing VM name %q", name)
	}
	return nil
}

func validateBootAsset(path, arch, kind string) error {
	target, err := paths.ParseArch(arch)
	if err != nil || target == "" {
		return fmt.Errorf("unsupported architecture %q", arch)
	}
	arch = target
	if strings.TrimSpace(path) == "" {
		if kind == "kernel" {
			return fmt.Errorf("kernel path is required")
		}
		return nil
	}
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return fmt.Errorf("%s %s not found", kind, path)
	}
	base := strings.ToLower(filepath.Base(path))
	for _, ext := range []string{".gz", ".xz", ".zst", ".bz2", ".img"} {
		base = strings.TrimSuffix(base, ext)
	}
	for _, suffix := range []string{"-amd64", "-arm64", "-x86_64", "-x64", "-aarch64"} {
		if strings.HasSuffix(base, suffix) && paths.NormalizeArch(strings.TrimPrefix(suffix, "-")) != arch {
			return fmt.Errorf("%s %s is for another architecture (want %s)", kind, path, arch)
		}
	}
	return nil
}

func (d *Daemon) containedPath(name, ext string) (string, error) {
	if err := validateExistingVMName(name); err != nil {
		return "", err
	}
	base, err := filepath.Abs(d.stateDir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(base, name+ext)
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return "", err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return "", fmt.Errorf("VM path escapes state directory: %s", name)
	}
	return path, nil
}

func (d *Daemon) pathInStateDir(path string) (string, bool) {
	base, err := filepath.Abs(d.stateDir)
	if err != nil {
		return "", false
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	relBase, relTarget := base, target
	if caseInsensitiveStatePlatform(runtime.GOOS) {
		relBase = strings.ToLower(relBase)
		relTarget = strings.ToLower(relTarget)
	}
	rel, err := filepath.Rel(relBase, relTarget)
	if err != nil {
		return "", false
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return "", false
	}
	return target, true
}

// Start 启动 VM daemon
// arch: "amd64" 或 "arm64"，空字符串表示使用当前主机架构
func (d *Daemon) Start(name, kernelPath, initrdPath, arch string, memory int64, cpus, agentPort int, diskSize string, hostRegistryPort int, idleTimeout ...time.Duration) (*VMState, <-chan struct{}, error) {
	if err := validateVMName(name); err != nil {
		return nil, nil, err
	}
	unlock, err := d.lockVM(name)
	if err != nil {
		return nil, nil, fmt.Errorf("lock VM %s: %w", name, err)
	}
	defer unlock()

	if state, err := d.GetState(name); err == nil {
		if d.isAlive(state.PID) {
			return nil, nil, fmt.Errorf("VM %s already running (PID %d)", name, state.PID)
		}
		d.teardownVMLocked(state)
	}

	// 确定架构；显式未知值不能回退到宿主架构。
	arch, err = paths.ResolveArch(arch)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve VM architecture: %w", err)
	}
	if err := validateBootAsset(kernelPath, arch, "kernel"); err != nil {
		return nil, nil, err
	}
	if err := validateBootAsset(initrdPath, arch, "initramfs"); err != nil {
		return nil, nil, err
	}

	// 确保 QEMU 可用（自动安装）
	qemuBin, err := qemusetup.EnsureQEMU(arch)
	if err != nil {
		return nil, nil, err
	}

	qemuAccel := chooseAccel(qemuBin, arch)

	// 若存在匹配快照则直接恢复，避免冷启动。
	if manifest, ok := d.shouldRestoreSnapshot(name, kernelPath, initrdPath, arch, memory, cpus, hostRegistryPort, qemuAccel); ok {
		return d.startRestoredVM(name, manifest, kernelPath, initrdPath, arch, memory, cpus, diskSize, hostRegistryPort, idleTimeout)
	}

	// 冷启动路径
	if diskSize == "" {
		diskSize = "8G"
	}
	agentToken, err := generateAgentToken()
	if err != nil {
		return nil, nil, err
	}
	tokenPath, err := d.containedPath(name, ".agent-token")
	if err != nil {
		return nil, nil, err
	}
	if err := writePrivateFile(tokenPath, []byte(agentToken)); err != nil {
		return nil, nil, fmt.Errorf("write agent token file: %w", err)
	}

	monitorAddr, err := d.allocateMonitorAddr(name)
	if err != nil {
		return nil, nil, fmt.Errorf("allocate monitor address: %w", err)
	}

	diskPath, err := d.prepareColdBootDisk(name, diskSize, arch, initrdPath)
	if err != nil {
		return nil, nil, err
	}

	args := buildQEMUBootArgs(qemuAccel, arch, memory, cpus, agentPort, hostRegistryPort, kernelPath, initrdPath, tokenPath, diskPath, monitorAddr)
	args = append(args, qemuBiosDirArgs(qemuBin)...)

	state, exited, err := d.runQEMU(name, qemuBin, args, qemuAccel, arch, memory, cpus, agentPort, agentToken, tokenPath, diskPath, monitorAddr, kernelPath, initrdPath, hostRegistryPort, true, idleTimeout)
	if err != nil {
		return nil, nil, err
	}
	return state, exited, nil
}

// startRestoredVM 从快照恢复 VM。
func (d *Daemon) startRestoredVM(name string, manifest *SnapshotManifest, kernelPath, initrdPath, arch string, memory int64, cpus int, diskSize string, hostRegistryPort int, idleTimeout []time.Duration) (*VMState, <-chan struct{}, error) {
	qemuBin, err := qemusetup.EnsureQEMU(arch)
	if err != nil {
		return nil, nil, err
	}

	qemuAccel := manifest.QEMUAccel

	// 复用快照中的 token、agent 端口与 host registry 端口。
	agentToken := manifest.AgentToken
	agentPort := manifest.AgentPort
	hostRegistryPort = manifest.HostRegistryPort

	tokenPath, err := d.containedPath(name, ".agent-token")
	if err != nil {
		return nil, nil, err
	}
	if err := writePrivateFile(tokenPath, []byte(agentToken)); err != nil {
		return nil, nil, fmt.Errorf("write agent token file: %w", err)
	}

	monitorAddr, err := d.allocateMonitorAddr(name)
	if err != nil {
		return nil, nil, fmt.Errorf("allocate monitor address: %w", err)
	}

	stateFile, snapDisk, err := d.snapshotArtifactPaths(name, manifest)
	if err != nil {
		return nil, nil, err
	}
	restoreDisk, err := d.restoreSnapshotDiskFrom(name, snapDisk, diskSize)
	if err != nil {
		return nil, nil, err
	}

	helper, err := snapshotHelperPath()
	if err != nil {
		return nil, nil, fmt.Errorf("snapshot helper path: %w", err)
	}
	incomingURI := buildIncomingURI(helper, stateFile)

	args := buildQEMUBootArgs(qemuAccel, arch, memory, cpus, agentPort, hostRegistryPort, kernelPath, initrdPath, tokenPath, restoreDisk, monitorAddr)
	args = append(args, qemuBiosDirArgs(qemuBin)...)
	args = insertIncomingArg(args, incomingURI)

	state, exited, err := d.runQEMU(name, qemuBin, args, qemuAccel, arch, memory, cpus, agentPort, agentToken, tokenPath, restoreDisk, monitorAddr, kernelPath, initrdPath, hostRegistryPort, false, idleTimeout)
	if err != nil {
		return nil, nil, err
	}
	return state, exited, nil
}

// runQEMU 启动 QEMU 进程并保存状态。
func (d *Daemon) runQEMU(name, qemuBin string, args []string, qemuAccel, arch string, memory int64, cpus, agentPort int, agentToken, tokenPath, diskPath, monitorAddr, kernelPath, initrdPath string, hostRegistryPort int, allowFallback bool, idleTimeout []time.Duration) (*VMState, <-chan struct{}, error) {
	logFile, err := d.containedPath(name, ".log")
	if err != nil {
		return nil, nil, err
	}

	logFd, err := openPrivateLogFile(logFile)
	if err != nil {
		return nil, nil, fmt.Errorf("create log file: %w", err)
	}
	_, _ = fmt.Fprintf(logFd, "QEMU binary: %s\n", qemuBin)
	_, _ = fmt.Fprintf(logFd, "QEMU accel: %s\n", qemuAccel)
	_, _ = fmt.Fprintf(logFd, "QEMU argv: %s\n\n", strings.Join(append([]string{qemuBin}, args...), " "))

	cmd := exec.Command(qemuBin, args...)
	cmd.Stdout = logFd
	cmd.Stderr = logFd
	cmd.SysProcAttr = sysprocess.DaemonAttr()
	var cmdWait <-chan error

	if err := cmd.Start(); err != nil {
		logFd.Close()
		if qemuAccel == "tcg" || !allowFallback {
			_ = os.Remove(tokenPath)
			return nil, nil, fmt.Errorf("start QEMU: %w", err)
		}
		fallbackArgs := qemuArgsWithAccel(args, "tcg")
		fallbackCmd, fallbackWait, fallbackErr := startQEMUFallback(qemuBin, fallbackArgs, logFile, qemuAccel, err)
		if fallbackErr != nil {
			_ = os.Remove(tokenPath)
			return nil, nil, fallbackErr
		}
		cmd = fallbackCmd
		cmdWait = fallbackWait
		args = fallbackArgs
		qemuAccel = "tcg"
	} else {
		logFd.Close()
		cmdWait = waitForQEMU(cmd)
		if allowFallback && qemuAccel != "tcg" && qemuExitedAfterAccelFailure(cmdWait, logFile) {
			fallbackArgs := qemuArgsWithAccel(args, "tcg")
			fallbackCmd, fallbackWait, fallbackErr := startQEMUFallback(qemuBin, fallbackArgs, logFile, qemuAccel, nil)
			if fallbackErr != nil {
				_ = os.Remove(tokenPath)
				return nil, nil, fallbackErr
			}
			cmd = fallbackCmd
			cmdWait = fallbackWait
			args = fallbackArgs
			qemuAccel = "tcg"
		}
	}

	state := &VMState{
		Name:             name,
		PID:              cmd.Process.Pid,
		Kernel:           filepath.Base(kernelPath),
		KernelPath:       kernelPath,
		InitrdPath:       initrdPath,
		Arch:             arch,
		Memory:           memory,
		CPUs:             cpus,
		AgentPort:        agentPort,
		AgentToken:       agentToken,
		HostRegistryPort: hostRegistryPort,
		QEMUBinary:       qemuBin,
		QEMUArgs:         append([]string(nil), args...),
		QEMUAccel:        qemuAccel,
		MonitorAddr:      monitorAddr,
		StartedAt:        time.Now(),
		LastActive:       time.Now(),
		LogFile:          logFile,
		DiskPath:         diskPath,
	}

	if len(idleTimeout) > 0 && idleTimeout[0] > 0 {
		state.IdleTimeout = idleTimeout[0]
	}

	if err := d.saveState(state); err != nil {
		_ = cmd.Process.Kill()
		_ = os.Remove(tokenPath)
		return nil, nil, fmt.Errorf("save state: %w", err)
	}

	instance := *state
	exited := make(chan struct{})
	go func() {
		<-cmdWait
		close(exited)
		d.teardownVM(&instance)
	}()

	if instance.IdleTimeout > 0 {
		go d.idleWatcher(&instance)
	}

	return state, exited, nil
}

// chooseAccel 根据环境与架构选择 QEMU 加速器。
func chooseAccel(qemuBin, arch string) string {
	if paths.NormalizeArch(arch) != paths.NormalizeArch(runtime.GOARCH) {
		return "tcg"
	}
	if forced := strings.ToLower(strings.TrimSpace(os.Getenv("PWNBOX_QEMU_ACCEL"))); forced != "" {
		if forced == "haxm" {
			forced = "hax"
		}
		return forced
	}
	return detectAccel(qemuBin)
}

// prepareColdBootDisk 创建或复用冷启动用的 qcow2 磁盘。
func (d *Daemon) prepareColdBootDisk(name, diskSize, arch, initrdPath string) (string, error) {
	diskPath, err := d.containedPath(name, ".qcow2")
	if err != nil {
		return "", err
	}
	qemuImg, imgErr := qemusetup.ResolveQEMUImgPath()
	if imgErr != nil {
		// 没有 qemu-img 时不创建磁盘，QEMU 参数里也不挂 drive。
		return "", nil
	}
	if os.Getenv("PWNBOX_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[vm] prepare disk: qemuImg=%q diskPath=%q size=%q\n", qemuImg, diskPath, diskSize)
	}
	reusable := false
	if _, statErr := os.Stat(diskPath); statErr == nil {
		if d.DiskReady(name) {
			reusable = qemuDiskUsable(qemuImg, diskPath)
		} else {
			fmt.Fprintf(os.Stderr, "[vm] resetting unfinished VM disk %s (no ready marker)\n", diskPath)
		}
	}
	if !reusable {
		if err := os.Remove(diskPath); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("remove stale disk %s: %w", diskPath, err)
		}
		d.ClearDiskReady(name)
		// 磁盘重建意味着之前保存的快照基盘已不可用，清理快照文件避免 stale restore。
		d.removeSnapshotFiles(name)
		if templatePath := templateDiskPath(arch, initrdPath); templatePath != "" {
			if err := createDiskFromTemplate(qemuImg, diskPath, templatePath, diskSize); err != nil {
				createCmd := exec.Command(qemuImg, "create", "-f", "qcow2", diskPath, diskSize)
				if out, err := createCmd.CombinedOutput(); err != nil {
					return "", fmt.Errorf("create disk: %s: %w", strings.TrimSpace(string(out)), err)
				}
			}
		} else {
			createCmd := exec.Command(qemuImg, "create", "-f", "qcow2", diskPath, diskSize)
			if out, err := createCmd.CombinedOutput(); err != nil {
				return "", fmt.Errorf("create disk: %s: %w", strings.TrimSpace(string(out)), err)
			}
		}
	}
	return diskPath, nil
}

// qemuBiosDirArgs 在 QEMU 可执行文件附近查找固件目录并显式传 -L。
// 随包分发的便携 QEMU 没有编译期前缀，缺 -L 时 QEMU 会报
// "could not load PC BIOS 'bios-256k.bin'"。装了系统级 QEMU 时这里
// 也能兜住非默认安装路径。查找顺序：PWNBOX_QEMU_BIOS > <bin>/../share/qemu
// > <bin>/../share > <bin>/share。
func qemuBiosDirArgs(qemuBin string) []string {
	return qemusetup.BIOSDirArgs(qemuBin)
}

// buildQEMUBootArgs 构造启动/恢复 VM 的 QEMU 参数（不含日志与 -incoming）。
func buildQEMUBootArgs(qemuAccel, arch string, memory int64, cpus, agentPort, hostRegistryPort int, kernelPath, initrdPath, tokenPath, diskPath, monitorAddr string) []string {
	arch = paths.NormalizeArch(arch)
	args := []string{"-nographic"}

	if arch == "arm64" {
		args = append(args, "-M", "virt")
	} else {
		args = append(args, "-machine", "q35")
	}

	args = append(args, "-accel", accelArg(qemuAccel))

	switch qemuAccel {
	case "tcg":
		args = append(args, "-cpu", "max")
	case "kvm", "hvf":
		args = append(args, "-cpu", "host")
	}

	consoleArg := "console=ttyS0 net.ifnames=0"
	if arch == "arm64" {
		consoleArg = "console=ttyAMA0 net.ifnames=0"
	}
	if hostRegistryPort > 0 {
		consoleArg += fmt.Sprintf(" gamebox.host_registry_port=%d", hostRegistryPort)
	}

	args = append(args,
		"-m", fmt.Sprintf("%d", memory),
		"-smp", fmt.Sprintf("%d", cpus),
		"-kernel", kernelPath,
		"-append", consoleArg,
		"-fw_cfg", fmt.Sprintf("name=opt/gamebox/agent_token,file=%s", tokenPath),
		"-netdev", buildUserNetDev(agentPort),
		"-device", "virtio-net-pci,netdev=net0",
		"-object", rngObjectArg(),
		"-device", "virtio-rng-pci,rng=rng0",
	)

	if initrdPath != "" {
		args = append(args, "-initrd", initrdPath)
	}

	if diskPath != "" {
		args = append(args, "-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,cache=writeback,discard=unmap,detect-zeroes=unmap", diskPath))
	}

	imgRoot := imageRoot()
	qemuBin, _ := qemusetup.ResolveQEMUPath(arch)
	if _, err := os.Stat(imgRoot); err == nil && qemuBin != "" && qemusetup.SupportsVirtio9p(qemuBin) {
		args = append(args,
			"-fsdev", fmt.Sprintf("local,id=imgfs,path=%s,security_model=none,readonly=on", imgRoot),
			"-device", "virtio-9p-pci,fsdev=imgfs,mount_tag=hostimages",
		)
	}

	args = append(args, qmpArgs(monitorAddr)...)
	return args
}

func waitForQEMU(cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	return done
}

func qemuExitedAfterAccelFailure(done <-chan error, logFile string) bool {
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		return false
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		return false
	}
	text := strings.ToLower(string(data))
	return strings.Contains(text, "failed to initialize") ||
		strings.Contains(text, "no accelerator found") ||
		strings.Contains(text, "accelerator not found") ||
		strings.Contains(text, "kvm:") ||
		strings.Contains(text, "hvf:") ||
		strings.Contains(text, "whpx:") ||
		strings.Contains(text, "hax:")
}

// accelArg 返回 -accel 参数值；TCG 显式开启多线程翻译（MTTCG）
func accelArg(accel string) string {
	if accel == "tcg" {
		return "tcg,thread=multi"
	}
	return accel
}

func qemuArgsWithAccel(args []string, accel string) []string {
	out := append([]string(nil), args...)
	replaced := false
	for i := 0; i+1 < len(out); i++ {
		if out[i] == "-accel" {
			out[i+1] = accelArg(accel)
			replaced = true
			break
		}
	}
	if !replaced {
		out = append(out, "-accel", accelArg(accel))
	}
	if accel == "tcg" {
		// 回退到 TCG 时 -cpu 必须是模拟模型（host 在 TCG 下不可用）
		replaced = false
		for i := 0; i+1 < len(out); i++ {
			if out[i] == "-cpu" {
				out[i+1] = "max"
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, "-cpu", "max")
		}
	}
	return out
}

func openPrivateLogFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func startQEMUFallback(qemuBin string, args []string, logFile string, failedAccel string, startErr error) (*exec.Cmd, <-chan error, error) {
	logFd, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open QEMU log for fallback: %w", err)
	}
	_ = logFd.Chmod(0o600)
	if startErr != nil {
		_, _ = fmt.Fprintf(logFd, "\nQEMU accel %s start failed: %v\n", failedAccel, startErr)
	}
	_, _ = fmt.Fprintf(logFd, "\nRetrying QEMU with accel: tcg\n")
	_, _ = fmt.Fprintf(logFd, "QEMU argv: %s\n\n", strings.Join(append([]string{qemuBin}, args...), " "))
	cmd := exec.Command(qemuBin, args...)
	cmd.Stdout = logFd
	cmd.Stderr = logFd
	cmd.SysProcAttr = sysprocess.DaemonAttr()
	if err := cmd.Start(); err != nil {
		logFd.Close()
		return nil, nil, fmt.Errorf("start QEMU with tcg fallback after %s failed: %w", failedAccel, err)
	}
	logFd.Close()
	return cmd, waitForQEMU(cmd), nil
}

// Stop 停止 VM
func (d *Daemon) Stop(name string) error {
	if err := validateExistingVMName(name); err != nil {
		return err
	}
	unlock, err := d.lockVM(name)
	if err != nil {
		return fmt.Errorf("lock VM %s: %w", name, err)
	}
	defer unlock()

	state, err := d.GetState(name)
	if err != nil {
		return fmt.Errorf("VM %s not found", name)
	}
	return d.stopVMLocked(state)
}

func (d *Daemon) stopVMLocked(state *VMState) error {
	if !d.qemuProcessMatchesState(state) {
		d.teardownVMLocked(state)
		return fmt.Errorf("VM %s not running (stale state cleaned)", state.Name)
	}

	// 直接终止 QEMU 会丢失 page cache（来宾刚写入的文件重启后内容为空）。
	// 因此先触发来宾 sync 并自行 poweroff，超时未退出时才回退到强制终止。
	d.gracefulGuestShutdown(state, 6*time.Second)
	if !d.isAlive(state.PID) {
		d.teardownVMLocked(state)
		return nil
	}
	if err := killProcess(state.PID); err != nil {
		return fmt.Errorf("stop VM %s: %w", state.Name, err)
	}
	if d.isAlive(state.PID) {
		return fmt.Errorf("stop VM %s: process %d is still running", state.Name, state.PID)
	}
	d.teardownVMLocked(state)
	return nil
}

func (d *Daemon) stopVMIfMatches(expected *VMState) error {
	if expected == nil {
		return nil
	}
	unlock, err := d.lockVM(expected.Name)
	if err != nil {
		return err
	}
	defer unlock()

	current, err := d.GetState(expected.Name)
	if err != nil || !sameVMIdentity(current, expected) {
		return nil
	}
	return d.stopVMLocked(current)
}

// gracefulGuestShutdown 通过 guest agent 先落盘再尝试干净关机。
// sync 是必须的：QEMU 被结束后未回写的数据会丢，文件大小留着但内容全 0。
func (d *Daemon) gracefulGuestShutdown(state *VMState, wait time.Duration) {
	if state == nil || state.AgentPort <= 0 {
		return
	}
	conn, err := DialGuestAgentWithToken(fmt.Sprintf("127.0.0.1:%d", state.AgentPort), state.AgentToken)
	if err != nil {
		return
	}
	defer conn.Close()
	client := agentv1.NewAgentServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = client.ExecInVM(ctx, &agentv1.ExecCommandRequest{Command: []string{"/bin/sh", "-c", "sync"}})
	// poweroff 会让 init 卸载文件系统并触发 QEMU 退出；失败也不影响后续硬杀。
	_, _ = client.ExecInVM(ctx, &agentv1.ExecCommandRequest{Command: []string{"/bin/sh", "-c", "nohup poweroff -f >/dev/null 2>&1 &"}})
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if !d.isAlive(state.PID) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// GetState 获取 VM 状态
func (d *Daemon) GetState(name string) (*VMState, error) {
	d.stateMu.RLock()
	defer d.stateMu.RUnlock()
	return d.getStateLocked(name)
}

func (d *Daemon) getStateLocked(name string) (*VMState, error) {
	path, err := d.containedPath(name, ".json")
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("VM %s not found", name)
	}

	var state VMState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// IsRunning 检查 VM 是否运行中
func (d *Daemon) IsRunning(name string) bool {
	if validateExistingVMName(name) != nil {
		return false
	}
	unlock, err := d.lockVM(name)
	if err != nil {
		return false
	}
	defer unlock()

	state, err := d.GetState(name)
	if err != nil {
		return false
	}
	alive := d.isAlive(state.PID)
	if !alive {
		d.teardownVMLocked(state) // 清理过期状态
	}
	return alive
}

// List 列出所有 VM
func (d *Daemon) List() []*VMState {
	entries, err := os.ReadDir(d.stateDir)
	if err != nil {
		return nil
	}

	var states []*VMState
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		state, err := d.GetState(name)
		if err != nil {
			continue
		}
		states = append(states, state)
	}
	return states
}

// GetAgentPort 获取 VM 的 Agent 端口（检查是否存活）
func (d *Daemon) GetAgentPort(name string) (int, error) {
	if err := validateExistingVMName(name); err != nil {
		return 0, err
	}
	unlock, err := d.lockVM(name)
	if err != nil {
		return 0, err
	}
	defer unlock()

	state, err := d.GetState(name)
	if err != nil {
		return 0, err
	}
	if !d.isAlive(state.PID) {
		d.teardownVMLocked(state)
		return 0, fmt.Errorf("VM %s not running", name)
	}
	return state.AgentPort, nil
}

func (d *Daemon) saveState(state *VMState) error {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	return d.saveStateLocked(state)
}

func (d *Daemon) saveStateLocked(state *VMState) error {
	path, err := d.containedPath(state.Name, ".json")
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	// 原子写：同目录 tmp + rename，并发/崩溃时读者只会看到完整旧内容或完整新内容，
	// 避免截断的 state JSON 让 GetState 失败后误判 VM 不存在。
	tmp, err := os.CreateTemp(d.stateDir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (d *Daemon) removeState(name string) {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	d.removeStateLocked(name)
}

func (d *Daemon) removeStateLocked(name string) {
	d.touchMu.Lock()
	if d.touchAt != nil {
		delete(d.touchAt, vmStateKey(name))
	}
	d.touchMu.Unlock()
	path, err := d.containedPath(name, ".json")
	if err == nil {
		_ = os.Remove(path)
	}
}

func (d *Daemon) cleanupRuntimeFiles(name string) {
	state, err := d.GetState(name)
	if err == nil {
		d.cleanupRuntimeFilesForState(state)
	}
}

func (d *Daemon) cleanupRuntimeFilesForState(state *VMState) {
	if state == nil {
		return
	}
	if state.LogFile != "" {
		if path, ok := d.pathInStateDir(state.LogFile); ok {
			_ = os.Remove(path)
		}
	}
	// 磁盘 (.qcow2) 保留，下次启动复用其中的 containerd 镜像，避免重新拉取。
	// 但只有上次初始化真正完成过（存在 .disk-ready 标记）才保留；中断的镜像导入
	// 可能留下大量未完成快照/内容，磁盘继续复用会越滚越大，直接丢弃重建。
	if !d.DiskReady(state.Name) {
		if path, err := d.containedPath(state.Name, ".qcow2"); err == nil {
			_ = os.Remove(path)
		}
		d.removeSnapshotFiles(state.Name)
	}
	for _, ext := range []string{".agent-token", ".log", ".monitor.sock", ".restore.qcow2"} {
		if path, err := d.containedPath(state.Name, ext); err == nil {
			_ = os.Remove(path)
		}
	}
}

// diskReadyExt 标记当前 VM 磁盘已完成过一次容器创建（工具链镜像已完整导入）。
// 初始化中途停止/崩溃时不写该标记，清理或下次启动会重建磁盘，避免半份镜像
// 数据在 qcow2 里反复累积。
const diskReadyExt = ".disk-ready"

func (d *Daemon) diskReadyPath(name string) (string, error) {
	return d.containedPath(name, diskReadyExt)
}

// DiskReady 判断 VM 磁盘是否处于可复用的就绪状态。
func (d *Daemon) DiskReady(name string) bool {
	path, err := d.diskReadyPath(name)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// MarkDiskReady 在容器创建/启动成功后标记磁盘可复用。
func (d *Daemon) MarkDiskReady(name string) error {
	path, err := d.diskReadyPath(name)
	if err != nil {
		return err
	}
	return writePrivateFile(path, []byte(time.Now().Format(time.RFC3339)+"\n"))
}

// ClearDiskReady 清除磁盘就绪标记（例如容器被删除重建），下次启动/停止会重建磁盘。
func (d *Daemon) ClearDiskReady(name string) {
	if path, err := d.diskReadyPath(name); err == nil {
		_ = os.Remove(path)
	}
}

func sameVMIdentity(a, b *VMState) bool {
	return a != nil && b != nil &&
		sameVMName(a.Name, b.Name) && a.PID == b.PID && a.AgentToken == b.AgentToken
}

// teardownVM 仅清理 expected 对应的 VM 实例，避免旧 watcher 删除同名新实例。
func (d *Daemon) teardownVM(expected *VMState) bool {
	if expected == nil || validateExistingVMName(expected.Name) != nil {
		return false
	}
	unlock, err := d.lockVM(expected.Name)
	if err != nil {
		return false
	}
	defer unlock()
	return d.teardownVMLocked(expected)
}

func (d *Daemon) teardownVMLocked(expected *VMState) bool {
	if expected == nil {
		return false
	}
	d.stateMu.Lock()
	current, err := d.getStateLocked(expected.Name)
	if err != nil || !sameVMIdentity(current, expected) {
		d.stateMu.Unlock()
		return false
	}
	d.cleanupRuntimeFilesForState(current)
	d.removeStateLocked(current.Name)
	d.stateMu.Unlock()

	if OnVMTeardown != nil {
		OnVMTeardown(current.Name, current.AgentPort)
	}
	return true
}

func (d *Daemon) stateMtime(name string) time.Time {
	d.stateMu.RLock()
	defer d.stateMu.RUnlock()
	path, err := d.containedPath(name, ".json")
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

const qemuPIDReuseTolerance = 10 * time.Second

// qemuProcessMatchesState 校验 state 中的 PID 仍指向本 VM 的 QEMU 进程，防止 PID 复用后误杀：
// 进程必须存活且名为 qemu-system-*；启动时间不早于 StartedAt（容差几秒），且不晚于 state 文件
// mtime（state 在 QEMU 启动后写入，复用 PID 的进程必然晚于原 QEMU 退出、即晚于最后一次 state 写入）。
func (d *Daemon) qemuProcessMatchesState(state *VMState) bool {
	if state == nil || !d.isAlive(state.PID) {
		return false
	}
	start, ok := sysprocess.ProcessStartTime(state.PID)
	if !ok {
		return false
	}
	if !state.StartedAt.IsZero() && start.Before(state.StartedAt.Add(-qemuPIDReuseTolerance)) {
		return false
	}
	if mtime := d.stateMtime(state.Name); !mtime.IsZero() && start.After(mtime.Add(qemuPIDReuseTolerance)) {
		return false
	}
	return true
}

func (d *Daemon) isAlive(pid int) bool {
	return isProcessAlive(pid) && !isZombieProcess(pid) && isQEMUProcess(pid)
}

func (d *Daemon) IsAlive(pid int) bool {
	return d.isAlive(pid)
}

// Uptime 返回 VM 运行时间
func (s *VMState) Uptime() string {
	d := time.Since(s.StartedAt)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// StatusStr 返回状态字符串
func (d *Daemon) StatusStr(name string) string {
	state, err := d.GetState(name)
	if err != nil {
		return "not found"
	}
	if d.isAlive(state.PID) {
		return "running"
	}
	return "stopped"
}

// buildUserNetDev builds QEMU user netdev string with the agent gRPC hostfwd.
func buildUserNetDev(agentPort int) string {
	return fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-10.0.2.15:9090", agentPort)
}

// templateDiskPath 返回与当前 initramfs 版本和架构匹配的预烘焙模板磁盘路径；不存在时返回空字符串。
func templateDiskPath(arch, initrdPath string) string {
	version := rootfsVersionFromInitrd(initrdPath)
	if version == "" || arch == "" {
		return ""
	}
	dir := filepath.Join(gbconfig.BaseDir(), "templates")
	name := fmt.Sprintf("template-%s-%s.qcow2", version, arch)
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// rootfsVersionFromInitrd 从 initramfs 的 build-version 侧车文件读取 rootfs 版本。
func rootfsVersionFromInitrd(initrdPath string) string {
	if initrdPath == "" {
		return ""
	}
	data, err := os.ReadFile(initrdPath + ".build-version")
	if err != nil {
		return ""
	}
	var stamp struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &stamp); err != nil {
		return ""
	}
	return strings.TrimSpace(stamp.Version)
}

// createDiskFromTemplate 基于预烘焙模板创建 qcow2 磁盘；优先使用 backing file（COW，瞬时完成），
// 失败时完整复制模板，避免依赖模板路径稳定性。
func createDiskFromTemplate(qemuImg, diskPath, templatePath, diskSize string) error {
	if runtime.GOOS == "windows" {
		// Windows 下 qemu-img 解析反斜杠 backing 路径容易出错，统一用正斜杠
		templatePath = filepath.ToSlash(templatePath)
	}
	createCmd := exec.Command(qemuImg, "create", "-f", "qcow2", "-b", templatePath, "-F", "qcow2", diskPath, diskSize)
	createCmd.SysProcAttr = sysprocess.DaemonAttr()
	if out, err := createCmd.CombinedOutput(); err == nil {
		return nil
	} else {
		backErr := fmt.Errorf("qemu-img create backing file failed: %s: %w", strings.TrimSpace(string(out)), err)
		_ = os.Remove(diskPath)
		cpCmd := exec.Command(qemuImg, "convert", "-f", "qcow2", "-O", "qcow2", templatePath, diskPath)
		cpCmd.SysProcAttr = sysprocess.DaemonAttr()
		if out2, err2 := cpCmd.CombinedOutput(); err2 != nil {
			_ = os.Remove(diskPath)
			return fmt.Errorf("%v; copy template failed: %s: %w", backErr, strings.TrimSpace(string(out2)), err2)
		}
	}
	return nil
}

// qemuDiskUsable 判断已有 qcow2 是否可直接复用；发现一致性错误（脏标记、refcount）时先自动修复
func qemuDiskUsable(qemuImg, diskPath string) bool {
	infoOK := runQEMUImg(qemuImg, "info", diskPath)
	if os.Getenv("PWNBOX_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[vm] qemu-img info %q -> %v\n", diskPath, infoOK)
	}
	if !infoOK {
		return false
	}
	checkOK := runQEMUImg(qemuImg, "check", diskPath)
	if os.Getenv("PWNBOX_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[vm] qemu-img check %q -> %v\n", diskPath, checkOK)
	}
	if checkOK {
		return true
	}
	repairOK := runQEMUImg(qemuImg, "check", "-r", "all", diskPath)
	if os.Getenv("PWNBOX_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "[vm] qemu-img check -r all %q -> %v\n", diskPath, repairOK)
	}
	return repairOK
}

func runQEMUImg(qemuImg string, args ...string) bool {
	cmd := exec.Command(qemuImg, args...)
	cmd.SysProcAttr = sysprocess.DaemonAttr()
	return cmd.Run() == nil
}

// Touch 更新 VM 最后活跃时间（仅内存；周期性刷盘以降低 JSON 写频率）
func (d *Daemon) Touch(name string) {
	d.touchMu.Lock()
	if d.touchAt == nil {
		d.touchAt = make(map[string]time.Time)
	}
	d.touchAt[vmStateKey(name)] = time.Now()
	d.touchMu.Unlock()
}

func (d *Daemon) touchFlushLoop() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		d.flushTouches()
	}
}

func (d *Daemon) flushTouches() {
	d.touchMu.Lock()
	snapshot := make(map[string]time.Time, len(d.touchAt))
	for n, t := range d.touchAt {
		snapshot[n] = t
	}
	d.touchMu.Unlock()

	var dead []string
	for name, t := range snapshot {
		unlock, err := d.lockVM(name)
		if err != nil {
			continue
		}
		state, err := d.GetState(name)
		if err != nil || !d.isAlive(state.PID) {
			dead = append(dead, name)
			unlock()
			continue
		}
		if t.After(state.LastActive) {
			state.LastActive = t
			_ = d.saveState(state)
		}
		unlock()
	}

	if len(dead) > 0 {
		d.touchMu.Lock()
		for _, name := range dead {
			delete(d.touchAt, name)
		}
		d.touchMu.Unlock()
	}
}

func (d *Daemon) effectiveLastActive(name string, disk time.Time) time.Time {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	if t, ok := d.touchAt[vmStateKey(name)]; ok && t.After(disk) {
		return t
	}
	return disk
}

// idleWatcher 后台检查 VM 空闲超时
func (d *Daemon) idleWatcher(owner *VMState) {
	if owner == nil {
		return
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		state, err := d.GetState(owner.Name)
		if err != nil || !sameVMIdentity(state, owner) || !d.isAlive(state.PID) {
			return
		}

		last := d.effectiveLastActive(owner.Name, state.LastActive)
		idle := time.Since(last)
		if idle >= owner.IdleTimeout {
			if guestHasRunningContainers(state.AgentPort, state.AgentToken) {
				continue
			}
			fmt.Printf("[idle-watcher] VM %s idle for %v, stopping...\n", owner.Name, idle.Round(time.Second))
			_ = d.stopVMIfMatches(owner)
			return
		}
	}
}

// guestHasRunningContainers 向 Guest Agent 查询是否仍有运行中容器。
// 无法连接或 RPC 失败时返回 true，避免在无法确认负载时误关 VM。
func guestHasRunningContainers(agentPort int, token string) bool {
	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	conn, err := DialGuestAgentWithToken(addr, token)
	if err != nil {
		return true
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := agentv1.NewAgentServiceClient(conn)
	if _, err := client.Ping(ctx, &agentv1.PingRequest{}); err != nil {
		return true
	}
	resp, err := client.ListContainers(ctx, &agentv1.ListContainersRequest{})
	if err != nil || resp == nil {
		return true
	}
	if strings.TrimSpace(resp.GetError()) != "" {
		return true
	}
	for _, c := range resp.GetContainers() {
		if strings.EqualFold(strings.TrimSpace(c.GetStatus()), "running") {
			return true
		}
	}
	return false
}

func generateAgentToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate agent token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

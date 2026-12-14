package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	agentv1 "pwnbox/runtime/api/agent/v1"
	gbconfig "pwnbox/runtime/pkg/config"
	sysprocess "pwnbox/runtime/pkg/sys/process"
	"pwnbox/runtime/pkg/vm/qemusetup"
)

const (
	snapshotManifestExt  = ".snapshot.json"
	snapshotStateExt     = ".snapshot.zst"
	snapshotDiskExt      = ".snap.qcow2"
	restoreDiskExt       = ".restore.qcow2"
	snapshotMigrateLimit = 10 * time.Minute
	snapshotQuitLimit    = 10 * time.Second
	snapshotExitPoll     = 100 * time.Millisecond
)

// SnapshotManifest 保存快照时的 VM 配置，用于恢复前校验。
type SnapshotManifest struct {
	Name             string    `json:"name"`
	Kernel           string    `json:"kernel"`
	Initrd           string    `json:"initrd"`
	Arch             string    `json:"arch"`
	Memory           int64     `json:"memory"`
	CPUs             int       `json:"cpus"`
	QEMUAccel        string    `json:"qemu_accel"`
	AgentToken       string    `json:"agent_token"`
	AgentPort        int       `json:"agent_port"`
	HostRegistryPort int       `json:"host_registry_port"`
	DiskPath         string    `json:"disk_path"`
	SnapshotDisk     string    `json:"snapshot_disk"`
	InitrdVersion    string    `json:"initrd_version"`
	CreatedAt        time.Time `json:"created_at"`
}

// snapshotHelperPath 返回用于 exec: 迁移管道的程序路径，默认为自己。
// 测试可以覆盖此变量，避免依赖 runtime 二进制。
var snapshotHelperPath = os.Executable

type snapshotQMP interface {
	execute(cmd string, args map[string]any) (map[string]any, error)
	waitForMigrate(timeout time.Duration) error
}

// Snapshot 把运行中的 VM 完整状态（RAM+设备）保存为快照文件并停止 VM。
// 迁移完成后会把当时的 qcow2 磁盘复制为 <name>.snap.qcow2，作为恢复时的只读基盘。
func (d *Daemon) Snapshot(name string) error {
	if err := validateVMName(name); err != nil {
		return err
	}
	unlock := d.lockVM(name)
	defer unlock()

	state, err := d.GetState(name)
	if err != nil {
		return err
	}
	if !d.qemuProcessMatchesState(state) {
		return fmt.Errorf("VM %s not running", name)
	}
	if state.DiskPath == "" {
		return fmt.Errorf("VM %s has no disk path", name)
	}

	helper, err := snapshotHelperPath()
	if err != nil {
		return fmt.Errorf("snapshot helper path: %w", err)
	}
	stateFile, err := d.containedPath(name, snapshotStateExt)
	if err != nil {
		return err
	}
	snapDisk, err := d.containedPath(name, snapshotDiskExt)
	if err != nil {
		return err
	}
	qemuImg, err := qemusetup.ResolveQEMUImgPath()
	if err != nil {
		return fmt.Errorf("qemu-img not found: %w", err)
	}

	// 确认 agent 仍可用，避免在 guest 未就绪时迁移。
	if err := pingAgent(state.AgentPort, state.AgentToken, 5*time.Second); err != nil {
		return fmt.Errorf("guest agent not ready: %w", err)
	}

	qmp, err := d.connectQMP(state.MonitorAddr)
	if err != nil {
		return err
	}
	defer qmp.close()

	uri := "exec:" + execURICommand(helper, "__snapshot-pipe-out", stateFile)
	if err := migrateSnapshotState(qmp, uri, func() error {
		return waitForExit(snapshotQuitLimit, snapshotExitPoll, func() bool {
			return isProcessAlive(state.PID) && !isZombieProcess(state.PID)
		})
	}); err != nil {
		return err
	}

	// QEMU 已确认退出，复制快照时刻的磁盘作为只读基盘。
	if err := os.Remove(snapDisk); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale snapshot disk: %w", err)
	}
	copyCmd := exec.Command(qemuImg, "convert", "-f", "qcow2", "-O", "qcow2", state.DiskPath, snapDisk)
	copyCmd.SysProcAttr = sysprocess.DaemonAttr()
	if out, err := copyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy snapshot disk: %s: %w", strings.TrimSpace(string(out)), err)
	}

	manifest := SnapshotManifest{
		Name:             state.Name,
		Kernel:           state.KernelPath,
		Initrd:           state.InitrdPath,
		Arch:             state.Arch,
		Memory:           state.Memory,
		CPUs:             state.CPUs,
		QEMUAccel:        state.QEMUAccel,
		AgentToken:       state.AgentToken,
		AgentPort:        state.AgentPort,
		HostRegistryPort: state.HostRegistryPort,
		DiskPath:         state.DiskPath,
		SnapshotDisk:     snapDisk,
		InitrdVersion:    rootfsVersionFromInitrd(state.InitrdPath),
		CreatedAt:        time.Now(),
	}
	if err := d.writeSnapshotManifest(name, &manifest); err != nil {
		return fmt.Errorf("write snapshot manifest: %w", err)
	}

	// 清理运行时文件，保留 qcow2 基盘与快照文件。
	d.teardownVMLocked(state)
	if p, err := d.containedPath(name, restoreDiskExt); err == nil {
		_ = os.Remove(p)
	}
	return nil
}

func migrateSnapshotState(qmp snapshotQMP, uri string, waitForExit func() error) (retErr error) {
	if _, err := qmp.execute("stop", nil); err != nil {
		return fmt.Errorf("qmp stop: %w", err)
	}
	resume := true
	defer func() {
		if !resume {
			return
		}
		if _, err := qmp.execute("cont", nil); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("qmp cont: %w", err))
		}
	}()

	// 启用压缩能力，减少状态文件体积；失败也不阻断迁移。
	_, _ = qmp.execute("migrate-set-capabilities", map[string]any{
		"capabilities": []map[string]any{
			{"capability": "compress", "state": true},
		},
	})
	if _, err := qmp.execute("migrate", map[string]any{"uri": uri}); err != nil {
		return fmt.Errorf("qmp migrate: %w", err)
	}
	if err := qmp.waitForMigrate(snapshotMigrateLimit); err != nil {
		return fmt.Errorf("migrate wait: %w", err)
	}
	if _, err := qmp.execute("quit", nil); err != nil {
		return fmt.Errorf("qmp quit: %w", err)
	}
	if err := waitForExit(); err != nil {
		return fmt.Errorf("wait for QEMU exit: %w", err)
	}
	resume = false
	return nil
}

func waitForExit(timeout, poll time.Duration, alive func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if !alive() {
			return nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("process is still running after %v", timeout)
		}
		if poll <= 0 || poll > remaining {
			poll = remaining
		}
		time.Sleep(poll)
	}
}

// connectQMP 根据 MonitorAddr 的协议连接到 QMP。
func (d *Daemon) connectQMP(monitorAddr string) (*qmpClient, error) {
	if monitorAddr == "" {
		return nil, fmt.Errorf("VM has no monitor address")
	}
	var conn net.Conn
	var err error
	dialer := net.Dialer{Timeout: qmpDialTimeout}
	if strings.HasPrefix(monitorAddr, "tcp:") {
		addr := strings.TrimPrefix(monitorAddr, "tcp:")
		conn, err = dialer.Dial("tcp", addr)
	} else if strings.HasPrefix(monitorAddr, "unix:") {
		addr := strings.TrimPrefix(monitorAddr, "unix:")
		conn, err = dialer.Dial("unix", addr)
	} else {
		return nil, fmt.Errorf("unsupported monitor address %q", monitorAddr)
	}
	if err != nil {
		return nil, fmt.Errorf("dial monitor %s: %w", monitorAddr, err)
	}
	qmp, err := newQMPClient(conn)
	if err != nil {
		return nil, err
	}
	return qmp, nil
}

// pingAgent 通过 gRPC Ping 确认 guest agent 可用。
func pingAgent(agentPort int, token string, timeout time.Duration) error {
	addr := fmt.Sprintf("127.0.0.1:%d", agentPort)
	conn, err := DialGuestAgentWithToken(addr, token)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err = agentv1.NewAgentServiceClient(conn).Ping(ctx, &agentv1.PingRequest{})
	return err
}

// execURICommand 把参数组合成 QEMU exec: URI 使用的宿主 shell 命令。
func execURICommand(args ...string) string {
	return execURICommandForOS(runtime.GOOS, args...)
}

func execURICommandForOS(goos string, args ...string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if goos == "windows" {
			if i == 0 {
				quoted[i] = windowsShellCommand(arg)
			} else {
				quoted[i] = windowsShellArg(arg)
			}
			continue
		}
		quoted[i] = unixShellArg(arg)
	}
	return strings.Join(quoted, " ")
}

func unixShellArg(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("_@%+=:,./-", r))
	}) == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func windowsShellCommand(s string) string {
	return escapeCmdMeta(s)
}

func windowsShellArg(s string) string {
	var quoted strings.Builder
	quoted.Grow(len(s) + 2)
	quoted.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			backslashes++
		case '"':
			quoted.WriteString(strings.Repeat("\\", backslashes*2+1))
			quoted.WriteByte('"')
			backslashes = 0
		default:
			quoted.WriteString(strings.Repeat("\\", backslashes))
			quoted.WriteByte(s[i])
			backslashes = 0
		}
	}
	quoted.WriteString(strings.Repeat("\\", backslashes*2))
	quoted.WriteByte('"')
	return escapeCmdMeta(quoted.String())
}

func escapeCmdMeta(s string) string {
	var escaped strings.Builder
	escaped.Grow(len(s))
	for _, r := range s {
		if strings.ContainsRune("()[]%!^\"`<>&|;, *?", r) {
			escaped.WriteByte('^')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}

// allocateMonitorAddr 为 QMP 监控通道分配地址：Unix 用域套接字，Windows 用 loopback TCP。
func (d *Daemon) allocateMonitorAddr(name string) (string, error) {
	if runtime.GOOS == "windows" {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
		port := lis.Addr().(*net.TCPAddr).Port
		_ = lis.Close()
		return fmt.Sprintf("tcp:127.0.0.1:%d", port), nil
	}
	p, err := d.containedPath(name, ".monitor.sock")
	if err != nil {
		return "", err
	}
	_ = os.Remove(p)
	return fmt.Sprintf("unix:%s", p), nil
}

// qmpArgs 返回 -qmp 参数列表。
func qmpArgs(monitorAddr string) []string {
	if strings.HasPrefix(monitorAddr, "tcp:") {
		addr := strings.TrimPrefix(monitorAddr, "tcp:")
		return []string{"-qmp", fmt.Sprintf("tcp:%s,server=on,wait=off", addr)}
	}
	addr := strings.TrimPrefix(monitorAddr, "unix:")
	return []string{"-qmp", fmt.Sprintf("unix:%s,server=on,wait=off", addr)}
}

// snapshotManifestPath 返回快照清单路径。
func (d *Daemon) snapshotManifestPath(name string) (string, error) {
	return d.containedPath(name, snapshotManifestExt)
}

// loadSnapshotManifest 读取快照清单。
func (d *Daemon) loadSnapshotManifest(name string) (*SnapshotManifest, error) {
	path, err := d.snapshotManifestPath(name)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m SnapshotManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// writeSnapshotManifest 写入快照清单。
func (d *Daemon) writeSnapshotManifest(name string, m *SnapshotManifest) error {
	path, err := d.snapshotManifestPath(name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateFile(path, data)
}

// removeSnapshotFiles 删除该 VM 的所有快照文件。
func (d *Daemon) removeSnapshotFiles(name string) {
	for _, ext := range []string{snapshotManifestExt, snapshotStateExt, snapshotDiskExt, restoreDiskExt} {
		if p, err := d.containedPath(name, ext); err == nil {
			_ = os.Remove(p)
		}
	}
}

// snapshotStatePath 返回快照状态文件路径。
func (d *Daemon) snapshotStatePath(name string) (string, error) {
	return d.containedPath(name, snapshotStateExt)
}

// buildIncomingURI 构造恢复时使用的 exec: 迁移 URI。
func buildIncomingURI(helper, stateFile string) string {
	return "exec:" + execURICommand(helper, "__snapshot-pipe-in", stateFile)
}

// restoreSnapshotDisk 创建用于恢复的全新 COW 覆盖层，基于快照时刻的磁盘。
func (d *Daemon) restoreSnapshotDisk(name, diskSize string) (string, error) {
	qemuImg, err := qemusetup.ResolveQEMUImgPath()
	if err != nil {
		return "", fmt.Errorf("qemu-img not found: %w", err)
	}
	snapDisk, err := d.containedPath(name, snapshotDiskExt)
	if err != nil {
		return "", err
	}
	restoreDisk, err := d.containedPath(name, restoreDiskExt)
	if err != nil {
		return "", err
	}
	if diskSize == "" {
		diskSize = "8G"
	}
	_ = os.Remove(restoreDisk)
	createCmd := exec.Command(qemuImg, "create", "-f", "qcow2", "-b", snapDisk, "-F", "qcow2", restoreDisk, diskSize)
	createCmd.SysProcAttr = sysprocess.DaemonAttr()
	if out, err := createCmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("create restore disk: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return restoreDisk, nil
}

// shouldRestoreSnapshot 检查快照是否存在且配置未变更。
func (d *Daemon) shouldRestoreSnapshot(name, kernelPath, initrdPath, arch string, memory int64, cpus int, hostRegistryPort int, accel string) (*SnapshotManifest, bool) {
	manifest, err := d.loadSnapshotManifest(name)
	if err != nil {
		return nil, false
	}
	stateFile, err := d.snapshotStatePath(name)
	if err != nil {
		d.removeSnapshotFiles(name)
		return nil, false
	}
	if _, err := os.Stat(stateFile); err != nil {
		d.removeSnapshotFiles(name)
		return nil, false
	}
	snapDisk, err := d.containedPath(name, snapshotDiskExt)
	if err != nil {
		d.removeSnapshotFiles(name)
		return nil, false
	}
	if _, err := os.Stat(snapDisk); err != nil {
		d.removeSnapshotFiles(name)
		return nil, false
	}

	if !snapshotManifestMatches(manifest, kernelPath, initrdPath, arch, memory, cpus, hostRegistryPort, accel) {
		d.removeSnapshotFiles(name)
		return nil, false
	}

	qemuImg, err := qemusetup.ResolveQEMUImgPath()
	if err == nil {
		checkCmd := exec.Command(qemuImg, "check", snapDisk)
		checkCmd.SysProcAttr = sysprocess.DaemonAttr()
		if checkCmd.Run() != nil {
			d.removeSnapshotFiles(name)
			return nil, false
		}
	}

	return manifest, true
}

// snapshotManifestMatches 校验快照清单与当前配置是否一致。
func snapshotManifestMatches(m *SnapshotManifest, kernelPath, initrdPath, arch string, memory int64, cpus, hostRegistryPort int, accel string) bool {
	if m == nil {
		return false
	}
	return m.Kernel == kernelPath &&
		m.Initrd == initrdPath &&
		m.InitrdVersion == rootfsVersionFromInitrd(initrdPath) &&
		m.Arch == arch &&
		m.Memory == memory &&
		m.CPUs == cpus &&
		m.HostRegistryPort == hostRegistryPort &&
		m.QEMUAccel == accel
}

// insertIncomingArg 在标准参数中插入 -incoming 选项。
func insertIncomingArg(args []string, uri string) []string {
	out := append([]string(nil), args...)
	// 插到 -m 之前，保证在机器初始化参数之后、设备之前。
	idx := len(out)
	for i, a := range out {
		if a == "-m" {
			idx = i
			break
		}
	}
	out = append(out[:idx], append([]string{"-incoming", uri}, out[idx:]...)...)
	return out
}

// imageRoot 返回 host 镜像目录路径。
func imageRoot() string {
	return filepath.Join(gbconfig.BaseDir(), "images")
}

package vm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	Generation       string    `json:"generation,omitempty"`
	SnapshotState    string    `json:"snapshot_state,omitempty"`
	SnapshotDisk     string    `json:"snapshot_disk"`
	InitrdVersion    string    `json:"initrd_version"`
	CreatedAt        time.Time `json:"created_at"`
}

// snapshotHelperPath 返回用于 exec: 迁移管道的程序路径，默认为自己。
// 测试可以覆盖此变量，避免依赖 runtime 二进制。
var snapshotHelperPath = os.Executable
var snapshotManifestRename = os.Rename

type snapshotQMP interface {
	execute(cmd string, args map[string]any) (map[string]any, error)
	waitForMigrate(timeout time.Duration) error
}

func validSnapshotGeneration(generation string) bool {
	if len(generation) != 64 || strings.ToLower(generation) != generation {
		return false
	}
	_, err := hex.DecodeString(generation)
	return err == nil
}

func (d *Daemon) snapshotGenerationDir(name string, create bool) (string, error) {
	base, err := filepath.Abs(d.stateDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(vmStateKey(name)))
	dir := filepath.Join(base, "snapshots", hex.EncodeToString(sum[:]))
	if _, ok := d.pathInStateDir(dir); !ok {
		return "", fmt.Errorf("snapshot directory escapes state directory")
	}
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		_ = os.Chmod(dir, 0o700)
	}
	return dir, nil
}

func (d *Daemon) snapshotGenerationPaths(name, generation string, createDir bool) (string, string, error) {
	if !validSnapshotGeneration(generation) {
		return "", "", fmt.Errorf("invalid snapshot generation %q", generation)
	}
	dir, err := d.snapshotGenerationDir(name, createDir)
	if err != nil {
		return "", "", err
	}
	statePath := filepath.Join(dir, generation+".state.zst")
	diskPath := filepath.Join(dir, generation+".disk.qcow2")
	if _, ok := d.pathInStateDir(statePath); !ok {
		return "", "", fmt.Errorf("snapshot state path escapes state directory")
	}
	if _, ok := d.pathInStateDir(diskPath); !ok {
		return "", "", fmt.Errorf("snapshot disk path escapes state directory")
	}
	return statePath, diskPath, nil
}

func (d *Daemon) snapshotArtifactPaths(name string, manifest *SnapshotManifest) (string, string, error) {
	if manifest == nil {
		return "", "", fmt.Errorf("snapshot manifest is nil")
	}
	if manifest.Name != "" && !sameVMName(manifest.Name, name) {
		return "", "", fmt.Errorf("snapshot manifest belongs to VM %q", manifest.Name)
	}
	if manifest.Generation == "" {
		statePath, err := d.snapshotStatePath(name)
		if err != nil {
			return "", "", err
		}
		diskPath, err := d.containedPath(name, snapshotDiskExt)
		if err != nil {
			return "", "", err
		}
		return statePath, diskPath, nil
	}
	statePath, diskPath, err := d.snapshotGenerationPaths(name, manifest.Generation, false)
	if err != nil {
		return "", "", err
	}
	if manifest.SnapshotState != "" && !sameStatePath(manifest.SnapshotState, statePath) {
		return "", "", fmt.Errorf("snapshot state path does not match generation")
	}
	if manifest.SnapshotDisk != "" && !sameStatePath(manifest.SnapshotDisk, diskPath) {
		return "", "", fmt.Errorf("snapshot disk path does not match generation")
	}
	return statePath, diskPath, nil
}

func (d *Daemon) cleanupSnapshotGenerations(name, keepGeneration string) {
	dir, err := d.snapshotGenerationDir(name, false)
	if err != nil {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		keep := keepGeneration != "" && (entry.Name() == keepGeneration+".state.zst" || entry.Name() == keepGeneration+".disk.qcow2")
		if !keep {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// Snapshot 把运行中的 VM 完整状态（RAM+设备）保存为同一代 generation artifacts 并停止 VM。
// manifest 最后原子提交，并指向该代 RAM 与只读 qcow2 基盘。
func (d *Daemon) Snapshot(name string) error {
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
	generation, err := generateAgentToken()
	if err != nil {
		return fmt.Errorf("generate snapshot generation: %w", err)
	}
	stateFile, snapDisk, err := d.snapshotGenerationPaths(name, generation, true)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(stateFile)
			_ = os.Remove(snapDisk)
		}
	}()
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
	if info, err := os.Stat(stateFile); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("snapshot state artifact is missing or empty")
	}
	_ = os.Chmod(stateFile, 0o600)

	// QEMU 已确认退出，复制快照时刻的磁盘作为只读基盘。
	if err := os.Remove(snapDisk); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale snapshot disk: %w", err)
	}
	copyCmd := exec.Command(qemuImg, "convert", "-f", "qcow2", "-O", "qcow2", state.DiskPath, snapDisk)
	copyCmd.SysProcAttr = sysprocess.DaemonAttr()
	if out, err := copyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("copy snapshot disk: %s: %w", strings.TrimSpace(string(out)), err)
	}
	if info, err := os.Stat(snapDisk); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("snapshot disk artifact is missing or empty")
	}
	_ = os.Chmod(snapDisk, 0o600)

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
		Generation:       generation,
		SnapshotState:    stateFile,
		SnapshotDisk:     snapDisk,
		InitrdVersion:    rootfsVersionFromInitrd(state.InitrdPath),
		CreatedAt:        time.Now(),
	}
	if err := d.writeSnapshotManifest(name, &manifest); err != nil {
		return fmt.Errorf("write snapshot manifest: %w", err)
	}
	committed = true
	for _, ext := range []string{snapshotStateExt, snapshotDiskExt} {
		if legacyPath, pathErr := d.containedPath(name, ext); pathErr == nil {
			_ = os.Remove(legacyPath)
		}
	}
	d.cleanupSnapshotGenerations(name, generation)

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

// writeSnapshotManifest 在同目录完成临时写入后原子替换清单。
func (d *Daemon) writeSnapshotManifest(name string, m *SnapshotManifest) error {
	path, err := d.snapshotManifestPath(name)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".snapshot-manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := snapshotManifestRename(tmpPath, path); err != nil {
		return err
	}
	return nil
}

// removeSnapshotFiles 删除该 VM 的所有快照文件。
func (d *Daemon) removeSnapshotFiles(name string) {
	for _, ext := range []string{snapshotManifestExt, snapshotStateExt, snapshotDiskExt, restoreDiskExt} {
		if p, err := d.containedPath(name, ext); err == nil {
			_ = os.Remove(p)
		}
	}
	if dir, err := d.snapshotGenerationDir(name, false); err == nil {
		_ = os.RemoveAll(dir)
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

// restoreSnapshotDisk 创建用于恢复的全新 COW 覆盖层，基于旧版固定路径快照。
func (d *Daemon) restoreSnapshotDisk(name, diskSize string) (string, error) {
	snapDisk, err := d.containedPath(name, snapshotDiskExt)
	if err != nil {
		return "", err
	}
	return d.restoreSnapshotDiskFrom(name, snapDisk, diskSize)
}

func (d *Daemon) restoreSnapshotDiskFrom(name, snapDisk, diskSize string) (string, error) {
	qemuImg, err := qemusetup.ResolveQEMUImgPath()
	if err != nil {
		return "", fmt.Errorf("qemu-img not found: %w", err)
	}
	if _, ok := d.pathInStateDir(snapDisk); !ok {
		return "", fmt.Errorf("snapshot disk is outside state directory")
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
	stateFile, snapDisk, err := d.snapshotArtifactPaths(name, manifest)
	if err != nil {
		d.removeSnapshotFiles(name)
		return nil, false
	}
	if info, err := os.Stat(stateFile); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		d.removeSnapshotFiles(name)
		return nil, false
	}
	if info, err := os.Stat(snapDisk); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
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

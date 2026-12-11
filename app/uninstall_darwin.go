//go:build darwin

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

const dataDirMarker = ".pwnbox-data"

var userConfigDir = os.UserConfigDir

// registerInstall 在数据目录写入与 Windows/Linux 同格式的归属标记。
// macOS 没有注册表卸载项，卸载预检靠设置文件 + 该标记确认数据目录归属。
func registerInstall(installDir, dataDir string) error {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return nil
	}
	if strings.TrimSpace(installDir) == "" {
		installDir = resolveInstallDir("")
	}
	if strings.TrimSpace(installDir) == "" {
		return errors.New("无法定位安装目录")
	}
	dataDir = filepath.Clean(dataDir)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	marker := fmt.Sprintf(`{"marker":"pwnbox-data","version":%q,"dataDir":%q,"installDir":%q,"updated":%q}`+"\n",
		appVersion, dataDir, filepath.Clean(installDir), time.Now().Format(time.RFC3339))
	return os.WriteFile(filepath.Join(dataDir, dataDirMarker), []byte(marker), 0o644)
}

func refreshRegistrationIfInstalled() {}

func syncInstallRegistration(dir, dataDir string) {
	_ = registerInstall(dir, dataDir)
}

func uninstallEntryExists() bool { return false }

// looksLikePwnboxData 判断目录是否确实是 pwnbox 的数据目录：
// 归属标记必须是普通文件，或 initramfs 必须是目录，同名普通文件不算证据。
func looksLikePwnboxData(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, dataDirMarker)); err == nil && st.Mode().IsRegular() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "initramfs")); err == nil && st.IsDir() {
		return true
	}
	return false
}

func userPwnboxDir() string {
	if dir, err := userConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "pwnbox")
	}
	return ""
}

func resolveInstallDir(dir string) string {
	if strings.TrimSpace(dir) != "" {
		return filepath.Clean(dir)
	}
	if dir := defaultInstallDir(); dir != "" {
		return dir
	}
	return ""
}

// canonicalPath 归一化路径并解析符号链接（如 macOS 的 /var → /private/var）。
// 目标尚不存在时向上解析最近的已存在祖先，保证新建路径也能正确比较。
func canonicalPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	var rest string
	for cur := abs; ; cur = filepath.Dir(cur) {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = filepath.Join(filepath.Base(cur), rest)
	}
}

// isInside 判断 child 是否在 parent 里面（含相等），比较前解析符号链接。
func isInside(parent, child string) bool {
	parent, child = canonicalPath(parent), canonicalPath(child)
	if parent == "" || child == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func protectedDataDirs() []string {
	dirs := []string{
		"/", "/Applications", "/Users", "/System", "/Library",
		"/usr", "/bin", "/sbin", "/etc", "/var", "/private", "/opt", "/tmp",
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		dirs = append(dirs,
			home,
			filepath.Join(home, "Library"),
			filepath.Join(home, "Library", "Application Support"),
			filepath.Join(home, "Applications"),
		)
	}
	if tmp := strings.TrimSpace(os.TempDir()); tmp != "" {
		dirs = append(dirs, tmp)
	}
	return dirs
}

// validatePurgeDataDir 删除数据目录前的安全闸：既要有 pwnbox 归属证据，
// 也不能是系统/用户根目录，或包含当前正在运行的 .app / 可执行文件。
func validatePurgeDataDir(dataDir string, runningTargets ...string) error {
	clean := canonicalPath(dataDir)
	if clean == "" || clean == "/" {
		return fmt.Errorf("拒绝删除无效数据目录：%s", dataDir)
	}
	for _, p := range protectedDataDirs() {
		if cp := canonicalPath(p); cp != "" && cp == clean {
			return fmt.Errorf("出于安全考虑，拒绝递归删除系统或用户公共目录：%s", clean)
		}
	}
	if !looksLikePwnboxData(clean) {
		return fmt.Errorf("未在该目录检测到 pwnbox 标记（%s 文件或 initramfs/ 目录），已中止：%s", dataDirMarker, clean)
	}
	for _, target := range runningTargets {
		ct := canonicalPath(target)
		if ct == "" {
			continue
		}
		if samePath(clean, ct) || isInside(clean, ct) {
			return fmt.Errorf("数据目录 %s 包含当前程序 %s，请先将程序移出该目录（或留空仅卸载程序），勿直接递归删除", clean, ct)
		}
	}
	return nil
}

func (a *App) UninstallPlan() UninstallPlan {
	bundle := appBundlePath()
	target := bundle
	if target == "" {
		target = installDir()
	}
	plan := UninstallPlan{
		InstallDir: target,
		Portable:   bundle == "",
	}
	if s := loadSettings(); strings.TrimSpace(s.DataDir) != "" {
		plan.DataDir = filepath.Clean(s.DataDir)
		plan.Source = "设置文件"
	} else {
		plan.DataDir = currentDataDir()
		plan.Source = "默认数据目录（设置中未单独指定）"
	}
	if isAppTranslocatedPath(bundle) {
		plan.Source += "；当前运行在 App Translocation 只读映像中，请先将 pwnbox.app 移出下载目录"
	}
	if plan.DataDir != "" {
		exe, _ := os.Executable()
		plan.Verified = looksLikePwnboxData(plan.DataDir)
		plan.Trusted = plan.Verified && validatePurgeDataDir(plan.DataDir, bundle, exe) == nil
		plan.DataInsideInstall = isInside(plan.InstallDir, plan.DataDir)
	}
	return plan
}

func (a *App) PickUninstallDataDir() (string, error) {
	dir, err := wailsRuntime.OpenDirectoryDialog(a.ctx, wailsRuntime.OpenDialogOptions{
		Title:                "选择 pwnbox 数据目录（含 initramfs / run / images 的那个目录）",
		DefaultDirectory:     existingDir(currentDataDir()),
		CanCreateDirectories: false,
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(dir), nil
}

// RunUninstaller 从设置页发起卸载：停沙箱 → 删数据目录（可选）→ 退出后删 .app（或裸二进制）。
// dataDir 为空表示只删程序、保留数据。
func (a *App) RunUninstaller(dataDir string) error {
	bundle := appBundlePath()
	exe, _ := os.Executable()
	target, isBundle, err := resolveUninstallTarget(bundle, exe)
	if err != nil {
		return err
	}

	dataDir = strings.TrimSpace(dataDir)
	purgeData := false
	if dataDir != "" {
		clean := canonicalPath(dataDir)
		if err := validatePurgeDataDir(clean, bundle, exe); err != nil {
			return err
		}
		purgeData, dataDir = true, clean
	}

	// 先优雅停容器与 VM，再优雅停 daemon，最后兜底清理本实例残留进程并等其真正退出。
	a.releaseSandbox()
	stopDaemonGracefully()
	stopSandboxProcesses()

	if purgeData {
		if err := removeDirWithRetry(dataDir, 5*time.Second); err != nil {
			return fmt.Errorf("删除数据目录失败（程序尚未删除，可重试）: %w", err)
		}
		cleanupUserConfigAfterPurge(dataDir)
	}

	if err := spawnUninstallCleanup(target, isBundle, os.Getpid()); err != nil {
		return fmt.Errorf("启动清理进程失败: %w", err)
	}
	go func() {
		// 给前端留出收到 IPC 响应的时间；清理脚本会等本进程真正退出后才删 .app。
		time.Sleep(200 * time.Millisecond)
		if a.ctx != nil {
			wailsRuntime.Quit(a.ctx)
		}
	}()
	return nil
}

func (a *App) AppVersion() string { return appVersion }

func handleUninstallArgs(args []string) (bool, int) { return false, 0 }

// resolveUninstallTarget 决定要删除的对象：
// .app 形态删除整个 bundle（先校验 bundle 身份与父目录可写性，避免删到一半才发现权限不够）；
// 裸二进制只删除可执行文件本身，绝不递归删除其所在目录（可能是 /usr/local/bin 等共享目录）。
func resolveUninstallTarget(bundle, exe string) (target string, isBundle bool, err error) {
	if strings.TrimSpace(bundle) != "" {
		if err := validateRemovableAppBundle(bundle); err != nil {
			return "", false, err
		}
		return canonicalPath(bundle), true, nil
	}
	if strings.TrimSpace(exe) == "" {
		return "", false, errors.New("无法定位当前程序路径")
	}
	cleanExe := canonicalPath(exe)
	if st, err := os.Stat(cleanExe); err != nil || !st.Mode().IsRegular() {
		return "", false, fmt.Errorf("当前程序不是普通文件，无法自动卸载：%s", cleanExe)
	}
	if isInside(os.TempDir(), cleanExe) {
		return "", false, fmt.Errorf("当前运行在临时目录（%s），可能是 go run 或测试构建，不执行自动卸载", cleanExe)
	}
	if !dirWritable(filepath.Dir(cleanExe)) {
		return "", false, fmt.Errorf("程序所在目录不可写，请手动删除：%s", cleanExe)
	}
	return cleanExe, false, nil
}

func validateRemovableAppBundle(bundle string) error {
	clean := canonicalPath(bundle)
	if !strings.EqualFold(filepath.Ext(clean), ".app") {
		return fmt.Errorf("不是有效的 .app 应用包，已中止卸载：%s", clean)
	}
	if isAppTranslocatedPath(clean) {
		return fmt.Errorf("当前正从 App Translocation 只读映像运行（%s），请先将 pwnbox.app 移到「应用程序」或「下载」目录后再卸载", clean)
	}
	if isInside("/System", clean) {
		return fmt.Errorf("拒绝修改 /System 下的系统目录：%s", clean)
	}
	st, err := os.Stat(clean)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("应用包不存在或不是目录：%s", clean)
	}
	if err := verifyPwnboxInfoPlist(filepath.Join(clean, "Contents", "Info.plist")); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(clean, "Contents", "MacOS", appExeName())); err != nil {
		return fmt.Errorf("应用包缺少 Contents/MacOS/%s，已中止卸载", appExeName())
	}
	if !dirWritable(filepath.Dir(clean)) {
		return fmt.Errorf("应用包所在目录不可写（%s），无法删除 %s；请改用管理员账户或在 Finder 中移到废纸篓", filepath.Dir(clean), clean)
	}
	return nil
}

func verifyPwnboxInfoPlist(plistPath string) error {
	f, err := os.Open(plistPath)
	if err != nil {
		return fmt.Errorf("应用包缺少 Contents/Info.plist，已中止卸载：%w", err)
	}
	defer f.Close()
	vals, err := parseTopLevelPlistStrings(f)
	if err != nil {
		return fmt.Errorf("解析 Info.plist 失败，已中止卸载：%w", err)
	}
	if vals["CFBundlePackageType"] != "APPL" || vals["CFBundleExecutable"] != appExeName() {
		return fmt.Errorf("Info.plist 不是 pwnbox 应用包（type=%q exe=%q），已中止卸载", vals["CFBundlePackageType"], vals["CFBundleExecutable"])
	}
	return nil
}

// parseTopLevelPlistStrings 只读取 XML plist 顶层 <dict> 里的 <key>…</key><string>…</string>，
// 忽略 FileAssociations 等嵌套字典，避免嵌套键覆盖 CFBundleExecutable。
func parseTopLevelPlistStrings(r io.Reader) (map[string]string, error) {
	dec := xml.NewDecoder(r)
	out := map[string]string{}
	dictDepth := 0
	var lastKey string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		switch el := tok.(type) {
		case xml.StartElement:
			switch el.Name.Local {
			case "dict":
				dictDepth++
				lastKey = ""
			case "key":
				if dictDepth != 1 {
					continue
				}
				var k string
				if err := dec.DecodeElement(&k, &el); err != nil {
					return nil, err
				}
				lastKey = strings.TrimSpace(k)
			case "string":
				if dictDepth != 1 || lastKey == "" {
					continue
				}
				var v string
				if err := dec.DecodeElement(&v, &el); err != nil {
					return nil, err
				}
				out[lastKey] = strings.TrimSpace(v)
				lastKey = ""
			default:
				lastKey = ""
			}
		case xml.EndElement:
			if el.Name.Local == "dict" {
				dictDepth--
				lastKey = ""
			}
		}
	}
}

func cleanupUserConfigAfterPurge(dataDir string) {
	base := userPwnboxDir()
	if base == "" {
		return
	}
	cleanBase, cleanData := canonicalPath(base), canonicalPath(dataDir)
	if samePath(filepath.Dir(cleanData), cleanBase) && filepath.Base(cleanData) == dataDirName {
		_ = os.Remove(filepath.Join(cleanBase, "settings.json"))
		// 仅在目录已空时移除；若里面有转存待装的更新等文件则保留。
		_ = os.Remove(cleanBase)
	}
}

// darwinCleanupScript 生成退出后清理脚本：先等 PID 退出（最多 15 秒），确认进程已消失再删目标。
// 旧实现 sleep 0.5 后就 rm -rf，而主进程 800ms 后才退出，存在边运行边删 bundle 的时序倒置。
func darwinCleanupScript(target string, isBundle bool, pid int, logPath string) string {
	flag := "-f"
	if isBundle {
		flag = "-rf"
	}
	// 僵尸态（Z*）说明进程已退出、只是尚未被父进程 wait 回收，同样视为已释放文件句柄。
	alive := `alive() { /bin/kill -0 "$1" 2>/dev/null || return 1; s=$(/bin/ps -o stat= -p "$1" 2>/dev/null); [ -n "$s" ] && [ "${s#Z}" = "$s" ]; }`
	return fmt.Sprintf(
		`exec >>%s 2>&1; %s; i=0; while alive %d && [ $i -lt 150 ]; do /bin/sleep 0.1; i=$((i+1)); done; if alive %d; then echo "process %d still alive, abort cleanup"; exit 1; fi; /bin/rm %s -- %s`,
		shQuote(logPath), alive, pid, pid, pid, flag, shQuote(target),
	)
}

func spawnUninstallCleanup(target string, isBundle bool, pid int) error {
	logPath := filepath.Join(os.TempDir(), fmt.Sprintf("pwnbox-uninstall-%d.log", pid))
	script := darwinCleanupScript(target, isBundle, pid, logPath)
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.SysProcAttr = procAttrs(true)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func stopDaemonGracefully() {
	if rt, err := runtimePath(); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		cmd := exec.CommandContext(ctx, rt, "daemon", "stop")
		cmd.Env = BuildRuntimeEnv()
		cmd.SysProcAttr = procAttrs(true)
		_ = cmd.Run()
		cancel()
	}
	if token, err := readAdminToken(); err == nil {
		shutdownDaemonAt(daemonAddress(), token)
	}
}

type darwinProcess struct {
	PID  int
	Args string
}

type sandboxScope struct {
	dataDir     string
	bundle      string
	installDir  string
	runtimePath string
	daemonPID   int
	selfPID     int
}

// stopSandboxProcesses 只结束属于当前数据目录/当前安装的运行时进程。
//
// 旧实现用 pkill -f runtimeFileName / qemu-system-：会误杀编辑器里打开同名文件的进程、
// 另一份 pwnbox 安装、以及用户自己的其它 QEMU 虚拟机；且固定 sleep 700ms 并不等进程退出。
// 这里按「可执行文件身份 + 命令行引用本数据目录 / PID 文件归属」精确筛选，并等待真正退出。
func stopSandboxProcesses() {
	scope := sandboxScope{
		dataDir:    currentDataDir(),
		bundle:     appBundlePath(),
		installDir: installDir(),
		selfPID:    os.Getpid(),
	}
	if rt, err := runtimePath(); err == nil {
		scope.runtimePath = rt
	}
	scope.daemonPID = readDaemonPID(scope.dataDir)

	procs, err := listDarwinProcesses()
	if err != nil || len(procs) == 0 {
		return
	}
	commCache := map[int]string{}
	commOf := func(pid int) string {
		if c, ok := commCache[pid]; ok {
			return c
		}
		c := processExecutablePath(pid)
		commCache[pid] = c
		return c
	}

	var victims []sandboxVictim
	for _, p := range procs {
		if !isOwnedSandboxProcess(p, scope, commOf) {
			continue
		}
		victims = append(victims, sandboxVictim{pid: p.PID, base: filepath.Base(commOf(p.PID))})
	}
	if len(victims) == 0 {
		return
	}

	for _, v := range victims {
		if processMatchesBase(v.pid, v.base) {
			_ = syscall.Kill(v.pid, syscall.SIGTERM)
		}
	}
	if waitVictimsGone(victims, 5*time.Second) {
		return
	}
	for _, v := range victims {
		if processMatchesBase(v.pid, v.base) {
			_ = syscall.Kill(v.pid, syscall.SIGKILL)
		}
	}
	waitVictimsGone(victims, time.Second)
}

type sandboxVictim struct {
	pid  int
	base string
}

func waitVictimsGone(victims []sandboxVictim, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		alive := false
		for _, v := range victims {
			if processMatchesBase(v.pid, v.base) {
				alive = true
				break
			}
		}
		if !alive {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func processMatchesBase(pid int, base string) bool {
	if pid <= 1 || base == "" {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	return filepath.Base(processExecutablePath(pid)) == base
}

func listDarwinProcesses() ([]darwinProcess, error) {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,args=").Output()
	if err != nil {
		return nil, err
	}
	return parseDarwinPS(string(out)), nil
}

func parseDarwinPS(out string) []darwinProcess {
	var procs []darwinProcess
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pidStr, args, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
		if err != nil || pid <= 0 {
			continue
		}
		procs = append(procs, darwinProcess{PID: pid, Args: strings.TrimSpace(args)})
	}
	return procs
}

func processExecutablePath(pid int) string {
	if pid <= 0 {
		return ""
	}
	// 注意：macOS 的 ps 同行输出多列时会按列宽截断 comm，必须单独查询。
	out, err := exec.Command("/bin/ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func readDaemonPID(dataDir string) int {
	if strings.TrimSpace(dataDir) == "" {
		return 0
	}
	data, err := os.ReadFile(filepath.Join(dataDir, "run", "pwnbox-daemon.pid"))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func isOwnedSandboxProcess(p darwinProcess, scope sandboxScope, commOf func(int) string) bool {
	if p.PID <= 1 || p.PID == scope.selfPID || p.PID == os.Getppid() {
		return false
	}
	comm := commOf(p.PID)
	base := filepath.Base(comm)
	if base == "." || base == "/" || base == "" {
		fields := strings.Fields(p.Args)
		if len(fields) == 0 {
			return false
		}
		base = filepath.Base(fields[0])
	}

	if strings.HasPrefix(base, "qemu-system-") {
		if commandReferencesDir(p.Args, scope.dataDir) {
			return true
		}
		if comm != "" {
			if scope.bundle != "" && isInside(filepath.Join(scope.bundle, "Contents", "MacOS", "qemu"), comm) {
				return true
			}
			if scope.installDir != "" && isInside(filepath.Join(scope.installDir, "qemu"), comm) {
				return true
			}
		}
		return false
	}

	if base == runtimeFileName() {
		if scope.daemonPID > 0 && p.PID == scope.daemonPID {
			return true
		}
		if comm == "" {
			return false
		}
		if scope.bundle != "" && isInside(scope.bundle, comm) {
			return true
		}
		return scope.runtimePath != "" && samePath(canonicalPath(comm), canonicalPath(scope.runtimePath))
	}
	return false
}

// commandReferencesDir 判断命令行是否引用了 dir 下的路径。
// 同时匹配清理后的路径与解析符号链接后的路径，且要求边界字符，避免 /pwn 误配 /pwn2。
func commandReferencesDir(args, dir string) bool {
	if strings.TrimSpace(args) == "" || strings.TrimSpace(dir) == "" {
		return false
	}
	for _, form := range darwinPathForms(dir) {
		for offset := 0; offset < len(args); {
			idx := strings.Index(args[offset:], form)
			if idx < 0 {
				break
			}
			start := offset + idx
			end := start + len(form)
			if isPathBoundaryBefore(args, start) && isPathBoundaryAfter(args, end) {
				return true
			}
			offset = start + 1
		}
	}
	return false
}

// darwinPathForms 返回路径的等价写法：清理后的形式、解析符号链接后的形式，
// 以及 macOS 特有的 /tmp ↔ /private/tmp、/var ↔ /private/var、/etc ↔ /private/etc 别名。
func darwinPathForms(path string) []string {
	cleaned := filepath.Clean(path)
	if cleaned == "/" || cleaned == "." {
		return nil
	}
	var forms []string
	add := func(p string) {
		if p == "" || p == "/" {
			return
		}
		for _, existing := range forms {
			if existing == p {
				return
			}
		}
		forms = append(forms, p)
	}
	add(cleaned)
	resolved := canonicalPath(cleaned)
	add(resolved)

	for _, prefix := range []string{"/private/tmp", "/private/var", "/private/etc"} {
		short := strings.TrimPrefix(prefix, "/private")
		if r, err := filepath.EvalSymlinks(short); err != nil || r != prefix {
			continue
		}
		for _, p := range []string{cleaned, resolved} {
			if strings.HasPrefix(p, prefix+"/") {
				add(short + strings.TrimPrefix(p, prefix))
			}
		}
	}
	return forms
}

func isPathBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	return strings.ContainsRune(" \t=,\"'", rune(s[idx-1]))
}

func isPathBoundaryAfter(s string, idx int) bool {
	if idx >= len(s) {
		return true
	}
	return strings.ContainsRune(" \t/,\"'", rune(s[idx]))
}

func removeDirWithRetry(path string, timeout time.Duration) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if _, err := os.Lstat(path); err != nil && os.IsNotExist(err) {
			return nil
		}
		if lastErr = os.RemoveAll(path); lastErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(400 * time.Millisecond)
	}
}

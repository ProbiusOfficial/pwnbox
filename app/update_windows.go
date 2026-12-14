//go:build windows

package main

// 不可写安装目录下的自更新。
//
// 装在 Program Files（或任何当前用户没有写权限的目录）时，applyUpdateTo 里的
// 「在 installDir 建 .update 再替换 exe」必然失败 —— 这不是网络问题，用户只会看到
// 莫名其妙的报错。这里的做法是：把安装目录中现有的 pwnbox.exe 当受信提权助手，
// 通过 ShellExecuteEx("runas") 请求一次管理员授权，由它以管理员身份等旧进程退出、
// 校验 TEMP 中暂存数据、完成替换，再以普通用户权限拉起新版本。

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	seeMaskNoCloseProcess = 0x00000040 // SEE_MASK_NOCLOSEPROCESS
	seErrAccessDenied     = 5          // SE_ERR_ACCESSDENIED
	swShowNormal          = 1
)

// shellExecuteInfoW 对应 Win32 SHELLEXECUTEINFOW。
// 字段按指针宽度与 32 位整数声明，由编译器在 x86/x64 上自动对齐（分别为 60 / 112 字节）。
type shellExecuteInfoW struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	hIcon        uintptr
	hProcess     windows.Handle
}

var (
	shell32DLL          = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteExW = shell32DLL.NewProc("ShellExecuteExW")
	kernel32DLL         = syscall.NewLazyDLL("kernel32.dll")
	procReplaceFileW    = kernel32DLL.NewProc("ReplaceFileW")
	errElevationDenied  = errors.New("用户取消了管理员授权")
	// applierErrorDialog 在单测中关闭：提权助手是 GUI 子系统进程，失败时 stderr 无人可见，
	// 真实运行需要弹窗告知原因，测试里只返回退出码。
	applierErrorDialog = true
	// launchUpdatedApp 抽成变量：单测替换暂存 exe 后不能真的拉起 Explorer/无效二进制。
	launchUpdatedApp = defaultLaunchUpdatedApp
	// shellExecuteRunAsHook 让测试捕获 runas 的 file 参数，确认提权助手来自安装目录。
	shellExecuteRunAsHook = shellExecuteRunAs
	replaceFileWHook      = replaceFileW
)

// shellExecuteRunAs 以管理员身份启动一个程序；用户点「否」时返回 errElevationDenied。
func shellExecuteRunAs(file, params, workDir string) error {
	verb, err := syscall.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	filePtr, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	paramPtr, err := utf16PtrOrNil(params)
	if err != nil {
		return err
	}
	dirPtr, err := utf16PtrOrNil(workDir)
	if err != nil {
		return err
	}
	info := shellExecuteInfoW{
		fMask:        seeMaskNoCloseProcess,
		lpVerb:       verb,
		lpFile:       filePtr,
		lpParameters: paramPtr,
		lpDirectory:  dirPtr,
		nShow:        swShowNormal,
	}
	info.cbSize = uint32(unsafe.Sizeof(info))
	ret, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info)))
	if ret == 0 || info.hInstApp <= 32 {
		// ShellExecuteW 只能拿到 SE_ERR_ACCESSDENIED(5)，无法区分「用户取消 UAC」
		// 与「组策略/杀软拦截」；ShellExecuteExW 在用户取消时返回 ERROR_CANCELLED(1223)。
		if errors.Is(callErr, windows.ERROR_CANCELLED) ||
			errors.Is(callErr, windows.ERROR_ACCESS_DENIED) ||
			info.hInstApp == seErrAccessDenied {
			return errElevationDenied
		}
		if info.hInstApp > 0 && info.hInstApp <= 32 {
			return fmt.Errorf("ShellExecuteEx(runas) 失败，错误码 %d", info.hInstApp)
		}
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return fmt.Errorf("ShellExecuteEx(runas) 失败: %w", callErr)
		}
		return errors.New("ShellExecuteEx(runas) 失败")
	}
	if info.hProcess != 0 {
		_ = windows.CloseHandle(info.hProcess)
	}
	return nil
}

func utf16PtrOrNil(s string) (*uint16, error) {
	if s == "" {
		return nil, nil
	}
	return syscall.UTF16PtrFromString(s)
}

func replaceExeNative(target, next, expectedSHA256 string) (bool, error) {
	target = filepath.Clean(target)
	if _, err := os.Lstat(target); err != nil {
		// 目标缺失/备份恢复交给跨平台事务处理。
		return false, nil
	}
	if strings.TrimSpace(expectedSHA256) != "" {
		got, err := fileSHASum(next)
		if err != nil {
			return true, fmt.Errorf("读取待替换程序失败：%w", err)
		}
		if !strings.EqualFold(got, strings.TrimSpace(expectedSHA256)) {
			return true, errors.New("待替换程序 SHA256 与当前更新事务不符")
		}
	}
	tmp := target + ".new"
	_ = os.Remove(tmp)
	// 先把完整新文件写到目标目录；ReplaceFileW 只负责最后的原子交换。
	if err := copyFile(next, tmp, 0o755); err != nil {
		return true, err
	}
	backup := target + ".old"
	if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
		_ = os.Remove(tmp)
		return false, nil
	}
	if err := replaceFileWHook(target, tmp, backup); err != nil {
		_ = os.Remove(tmp)
		// ReplaceFileW 可能因文件系统/共享模式不支持而失败；target 仍完整，
		// 交给跨平台 rename 事务重试。
		return false, nil
	}
	return true, nil
}

func replaceFileW(target, replacement, backup string) error {
	targetPtr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	replacementPtr, err := syscall.UTF16PtrFromString(replacement)
	if err != nil {
		return err
	}
	backupPtr, err := syscall.UTF16PtrFromString(backup)
	if err != nil {
		return err
	}
	ret, _, callErr := procReplaceFileW.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(unsafe.Pointer(replacementPtr)),
		uintptr(unsafe.Pointer(backupPtr)),
		0, 0, 0,
	)
	if ret == 0 {
		if callErr != nil && !errors.Is(callErr, syscall.Errno(0)) {
			return callErr
		}
		return errors.New("ReplaceFileW 失败")
	}
	return nil
}

func updateTargetDirForPlatform(current string) string {
	current = strings.TrimSpace(current)
	if current == "" {
		return ""
	}
	current = filepath.Clean(current)
	settings := loadSettings()
	registeredInstall, _, registered := registeredSettingsState()
	portable := updatePortableContext(current, settings, registeredInstall, registered)
	return selectUpdateTargetDir(current, settings, registeredInstall, portable)
}

func selectUpdateTargetDir(current string, settings appSettings, registeredInstall string, portable bool) string {
	current = strings.TrimSpace(current)
	if current == "" {
		return ""
	}
	current = filepath.Clean(current)
	if portable {
		return current
	}
	for _, candidate := range []string{settings.InstallDir, registeredInstall} {
		if validUpdateInstallDir(candidate) {
			return filepath.Clean(candidate)
		}
	}
	return current
}

func validUpdateInstallDir(dir string) bool {
	dir = filepath.Clean(strings.TrimSpace(dir))
	if dir == "." || !filepath.IsAbs(dir) {
		return false
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return false
	}
	return isExecutableFile(filepath.Join(dir, appExeName())) || isExecutableFile(filepath.Join(dir, appExeName()+".old"))
}

func updatePortableContext(current string, settings appSettings, registeredInstall string, registered bool) bool {
	if current == "" {
		return false
	}
	if exe, err := os.Executable(); err == nil {
		if hasBundledPayloadAt(bundledPayloadRootForCurrent(exe)) || hasEmbeddedPayload() {
			return true
		}
	}
	// 目标目录旁的设置文件只有在没有注册安装，或它明确把当前目录
	// 作为 InstallDir 时才算便携证据；旧版下载目录里的残留设置不能
	// 压过一个有效注册安装。
	if _, err := os.Stat(filepath.Join(current, "pwnbox-settings.json")); err == nil {
		return !registered || samePath(settings.InstallDir, current)
	}
	return !registered && strings.TrimSpace(settings.InstallDir) == "" && strings.TrimSpace(registeredInstall) == ""
}

func trustedUpdateHelper(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return "", errors.New("安装目录不是绝对路径")
	}
	helper := filepath.Join(filepath.Clean(dir), appExeName())
	if helper == "" || !samePath(filepath.Dir(helper), dir) || !samePath(filepath.Base(helper), appExeName()) {
		return "", errors.New("无法定位安装目录中的受信 pwnbox.exe")
	}
	st, err := os.Lstat(helper)
	if err != nil {
		return "", fmt.Errorf("读取安装目录中的受信 pwnbox.exe 失败: %w", err)
	}
	if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("安装目录中的 pwnbox.exe 不是普通文件")
	}
	if reparse, err := windowsPathIsReparse(helper); err != nil {
		return "", fmt.Errorf("检查受信 pwnbox.exe 属性失败: %w", err)
	} else if reparse {
		return "", errors.New("安装目录中的 pwnbox.exe 不能是 reparse point")
	}
	return helper, nil
}

func windowsPathIsReparse(path string) (bool, error) {
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return false, err
	}
	return attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// applyUpdateElevated 用安装目录中的旧 pwnbox.exe 作为提权助手完成替换。
func applyUpdateElevated(next, dir string) error {
	return applyUpdateElevatedWithSHA(next, dir, "")
}

// applyUpdateElevatedWithSHA 的 expectedSHA256 来自本次事务冻结的 manifest。
// TEMP 中的 next 仅作为数据传入，并由助手复核。
func applyUpdateElevatedWithSHA(next, dir, expectedSHA256 string) error {
	if strings.TrimSpace(next) == "" || strings.TrimSpace(dir) == "" {
		return errors.New("更新参数不完整")
	}
	helper, err := trustedUpdateHelper(dir)
	if err != nil {
		return err
	}
	// 在请求 UAC 前按事务中的 manifest 哈希复核暂存数据；提权助手在授权完成后、
	// 替换之前再次校验，防止 %TEMP% 中的数据在 UAC 等待期间被低权限进程篡改。
	st, err := os.Lstat(next)
	if err != nil {
		return fmt.Errorf("读取待更新程序失败: %w", err)
	}
	if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return errors.New("待更新程序不是普通文件")
	}
	sum := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if sum != "" && !isHexSHA256(sum) {
		return errors.New("manifest 提供的更新 SHA256 无效")
	}
	if sum == "" {
		sum, err = fileSHASum(next)
		if err != nil {
			return fmt.Errorf("读取待更新程序失败: %w", err)
		}
	} else if err := verifyUpdateSource(next, sum); err != nil {
		return fmt.Errorf("待更新程序校验失败: %w", err)
	}
	params := fmt.Sprintf(
		`--apply-update-from=%s --apply-update-target=%s --apply-update-wait=%d --apply-update-sha256=%s`,
		quoteArg(next), quoteArg(dir), os.Getpid(), sum,
	)
	if err := shellExecuteRunAsHook(helper, params, dir); err != nil {
		if errors.Is(err, errElevationDenied) {
			return fmt.Errorf("安装目录不可写，需要管理员权限完成更新，但授权已被取消")
		}
		return err
	}
	return nil
}

// quoteArg 按 CommandLineToArgvW 规则引用参数：
// 引号前的反斜杠与结尾反斜杠必须翻倍，字面双引号转义为 \"。
// 旧实现用 "" 转义且不处理结尾反斜杠，路径以 \ 结尾（如 D:\）时会吞掉后一个参数。
func quoteArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\':
			backslashes++
		case '"':
			for j := 0; j < backslashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			backslashes = 0
		default:
			for j := 0; j < backslashes; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte(c)
			backslashes = 0
		}
	}
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

type updateApplyRequest struct {
	from    string
	target  string
	waitPID uint32
	sha256  string
}

// updateApplyArgs 解析提权助手命令行，返回 (新 exe, 目标目录, 等待的父进程 PID)。
func updateApplyArgs(args []string) (from, target string, waitPID int) {
	req := parseUpdateApplyRequest(args)
	return req.from, req.target, int(req.waitPID)
}

func parseUpdateApplyRequest(args []string) updateApplyRequest {
	var req updateApplyRequest
	for _, a := range args {
		a = unquoteOuter(a)
		switch {
		case strings.HasPrefix(a, "--apply-update-from="):
			req.from = cleanUpdateArgValue(strings.TrimPrefix(a, "--apply-update-from="))
		case strings.HasPrefix(a, "--apply-update-target="):
			req.target = cleanUpdateArgValue(strings.TrimPrefix(a, "--apply-update-target="))
		case strings.HasPrefix(a, "--apply-update-wait="):
			v := unquoteOuter(strings.TrimPrefix(a, "--apply-update-wait="))
			if pid, err := strconv.ParseUint(v, 10, 32); err == nil {
				req.waitPID = uint32(pid)
			}
		case strings.HasPrefix(a, "--apply-update-sha256="):
			req.sha256 = strings.ToLower(unquoteOuter(strings.TrimPrefix(a, "--apply-update-sha256=")))
		}
	}
	return req
}

func unquoteOuter(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

func cleanUpdateArgValue(v string) string {
	v = unquoteOuter(v)
	if v == "" {
		return ""
	}
	return filepath.Clean(v)
}

// runUpdateApplier 是提权助手的主体：等父进程退出 → 校验哈希 → 替换 exe → 拉起新版本。
func runUpdateApplier(from, target string, waitPID int) int {
	req := parseUpdateApplyRequest(os.Args)
	if from == "" {
		from = req.from
	}
	if target == "" {
		target = req.target
	}
	if waitPID <= 0 {
		waitPID = int(req.waitPID)
	}
	if waitPID < 0 || uint64(waitPID) > math.MaxUint32 {
		waitPID = 0
	}
	return runUpdateApplierWithHash(from, target, uint32(waitPID), req.sha256)
}

func runUpdateApplierWithHash(from, target string, waitPID uint32, expectedSHA256 string) int {
	// 提权路径下父进程已 os.Exit(0)，update.go 里的 defer 不会执行，暂存目录由这里收尾。
	defer cleanupUpdateStaging(from)
	fail := func(format string, args ...any) int {
		msg := fmt.Sprintf(format, args...)
		fmt.Fprintln(os.Stderr, "apply-update: "+msg)
		if applierErrorDialog {
			messageBox("pwnbox 更新失败", msg, mbOK|mbIconError|mbTopMost|mbSetForeground)
		}
		return 1
	}

	if from == "" || target == "" || !filepath.IsAbs(from) || !filepath.IsAbs(target) {
		return fail("参数不完整或路径不是绝对路径")
	}
	if !isHexSHA256(expectedSHA256) {
		return fail("缺少有效的更新包 SHA256 校验值，已中止")
	}
	exePath := filepath.Join(target, appExeName())
	if samePath(from, exePath) {
		return fail("更新源与目标程序相同，已中止")
	}
	if waitPID > 0 && !waitPIDGoneOK(waitPID, 90*time.Second) {
		return fail("等待旧版本退出超时（PID %d），请手动关闭 pwnbox 后重试更新", waitPID)
	}
	if err := verifyUpdateSource(from, expectedSHA256); err != nil {
		return fail("更新包校验未通过，已中止：%v", err)
	}
	// 校验与 replaceExe 再次打开源文件之间仍有竞态。先在管理员可控的目标目录
	// 生成副本，再校验副本；低权限进程无法在替换前篡改它。
	verified := filepath.Join(target, fmt.Sprintf(".pwnbox-update-verified-%d.exe", os.Getpid()))
	defer os.Remove(verified)
	if err := copyFile(from, verified, 0o600); err != nil {
		return fail("复制已验证更新包失败：%v", err)
	}
	if err := verifyUpdateSource(verified, expectedSHA256); err != nil {
		return fail("更新包副本校验未通过，已中止：%v", err)
	}

	updateTransactionMu.Lock()
	defer updateTransactionMu.Unlock()
	var lastErr error
	for i := 0; i < 150; i++ { // 最多 30 秒，等旧进程把文件句柄彻底放掉
		if lastErr = replaceExeWithSHALocked(exePath, verified, expectedSHA256); lastErr == nil {
			launchUpdatedApp(exePath, target)
			return 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fail("替换主程序失败: %v", lastErr)
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func verifyUpdateSource(from, expectedSHA256 string) error {
	st, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("更新源不是普通文件: %s", from)
	}
	if reparse, err := windowsPathIsReparse(from); err != nil {
		return fmt.Errorf("检查更新源属性失败: %w", err)
	} else if reparse {
		return fmt.Errorf("更新源不能是 reparse point: %s", from)
	}
	got, err := fileSHASum(from)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, expectedSHA256) {
		return fmt.Errorf("SHA256 不匹配（实际 %s）", got)
	}
	return nil
}

// cleanupUpdateStaging 只清理 %TEMP% 下由更新流程创建的 pwnbox-update-* 目录，
// 绝不触碰其它位置（防止命令行传入任意路径时误删目录）。
func cleanupUpdateStaging(from string) {
	if from == "" {
		return
	}
	dir := filepath.Dir(from)
	if !strings.HasPrefix(strings.ToLower(filepath.Base(dir)), "pwnbox-update-") {
		return
	}
	if !samePath(filepath.Dir(dir), os.TempDir()) {
		return
	}
	_ = os.RemoveAll(dir)
}

func defaultLaunchUpdatedApp(exePath, target string) {
	// 提权助手持有管理员令牌，直接 exec 会让日常使用的 GUI（含终端与 QEMU）
	// 一直以管理员身份运行。优先交给用户会话中的 Explorer 以普通权限启动。
	if cmd := exec.Command("explorer.exe", exePath); cmd.Start() == nil {
		_ = cmd.Process.Release()
		return
	}
	cmd := exec.Command(exePath)
	cmd.Dir = target
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "apply-update: 启动新版本失败: %v\n", err)
		if applierErrorDialog {
			messageBox("pwnbox 更新", "新版本已就位，但自动启动失败，请手动打开：\n"+exePath,
				mbOK|mbIconWarning|mbTopMost)
		}
		return
	}
	_ = cmd.Process.Release()
}

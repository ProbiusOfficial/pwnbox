//go:build darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func updateTargetDirForPlatform(current string) string {
	if configured := configuredInstallDir(); configured != "" {
		return configured
	}
	return current
}

func replaceExeNative(target, next, expectedSHA256 string) (bool, error) {
	return false, nil
}

// darwinSupportsInPlaceUpdate 报告 macOS 是否支持「原地替换主程序」式自更新。
//
// 不支持：runtime 与主程序一起封装在已签名的 .app 内，单独替换 Contents/MacOS/pwnbox
// 会使整个 bundle 的代码签名失效（Apple Silicon 上会直接拒绝启动或被 Gatekeeper 拦截）。
// 按 docs/release-multiplatform-plan.md §5.3，macOS 应整包替换 .app（DMG/zip），
// 应用内只检查版本并引导下载，不做原地二进制替换，也不做 bsdiff。
func darwinSupportsInPlaceUpdate() bool { return false }

// applyUpdateElevated 在 update.go 判定安装目录不可写时调用。
//
// 注意调用契约：update.go 在返回前会执行 defer os.RemoveAll(staging)，
// 因此绝不能把 next 的临时路径直接报给用户——等用户看到提示时文件已经被删了。
// 这里先把已校验的下载产物转存到持久目录，再返回带真实路径的说明。
func applyUpdateElevated(next, dir string) error {
	return applyUpdateElevatedWithSHA(next, dir, "")
}

func applyUpdateElevatedWithSHA(next, dir, expectedSHA256 string) error {
	var reason string
	if bundle := appBundlePath(); isAppTranslocatedPath(bundle) {
		reason = fmt.Sprintf("当前正从 macOS 隔离映像（App Translocation，%s）运行，该位置只读；请先将 pwnbox.app 移入「应用程序」后再试", bundle)
	} else if dirWritable(dir) {
		reason = "当前以已签名的 .app 形态运行"
	} else {
		reason = fmt.Sprintf("安装位置不可写（%s）", dir)
	}

	savedTo, saveErr := preserveDarwinUpdate(next)
	if saveErr != nil {
		return fmt.Errorf("%s；macOS 不支持原地替换 .app 内二进制（会破坏代码签名），请从 Releases 下载新版 .dmg 手动安装（转存下载文件失败：%v）", reason, saveErr)
	}
	return fmt.Errorf("%s；macOS 不自动提权替换 .app（会破坏代码签名）。已校验的更新文件已保留到 %s，请从 Releases 下载新版 .dmg 覆盖安装", reason, savedTo)
}

// preserveDarwinUpdate 把暂存目录里的下载产物复制到持久位置，避免随 staging 一起被清理。
func preserveDarwinUpdate(next string) (string, error) {
	st, err := os.Stat(next)
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", errors.New("更新产物是目录，无法转存")
	}

	var dirs []string
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		dirs = append(dirs, filepath.Join(home, "Downloads"))
	}
	if base := userPwnboxDir(); base != "" {
		dirs = append(dirs, filepath.Join(base, "updates"))
	}

	name := fmt.Sprintf("pwnbox-update-%s", time.Now().Format("20060102-150405"))
	if ext := updateArtifactExtension(filepath.Base(next)); ext != "" {
		name += ext
	}
	var lastErr error
	for _, parent := range dirs {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			lastErr = err
			continue
		}
		ext := updateArtifactExtension(filepath.Base(next))
		for i := 0; ; i++ {
			candidateName := name
			if i > 0 {
				candidateName = fmt.Sprintf("%s-%d%s", strings.TrimSuffix(name, ext), i, ext)
			}
			dst := filepath.Join(parent, candidateName)
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			mode := os.FileMode(0o755)
			if ext != "" {
				mode = 0o644
			}
			if err := copyFile(next, dst, mode); err != nil {
				lastErr = err
				break
			}
			return dst, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("没有可用的用户目录")
	}
	return "", lastErr
}

// isAppTranslocatedPath 判断路径是否位于 Gatekeeper App Translocation 挂载点下。
// 带隔离属性且未移出下载目录的 .app 会被系统挂到随机只读路径运行。
func isAppTranslocatedPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		if strings.EqualFold(part, "AppTranslocation") {
			return true
		}
	}
	return false
}

// updateApplyArgs 只在 Windows 有「提权助手」形态，其他平台没有。
func updateApplyArgs(args []string) (from, target string, waitPID int) {
	return "", "", 0
}

func runUpdateApplier(from, target string, waitPID int) int {
	fmt.Fprintln(os.Stderr, "apply-update: macOS 不支持二进制提权替换，请下载新版 .dmg 整包安装")
	return 2
}

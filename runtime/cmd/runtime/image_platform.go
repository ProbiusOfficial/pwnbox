package main

import (
	"fmt"
	"runtime"
	"strings"
)

func normalizeRuntimeArch(value string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if strings.HasPrefix(value, "linux/") {
		parts := strings.Split(value, "/")
		if len(parts) >= 2 {
			value = parts[1]
		}
	}
	switch value {
	case "x86_64", "x64":
		return "amd64"
	case "aarch64":
		return "arm64"
	default:
		return value
	}
}

// validateRuntimeArch 归一化并校验请求架构；空字符串与 "auto" 统一返回 ""，表示由配置/宿主决定。
func validateRuntimeArch(value string) (string, error) {
	arch := normalizeRuntimeArch(value)
	switch arch {
	case "", "auto":
		return "", nil
	case "amd64", "arm64":
		return arch, nil
	default:
		return "", fmt.Errorf("unsupported arch %q: want amd64 or arm64", value)
	}
}

func platformForArch(arch string) string {
	arch = normalizeRuntimeArch(arch)
	if arch == "" || arch == "auto" {
		return ""
	}
	return "linux/" + arch
}

func platformArch(platform string) (string, bool) {
	arch := normalizeRuntimeArch(platform)
	switch arch {
	case "amd64", "arm64":
		return arch, true
	default:
		return "", false
	}
}

func hostRuntimeArch() string {
	return normalizeRuntimeArch(runtime.GOARCH)
}

func defaultVMNameForArch(arch string) string {
	arch = normalizeRuntimeArch(arch)
	if arch == "" || arch == "auto" {
		arch = hostRuntimeArch()
	}
	return "default-" + arch
}

func isDefaultVMName(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || name == "default" || name == "default-amd64" || name == "default-arm64"
}

package main

import (
	"runtime"
	"strings"

	"pwnbox/runtime/pkg/paths"
)

func normalizeRuntimeArch(value string) string {
	return paths.NormalizeArch(value)
}

// validateRuntimeArch normalizes an explicit request; empty and auto defer to configuration or the host.
func validateRuntimeArch(value string) (string, error) {
	return paths.ParseArch(value)
}

func resolveRuntimeArch(value string) (string, error) {
	return paths.ResolveGuestArch(value)
}

func platformForArch(arch string) string {
	arch, err := validateRuntimeArch(arch)
	if err != nil || arch == "" {
		return ""
	}
	return "linux/" + arch
}

func effectiveImagePlatform(platform string) string {
	if strings.TrimSpace(platform) != "" {
		return strings.TrimSpace(platform)
	}
	if paths.GuestArchExplicit() {
		return platformForArch(guestRuntimeArch())
	}
	return ""
}

func platformArch(platform string) (string, bool) {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(platform)), "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] != "linux" || parts[1] == "" || (len(parts) == 3 && parts[2] == "") {
		return "", false
	}
	arch, err := validateRuntimeArch(parts[1])
	return arch, err == nil && arch != ""
}

func guestRuntimeArch() string {
	arch, err := paths.ResolveGuestArch()
	if err != nil {
		return ""
	}
	return arch
}

func hostRuntimeArch() string {
	arch, err := paths.ParseArch(runtime.GOARCH)
	if err != nil {
		return ""
	}
	return arch
}

func defaultVMNameForArch(arch string) string {
	resolved, err := resolveRuntimeArch(arch)
	if err != nil {
		return "default"
	}
	return "default-" + resolved
}

func isDefaultVMName(name string) bool {
	name = strings.TrimSpace(name)
	return name == "" || name == "default" || name == "default-amd64" || name == "default-arm64"
}

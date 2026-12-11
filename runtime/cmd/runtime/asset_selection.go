package main

import (
	"fmt"
	"strings"

	"pwnbox/runtime/pkg/paths"
	"pwnbox/runtime/pkg/vm/kernel"
)

func resolveVMArch(name, requested, configured string) (string, error) {
	value := strings.TrimSpace(requested)
	if value == "" || strings.EqualFold(value, "auto") {
		value = strings.TrimSpace(configured)
	}
	if value == "" || strings.EqualFold(value, "auto") {
		switch {
		case strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), "-amd64"):
			value = paths.ArchAMD64
		case strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), "-arm64"):
			value = paths.ArchARM64
		}
	}
	return resolveRuntimeArch(value)
}

func effectiveKernelVersion(preferred string) string {
	if version := strings.TrimSpace(preferred); version != "" {
		return version
	}
	return kernel.DefaultVersion
}

func kernelAssetFor(version, arch string) (string, error) {
	target, err := resolveRuntimeArch(arch)
	if err != nil {
		return "", err
	}
	resolution := paths.New().KernelForTagArch(effectiveKernelVersion(version), target)
	if !resolution.Found {
		return "", fmt.Errorf("kernel %s not found for arch %s", effectiveKernelVersion(version), target)
	}
	return resolution.Path, nil
}

func bootAssetsFor(version, arch string) (string, string, error) {
	target, err := resolveRuntimeArch(arch)
	if err != nil {
		return "", "", err
	}
	version = effectiveKernelVersion(version)
	kernelRes, initrdRes := paths.New().BootAssetsForTag(version, target)
	if !kernelRes.Found {
		return "", "", fmt.Errorf("kernel %s not found for arch %s", version, target)
	}
	if !initrdRes.Found {
		return "", "", fmt.Errorf("initramfs-%s-%s.img not found for arch %s", version, target, target)
	}
	return kernelRes.Path, initrdRes.Path, nil
}

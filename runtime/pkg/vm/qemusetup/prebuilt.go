package qemusetup

import (
	"archive/zip"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	pathpkg "path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	gbconfig "pwnbox/runtime/pkg/config"
)

const (
	prebuiltRepositoryBase = "https://github.com/ProbiusOfficial/pwnbox/releases/download"
	maxPrebuiltExtracted   = int64(2 << 30)
)

var (
	//go:embed qemu-components.lock.json
	prebuiltLockJSON []byte

	prebuiltReleaseBaseURL = prebuiltRepositoryBase
	prebuiltLockOnce       sync.Once
	prebuiltLock           prebuiltComponentLock
	prebuiltLockErr        error
)

type prebuiltArchive struct {
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type prebuiltComponent struct {
	Archive          prebuiltArchive `json:"archive"`
	ComponentVersion string          `json:"componentVersion"`
	Platform         string          `json:"platform"`
	QEMUVersion      string          `json:"qemuVersion"`
	ReleaseTag       string          `json:"releaseTag"`
}

type prebuiltComponentLock struct {
	Component string                       `json:"component"`
	Platforms map[string]prebuiltComponent `json:"platforms"`
	Schema    int                          `json:"schema"`
}

func loadPrebuiltComponentLock() (prebuiltComponentLock, error) {
	prebuiltLockOnce.Do(func() {
		if err := json.Unmarshal(prebuiltLockJSON, &prebuiltLock); err != nil {
			prebuiltLockErr = fmt.Errorf("parse embedded QEMU component lock: %w", err)
			return
		}
		if prebuiltLock.Schema != 1 || prebuiltLock.Component != "qemu" || len(prebuiltLock.Platforms) == 0 {
			prebuiltLockErr = fmt.Errorf("embedded QEMU component lock has an unsupported shape")
			return
		}
		for channel, component := range prebuiltLock.Platforms {
			if component.Platform != channel || component.ReleaseTag == "" ||
				component.Archive.Asset == "" || component.Archive.Size <= 0 ||
				len(component.Archive.SHA256) != 64 {
				prebuiltLockErr = fmt.Errorf("embedded QEMU component lock entry %q is invalid", channel)
				return
			}
		}
	})
	return prebuiltLock, prebuiltLockErr
}

func supportedPrebuiltChannels(lock prebuiltComponentLock) string {
	channels := make([]string, 0, len(lock.Platforms))
	for channel := range lock.Platforms {
		channels = append(channels, channel)
	}
	sort.Strings(channels)
	return strings.Join(channels, ", ")
}

func prebuiltComponentForPlatform(goos, goarch, bin string) (prebuiltComponent, error) {
	lock, err := loadPrebuiltComponentLock()
	if err != nil {
		return prebuiltComponent{}, err
	}
	channel := goos + "-" + goarch
	component, ok := lock.Platforms[channel]
	if !ok {
		return prebuiltComponent{}, fmt.Errorf("unsupported prebuilt QEMU channel %s; locked channels: %s", channel, supportedPrebuiltChannels(lock))
	}
	if bin != "qemu-system-x86_64" {
		guest := strings.TrimPrefix(bin, "qemu-system-")
		return prebuiltComponent{}, fmt.Errorf("unsupported prebuilt QEMU channel %s for guest %s: locked component contains x86_64 QEMU only", channel, guest)
	}
	return component, nil
}

func prebuiltComponentURL(component prebuiltComponent) string {
	return strings.TrimRight(prebuiltReleaseBaseURL, "/") + "/" + component.ReleaseTag + "/" + component.Archive.Asset
}

func currentPrebuiltComponent(bin string) (prebuiltComponent, error) {
	return prebuiltComponentForPlatform(runtime.GOOS, runtime.GOARCH, bin)
}

func downloadPrebuiltComponent(bin string) (string, error) {
	if gbconfig.OfflineMode() {
		return "", fmt.Errorf("offline mode (PWNBOX_OFFLINE=1): prebuilt QEMU component is not installed")
	}
	component, err := currentPrebuiltComponent(bin)
	if err != nil {
		return "", err
	}
	url := prebuiltComponentURL(component)
	fmt.Fprintf(os.Stderr, "Downloading QEMU component %s from %s...\n", component.ComponentVersion, url)

	home := gbconfig.BaseDir()
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", fmt.Errorf("create QEMU component home: %w", err)
	}
	tmp, err := os.CreateTemp(home, ".qemu-component-*.zip")
	if err != nil {
		return "", fmt.Errorf("create temporary QEMU component: %w", err)
	}
	archivePath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(archivePath)
		return "", err
	}
	defer os.Remove(archivePath)

	if err := downloadFile(url, archivePath); err != nil {
		return "", fmt.Errorf("download QEMU component %s: %w", component.Archive.Asset, err)
	}
	info, err := os.Stat(archivePath)
	if err != nil {
		return "", err
	}
	if info.Size() != component.Archive.Size {
		return "", fmt.Errorf("QEMU component size mismatch: got %d, lock requires %d", info.Size(), component.Archive.Size)
	}
	digest, err := fileSHA256(archivePath)
	if err != nil {
		return "", fmt.Errorf("checksum QEMU component: %w", err)
	}
	if !strings.EqualFold(digest, component.Archive.SHA256) {
		return "", fmt.Errorf("QEMU component SHA256 mismatch: got %s, lock requires %s", digest, component.Archive.SHA256)
	}

	if err := installPrebuiltArchive(archivePath, component, home); err != nil {
		return "", err
	}
	result := filepath.Join(home, "qemu", "bin", bin)
	fmt.Fprintf(os.Stderr, "Installed QEMU component %s with BIOS/share data: %s\n", component.ComponentVersion, result)
	return result, nil
}

func safeZipDestination(root, name string) (string, error) {
	if name == "" || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") || pathpkg.Clean(name) != name {
		return "", fmt.Errorf("invalid QEMU component member path %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid QEMU component member path %q", name)
		}
	}
	candidate := filepath.Join(append([]string{root}, strings.Split(name, "/")...)...)
	rel, err := filepath.Rel(root, candidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("QEMU component member escapes staging root: %q", name)
	}
	return candidate, nil
}

func installPrebuiltArchive(archivePath string, component prebuiltComponent, home string) (retErr error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open QEMU component ZIP: %w", err)
	}
	defer reader.Close()

	stage, err := os.MkdirTemp(home, ".qemu-stage-*")
	if err != nil {
		return fmt.Errorf("create QEMU component staging directory: %w", err)
	}
	defer os.RemoveAll(stage)

	var extracted int64
	for _, member := range reader.File {
		if member.Name == "component-metadata.json" {
			continue
		}
		if !strings.HasPrefix(member.Name, "qemu/") {
			return fmt.Errorf("QEMU component contains unexpected top-level member %q", member.Name)
		}
		destination, err := safeZipDestination(stage, member.Name)
		if err != nil {
			return err
		}
		mode := member.Mode()
		if mode.IsDir() {
			if err := os.MkdirAll(destination, 0o755); err != nil {
				return err
			}
			continue
		}
		if !mode.IsRegular() {
			return fmt.Errorf("QEMU component member %q is not a regular file", member.Name)
		}
		if member.UncompressedSize64 > uint64(maxPrebuiltExtracted) || extracted > maxPrebuiltExtracted-int64(member.UncompressedSize64) {
			return fmt.Errorf("QEMU component extracted size exceeds %d bytes", maxPrebuiltExtracted)
		}
		extracted += int64(member.UncompressedSize64)
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		source, err := member.Open()
		if err != nil {
			return fmt.Errorf("open QEMU component member %s: %w", member.Name, err)
		}
		perm := mode.Perm()
		if perm == 0 {
			perm = 0o644
		}
		target, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err != nil {
			source.Close()
			return fmt.Errorf("create QEMU component member %s: %w", member.Name, err)
		}
		written, copyErr := io.Copy(target, io.LimitReader(source, int64(member.UncompressedSize64)+1))
		closeErr := target.Close()
		sourceErr := source.Close()
		if copyErr != nil {
			return fmt.Errorf("extract QEMU component member %s: %w", member.Name, copyErr)
		}
		if closeErr != nil {
			return closeErr
		}
		if sourceErr != nil {
			return sourceErr
		}
		if written != int64(member.UncompressedSize64) {
			return fmt.Errorf("QEMU component member %s size mismatch: got %d, expected %d", member.Name, written, member.UncompressedSize64)
		}
	}

	required := []string{
		"qemu/bin/qemu-system-x86_64",
		"qemu/bin/qemu-img",
		"qemu/share/qemu/bios-256k.bin",
	}
	for _, name := range required {
		path := filepath.Join(append([]string{stage}, strings.Split(name, "/")...)...)
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("QEMU component is missing required file %s", name)
		}
	}

	stagedQEMU := filepath.Join(stage, "qemu")
	destination := filepath.Join(home, "qemu")
	backup := ""
	if info, err := os.Lstat(destination); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("QEMU component destination is not a regular directory: %s", destination)
		}
		backup, err = os.MkdirTemp(home, ".qemu-backup-*")
		if err != nil {
			return err
		}
		if err := os.Remove(backup); err != nil {
			return err
		}
		if err := os.Rename(destination, backup); err != nil {
			return fmt.Errorf("backup existing QEMU component: %w", err)
		}
	}
	committed := false
	defer func() {
		if !committed && backup != "" {
			_ = os.Rename(backup, destination)
		}
		if committed && backup != "" {
			_ = os.RemoveAll(backup)
		}
	}()
	if err := os.Rename(stagedQEMU, destination); err != nil {
		return fmt.Errorf("commit QEMU component: %w", err)
	}
	committed = true
	return nil
}

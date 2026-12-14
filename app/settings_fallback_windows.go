//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
)

var registeredSettingsState = registeredState

func applyRegisteredSettingsFallback(s appSettings) appSettings {
	installDir, dataDir, exists := registeredSettingsState()
	if !exists {
		return s
	}
	if !validSettingsInstallDir(s.InstallDir) && validRegisteredInstallDir(installDir) {
		s.InstallDir = filepath.Clean(installDir)
	}
	if !validSettingsDataDir(s.DataDir) && validRegisteredDataDir(dataDir) {
		s.DataDir = filepath.Clean(dataDir)
	}
	return s
}

func validSettingsInstallDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		return false
	}
	st, err := os.Stat(dir)
	return err == nil && st.IsDir() &&
		isExecutableFile(filepath.Join(dir, appExeName())) &&
		isExecutableFile(filepath.Join(dir, runtimeFileName()))
}

func validRegisteredInstallDir(dir string) bool {
	return validSettingsInstallDir(dir)
}

func validSettingsDataDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		return false
	}
	return dataDirLooksPrepared(dir) || looksLikePwnboxData(dir)
}

func validRegisteredDataDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	return filepath.IsAbs(dir) && looksLikePwnboxData(dir)
}

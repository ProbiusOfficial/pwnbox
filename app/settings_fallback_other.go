//go:build !windows

package main

func applyRegisteredSettingsFallback(s appSettings) appSettings {
	return s
}

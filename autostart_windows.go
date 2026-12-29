//go:build windows && !headless

package main

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

const runRegKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const runAppName = "DLNA_TT"

func isAutoStartEnabled() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	val, _, err := k.GetStringValue(runAppName)
	return err == nil && val != ""
}

func setAutoStartEnabled(enabled bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runRegKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if !enabled {
		err = k.DeleteValue(runAppName)
		if err == registry.ErrNotExist {
			return nil
		}
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	absExe, err := filepath.Abs(exe)
	if err != nil {
		absExe = exe
	}
	return k.SetStringValue(runAppName, `"`+absExe+`"`)
}

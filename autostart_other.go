//go:build !windows && !headless

package main

import "errors"

func isAutoStartEnabled() bool {
	return false
}

func setAutoStartEnabled(enabled bool) error {
	if enabled {
		return errors.New("当前平台暂不支持开机自启")
	}
	return nil
}

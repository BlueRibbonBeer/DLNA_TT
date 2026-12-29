//go:build !windows && !headless

package main

import _ "embed"

//go:embed build/appicon.png
var trayIcon []byte

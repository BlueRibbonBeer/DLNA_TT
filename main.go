package main

import (
	"embed"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend
var assets embed.FS

//go:embed build/windows/icon.ico
var trayIcon []byte

func main() {
	app := NewApp(trayIcon)

	err := wails.Run(&options.App{
		Title:             "DLNA_TT — DLNA 投屏接收与下载器",
		Width:             1180,
		Height:            1100,
		MinWidth:          900,
		MinHeight:         620,
		HideWindowOnClose: true,
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: "dlna_tt-f47ac10b-58cc-4372-a567-0e02b2c3d479",
			OnSecondInstanceLaunch: func(secondInstanceData options.SecondInstanceData) {
				app.showWindow()
			},
		},
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 243, G: 244, B: 246, A: 1},
		OnStartup:        app.startup,
		OnBeforeClose:    app.beforeClose,
		OnShutdown:       app.shutdown,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
	}
}

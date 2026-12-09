package main

import (
	"embed"
	"log"
	"strings"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed assets/icons/CSQTT.ico
var trayIcon []byte

//go:embed VERSION
var version string

const mtsInstanceID = "{9D8383B8-56A7-4E25-A082-25A62E8D0F18}"

func main() {
	waitForPrevious()
	app := NewApp(appDirectory(), strings.TrimSpace(version), hasArgument("--smoke"))
	err := wails.Run(&options.App{Title: "CSQTT MTS Link", Width: 1180, Height: 840, MinWidth: 880, MinHeight: 620, Frameless: true, BackgroundColour: &options.RGBA{R: 20, G: 21, B: 23, A: 255}, AssetServer: &assetserver.Options{Assets: assets}, OnStartup: app.startup, OnDomReady: app.domReady, OnBeforeClose: app.beforeClose, OnShutdown: app.shutdown, Bind: []interface{}{app}, SingleInstanceLock: &options.SingleInstanceLock{UniqueId: mtsInstanceID, OnSecondInstanceLaunch: func(options.SecondInstanceData) { app.restoreWindow() }}})
	if err != nil {
		log.Fatal(err)
	}
}

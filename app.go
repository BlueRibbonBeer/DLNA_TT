//go:build !headless

package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync/atomic"

	"dlna_tt/internal/applog"
	"dlna_tt/internal/dlna"
	"dlna_tt/internal/downloader"
	"dlna_tt/internal/intercom"
	"dlna_tt/internal/player"

	"github.com/energye/systray"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

type AppSettings struct {
	SelectedIP  string `json:"selectedIp,omitempty"`
	DownloadDir string `json:"downloadDir,omitempty"`
	DeviceName  string `json:"deviceName,omitempty"`
	DeviceUUID  string `json:"deviceUuid,omitempty"`
}

type InitialState struct {
	Tasks              []downloader.DownloadTask `json:"tasks"`
	MediaState         dlna.MediaState           `json:"mediaState"`
	Interfaces         []dlna.NetInterface       `json:"interfaces"`
	CurrentIP          string                    `json:"currentIp"`
	Port               int                       `json:"port"`
	DownloadDir        string                    `json:"downloadDir"`
	DefaultDownloadDir string                    `json:"defaultDownloadDir"`
	DeviceName         string                    `json:"deviceName"`
	DefaultDeviceName  string                    `json:"defaultDeviceName"`
	Volume             int                       `json:"volume"`
	Muted              bool                      `json:"muted"`
	SSDPError          string                    `json:"ssdpError,omitempty"`
	AutoStart          bool                      `json:"autoStart"`
	HasSubscribers     bool                      `json:"hasSubscribers"`
	Headless           bool                      `json:"headless"`
	AudioDevice        string                    `json:"audioDevice,omitempty"`
	AudioDevices       []player.AudioDevice      `json:"audioDevices,omitempty"`
	Intercom           IntercomState             `json:"intercom"`
	HTTPSPort          int                       `json:"httpsPort,omitempty"`
	HTTPSError         string                    `json:"httpsError,omitempty"`
}

type SaveSettingsResult struct {
	OK          bool   `json:"ok"`
	IP          string `json:"ip"`
	DownloadDir string `json:"downloadDir"`
	SSDPOK      bool   `json:"ssdpOk"`
	Error       string `json:"error,omitempty"`
}

type BrowseDirResult struct {
	OK       bool   `json:"ok"`
	Path     string `json:"path,omitempty"`
	Canceled bool   `json:"canceled,omitempty"`
	Error    string `json:"error,omitempty"`
}

// App is the main Wails application struct.
type App struct {
	ctx                context.Context
	baseDir            string
	settingsPath       string
	defaultDownloadDir string
	trayIcon           []byte
	webAssets          embed.FS
	sse                *sseHub
	forceQuit          atomic.Bool
	ssdpError          string
	logBuf             *applog.RingBuffer
	dl                 *downloader.Downloader
	server             *dlna.Server
	intercom           *intercomManager
	httpsPort          int
	httpsError         string
}

// NewApp creates a new App instance.
func NewApp(trayIcon []byte, webAssets embed.FS) *App {
	baseDir := resolveBaseDir()
	logBuf := applog.NewRingBuffer(300)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))
	return &App{
		baseDir:            baseDir,
		settingsPath:       filepath.Join(baseDir, "settings.json"),
		defaultDownloadDir: dlna.ResolveDefaultDownloadDir(baseDir),
		trayIcon:           trayIcon,
		webAssets:          webAssets,
		sse:                newSSEHub(),
		logBuf:             logBuf,
	}
}

func resolveBaseDir() string {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	exe, err := os.Executable()
	if err != nil {
		return cwd
	}
	exeDir := filepath.Dir(exe)
	tempDir := os.TempDir()
	if strings.HasPrefix(strings.ToLower(exeDir), strings.ToLower(tempDir)) ||
		strings.Contains(strings.ToLower(exeDir), "go-build") {
		return cwd
	}
	// If running from build/bin during local dev where go.mod is in cwd, prefer cwd if go.mod exists
	if _, err := os.Stat(filepath.Join(cwd, "go.mod")); err == nil &&
		strings.HasSuffix(strings.ToLower(exeDir), filepath.Join("build", "bin")) {
		return cwd
	}
	return exeDir
}

func (a *App) Emit(eventName string, data ...interface{}) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, eventName, data...)
	}
	if a.sse != nil {
		var payload interface{}
		if len(data) > 0 {
			payload = data[0]
		}
		a.sse.broadcast(eventName, payload)
	}
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	saved := a.loadSettings()

	dlDir := a.defaultDownloadDir
	if strings.TrimSpace(saved.DownloadDir) != "" {
		if abs, err := filepath.Abs(strings.TrimSpace(saved.DownloadDir)); err == nil {
			dlDir = abs
		}
	}

	bindIP := dlna.GetLocalIP(saved.SelectedIP)
	deviceName := strings.TrimSpace(saved.DeviceName)
	if deviceName == "" {
		deviceName = dlna.GetDefaultDeviceName()
	}
	deviceUUID := strings.TrimSpace(saved.DeviceUUID)
	if deviceUUID == "" {
		deviceUUID = newUUIDv4()
		saved.DeviceUUID = deviceUUID
		if err := a.saveSettingsToDisk(saved); err != nil {
			log.Printf("[App] Failed to persist generated DeviceUUID: %v", err)
		} else {
			log.Printf("[App] Generated unique DeviceUUID: %s", deviceUUID)
		}
	}

	a.dl = downloader.New(dlDir, func(tasks []downloader.DownloadTask) {
		a.Emit("tasks", tasks)
	})

	a.server = dlna.NewServer(bindIP, deviceName, deviceUUID, a.dl, a)
	a.registerWebRoutes(a.server, a.webAssets)
	a.initIntercom()
	if err := a.server.Start(); err != nil {
		a.ssdpError = err.Error()
		log.Printf("[App] SSDP startup warning: %v", err)
	}
	if port, err := a.startIntercomHTTPS(); err != nil {
		a.httpsError = err.Error()
		log.Printf("[App] HTTPS startup warning: %v", err)
	} else {
		a.httpsPort = port
		log.Printf("[App] Voice broadcast (喊话) HTTPS ready: https://%s:%d/", a.server.GetIP(), port)
	}

	go a.startTray()
}

func (a *App) startTray() {
	systray.Run(func() {
		if len(a.trayIcon) > 0 {
			systray.SetIcon(a.trayIcon)
		}
		systray.SetTitle("DLNA_TT")
		systray.SetTooltip("DLNA_TT — DLNA 投屏接收与下载器")

		systray.SetOnClick(func(menu systray.IMenu) {
			a.showWindow()
		})
		systray.SetOnDClick(func(menu systray.IMenu) {
			a.showWindow()
		})
		systray.SetOnRClick(func(menu systray.IMenu) {
			_ = menu.ShowMenu()
		})

		mShow := systray.AddMenuItem("显示主窗口", "恢复并显示 DLNA_TT 窗口")
		mShow.Click(func() {
			a.showWindow()
		})
		systray.AddSeparator()
		mPlayPause := systray.AddMenuItem("播放 / 暂停", "切换当前播放状态")
		mPlayPause.Click(func() {
			a.Emit("tray-toggle-play")
		})
		mNext := systray.AddMenuItem("下一曲", "切换到下一首或触发手机推送")
		mNext.Click(func() {
			a.NextTrack()
		})
		mOpenDir := systray.AddMenuItem("打开下载文件夹", "在文件管理器中打开保存目录")
		mOpenDir.Click(func() {
			_ = a.OpenDownloadDir()
		})
		systray.AddSeparator()
		mQuit := systray.AddMenuItem("退出程序", "停止 DLNA 服务并退出")
		mQuit.Click(func() {
			a.quitApp()
		})
	}, nil)
}

func (a *App) showWindow() {
	if a.ctx == nil {
		return
	}
	runtime.WindowShow(a.ctx)
	runtime.WindowUnminimise(a.ctx)
}

// HideToTray hides the main window to the system tray.
func (a *App) HideToTray() {
	if a.ctx != nil {
		runtime.WindowHide(a.ctx)
	}
}

func (a *App) quitApp() {
	a.forceQuit.Store(true)
	systray.Quit()
	if a.ctx != nil {
		runtime.Quit(a.ctx)
	}
}

func (a *App) beforeClose(ctx context.Context) bool {
	if a.forceQuit.Load() {
		return false
	}
	runtime.WindowHide(ctx)
	return true
}

func (a *App) shutdown(ctx context.Context) {
	systray.Quit()
	if a.intercom != nil {
		a.intercom.close()
	}
	if a.server != nil {
		a.server.Stop()
	}
	intercom.CleanupTempDir()
}

// intercomPlay is the desktop platform hook: playback happens in the Wails
// window (and any open browser client) driven by the emitted "intercom-play" event.
func (a *App) intercomPlay(clip *intercom.Clip, st IntercomState) error {
	return nil
}

// intercomEnd is the desktop platform hook; clients duck/restore their own audio.
func (a *App) intercomEnd(id string, interrupted bool) {}

func (a *App) loadSettings() AppSettings {
	raw, err := os.ReadFile(a.settingsPath)
	if err != nil {
		return AppSettings{}
	}
	var s AppSettings
	if err := json.Unmarshal(raw, &s); err != nil {
		return AppSettings{}
	}
	return s
}

func (a *App) saveSettingsToDisk(s AppSettings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(a.settingsPath, data, 0644)
}

// GetInitialState returns the initial state for the frontend.
func (a *App) GetInitialState() InitialState {
	vol, muted := a.server.GetVolume()
	return InitialState{
		Tasks:              a.dl.GetTasks(),
		MediaState:         a.server.GetMediaState(),
		Interfaces:         dlna.GetAllIPs(),
		CurrentIP:          a.server.GetIP(),
		Port:               a.server.GetPort(),
		DownloadDir:        a.dl.GetDownloadDir(),
		DefaultDownloadDir: a.defaultDownloadDir,
		DeviceName:         a.server.GetDeviceName(),
		DefaultDeviceName:  dlna.GetDefaultDeviceName(),
		Volume:             vol,
		Muted:              muted,
		SSDPError:          a.ssdpError,
		AutoStart:          isAutoStartEnabled(),
		HasSubscribers:     a.server.HasSubscribers(),
		Intercom:           a.GetIntercomState(),
		HTTPSPort:          a.httpsPort,
		HTTPSError:         a.httpsError,
	}
}

// GetLogs returns buffered application logs.
func (a *App) GetLogs() []string {
	if a.logBuf == nil {
		return nil
	}
	return a.logBuf.Lines()
}

// ClearLogs clears buffered application logs.
func (a *App) ClearLogs() {
	if a.logBuf != nil {
		a.logBuf.Clear()
	}
}

// ScanLocalFiles rescans the current download directory for media files.
func (a *App) ScanLocalFiles() {
	if a.dl != nil {
		a.dl.ScanLocalFiles()
	}
}

// HasSubscribers returns whether any phone is currently subscribed to AVTransport events.
func (a *App) HasSubscribers() bool {
	return a.server.HasSubscribers()
}

func (a *App) ClearQueue() {
	a.dl.ClearQueue()
}

func (a *App) PauseTask(id string) {
	a.dl.PauseTask(id)
}

func (a *App) ResumeTask(id string) {
	a.dl.ResumeTask(id)
}

func (a *App) RemoveTask(id string) {
	a.dl.RemoveTask(id)
}

func (a *App) ReportPlayProgress(currentTime, duration float64) {
	a.server.UpdatePlayProgress(currentTime, duration)
}

func (a *App) ReportPlayerStateChange(state string) {
	a.server.UpdatePlayerState(state)
}

func (a *App) ReportPlayerMediaChange(uri, title, creator, albumArt string) {
	a.server.UpdatePlayerMedia(uri, title, creator, albumArt)
}

func (a *App) ReportPlayerEnded() {
	a.server.HandlePlayerEnded()
}

// NextTrack triggers next track on preloaded media or notifies the phone that playback ended.
func (a *App) NextTrack() string {
	return a.server.TriggerNextTrack()
}

// ReportPlayerVolumeChange syncs desktop player volume/mute back to RenderingControl.
func (a *App) ReportPlayerVolumeChange(volume int, muted bool) {
	a.server.UpdatePlayerVolume(volume, muted)
}

// OpenDownloadDir opens the current download directory in the OS file manager.
func (a *App) OpenDownloadDir() error {
	dir := a.dl.GetDownloadDir()
	_ = os.MkdirAll(dir, 0755)
	switch goruntime.GOOS {
	case "windows":
		return exec.Command("explorer", dir).Start()
	case "darwin":
		return exec.Command("open", dir).Start()
	default:
		return exec.Command("xdg-open", dir).Start()
	}
}

func (a *App) RefreshInterfaces() []dlna.NetInterface {
	ips := dlna.GetAllIPs()
	a.Emit("network-interfaces", map[string]interface{}{
		"interfaces": ips,
		"currentIp":  a.server.GetIP(),
		"port":       a.server.GetPort(),
	})
	return ips
}

// BrowseDownloadDir opens the native OS folder picker dialog.
func (a *App) BrowseDownloadDir() BrowseDirResult {
	chosen, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title:            "请选择音乐保存目录",
		DefaultDirectory: a.dl.GetDownloadDir(),
	})
	if err != nil {
		return BrowseDirResult{OK: false, Error: err.Error()}
	}
	if strings.TrimSpace(chosen) == "" {
		return BrowseDirResult{OK: true, Canceled: true}
	}
	return BrowseDirResult{OK: true, Path: chosen}
}

// SaveSettings persists network interface, download directory, device name, and autostart settings.
func (a *App) SaveSettings(selectedIP, downloadDir, deviceName string, autoStart bool) SaveSettingsResult {
	ips := dlna.GetAllIPs()
	nextIP := strings.TrimSpace(selectedIP)
	if nextIP == "" {
		nextIP = a.server.GetIP()
	}
	found := false
	for _, item := range ips {
		if item.Address == nextIP {
			found = true
			break
		}
	}
	if !found {
		return SaveSettingsResult{OK: false, Error: "未找到指定的网卡 IP: " + nextIP}
	}

	nextDir := strings.TrimSpace(downloadDir)
	if nextDir == "" {
		nextDir = a.defaultDownloadDir
	}
	if err := a.dl.SetDownloadDir(nextDir); err != nil {
		return SaveSettingsResult{OK: false, Error: "设置保存目录失败: " + err.Error()}
	}
	actualDir := a.dl.GetDownloadDir()

	nextName := strings.TrimSpace(deviceName)
	if nextName == "" {
		nextName = dlna.GetDefaultDeviceName()
	}

	if err := setAutoStartEnabled(autoStart); err != nil {
		return SaveSettingsResult{OK: false, Error: "设置开机自启失败: " + err.Error()}
	}

	ssdpOK := true
	var ssdpErr string
	ipChanged := nextIP != a.server.GetIP()
	nameChanged := nextName != a.server.GetDeviceName()

	if ipChanged {
		if err := a.server.SwitchInterface(nextIP); err != nil {
			ssdpOK = false
			ssdpErr = err.Error()
		}
	}
	if nameChanged {
		if err := a.server.SetDeviceName(nextName); err != nil {
			ssdpOK = false
			ssdpErr = err.Error()
		}
	}
	if ssdpOK && (ipChanged || nameChanged) {
		a.ssdpError = ""
	} else if !ssdpOK {
		a.ssdpError = ssdpErr
	}

	if err := a.saveSettingsToDisk(AppSettings{
		SelectedIP:  a.server.GetIP(),
		DownloadDir: actualDir,
		DeviceName:  a.server.GetDeviceName(),
		DeviceUUID:  a.server.GetDeviceUUID(),
	}); err != nil {
		return SaveSettingsResult{OK: false, Error: "保存配置文件失败: " + err.Error()}
	}

	a.Emit("network-interfaces", map[string]interface{}{
		"interfaces": ips,
		"currentIp":  a.server.GetIP(),
		"port":       a.server.GetPort(),
	})
	a.Emit("settings", map[string]interface{}{
		"selectedIp":         a.server.GetIP(),
		"downloadDir":        actualDir,
		"defaultDownloadDir": a.defaultDownloadDir,
		"deviceName":         a.server.GetDeviceName(),
		"defaultDeviceName":  dlna.GetDefaultDeviceName(),
		"autoStart":          isAutoStartEnabled(),
		"ssdpError":          a.ssdpError,
	})

	return SaveSettingsResult{
		OK:          true,
		IP:          a.server.GetIP(),
		DownloadDir: actualDir,
		SSDPOK:      ssdpOK,
		Error:       ssdpErr,
	}
}

func (a *App) ListAudioDevices() []player.AudioDevice {
	return nil
}

func (a *App) SetAudioDevice(device string) error {
	return nil
}

func (a *App) ConnectBluetooth(mac string) error {
	return nil
}

func (a *App) ScanBluetooth() ([]player.ScannedBluetoothDevice, error) {
	return nil, nil
}

func (a *App) PairAndSwitchBluetooth(mac string) (string, error) {
	return "", nil
}

func (a *App) RemoteControl(action, url string, value float64) error {
	return nil
}

func newUUIDv4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

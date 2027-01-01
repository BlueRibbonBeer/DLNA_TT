//go:build headless

package main

import (
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"dlna_tt/internal/applog"
	"dlna_tt/internal/dlna"
	"dlna_tt/internal/downloader"
	"dlna_tt/internal/intercom"
	"dlna_tt/internal/player"
)

//go:embed all:frontend
var assets embed.FS

type AppSettings struct {
	SelectedIP  string `json:"selectedIp,omitempty"`
	DownloadDir string `json:"downloadDir,omitempty"`
	DeviceName  string `json:"deviceName,omitempty"`
	DeviceUUID  string `json:"deviceUuid,omitempty"`
	AudioDevice string `json:"audioDevice,omitempty"`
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

type App struct {
	baseDir            string
	settingsPath       string
	defaultDownloadDir string
	sse                *sseHub
	ssdpError          string
	logBuf             *applog.RingBuffer
	dl                 *downloader.Downloader
	server             *dlna.Server
	mpv                *player.MPVPlayer
	audioDevice        string

	intercom   *intercomManager
	httpsPort  int
	httpsError string
	icMu       sync.Mutex
	icSnap     intercomSnapshot
	icPath     string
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
	return filepath.Dir(exe)
}

func main() {
	flagIP := flag.String("ip", "", "Bind IPv4 address for DLNA/HTTP")
	flagDir := flag.String("dir", "", "Download directory path")
	flagName := flag.String("name", "", "DLNA device friendly name")
	flagAudio := flag.String("audio", "", "mpv audio-device string (e.g. alsa/plughw:0,0 or alsa/bluealsa:DEV=...,PROFILE=a2dp)")
	flag.Parse()

	baseDir := resolveBaseDir()
	logBuf := applog.NewRingBuffer(300)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))

	app := &App{
		baseDir:            baseDir,
		settingsPath:       filepath.Join(baseDir, "settings.json"),
		defaultDownloadDir: dlna.ResolveDefaultDownloadDir(baseDir),
		sse:                newSSEHub(),
		logBuf:             logBuf,
	}

	saved := app.loadSettings()

	dlDir := app.defaultDownloadDir
	if strings.TrimSpace(*flagDir) != "" {
		dlDir = strings.TrimSpace(*flagDir)
	} else if strings.TrimSpace(saved.DownloadDir) != "" {
		dlDir = strings.TrimSpace(saved.DownloadDir)
	}
	if abs, err := filepath.Abs(dlDir); err == nil {
		dlDir = abs
	}

	selectedIP := strings.TrimSpace(saved.SelectedIP)
	if strings.TrimSpace(*flagIP) != "" {
		selectedIP = strings.TrimSpace(*flagIP)
	}
	bindIP := dlna.GetLocalIP(selectedIP)

	deviceName := strings.TrimSpace(saved.DeviceName)
	if strings.TrimSpace(*flagName) != "" {
		deviceName = strings.TrimSpace(*flagName)
	}
	if deviceName == "" {
		deviceName = dlna.GetDefaultDeviceName()
	}

	deviceUUID := strings.TrimSpace(saved.DeviceUUID)
	if deviceUUID == "" {
		deviceUUID = newUUIDv4()
		saved.DeviceUUID = deviceUUID
		_ = app.saveSettingsToDisk(saved)
	}

	audioDev := strings.TrimSpace(saved.AudioDevice)
	if strings.TrimSpace(*flagAudio) != "" {
		audioDev = strings.TrimSpace(*flagAudio)
	}
	if audioDev == "" {
		// Prefer connected Bluetooth sink if available, otherwise first ALSA device
		devs := player.ListAudioDevices()
		for _, d := range devs {
			if d.Kind == "bluetooth" && d.Connected {
				audioDev = d.ID
				break
			}
		}
		if audioDev == "" && len(devs) > 0 {
			audioDev = devs[0].ID
		}
	}
	app.audioDevice = audioDev

	app.dl = downloader.New(dlDir, func(tasks []downloader.DownloadTask) {
		app.Emit("tasks", tasks)
	})

	app.server = dlna.NewServer(bindIP, deviceName, deviceUUID, app.dl, app)
	app.registerWebRoutes(app.server, assets)
	app.initIntercom()

	vol, muted := app.server.GetVolume()
	app.mpv = player.NewMPVPlayer(audioDev, vol, muted, player.Callbacks{
		OnProgress: func(cur, dur float64) {
			app.server.UpdatePlayProgress(cur, dur)
			app.Emit("player-progress", map[string]float64{
				"currentTime": cur,
				"duration":    dur,
			})
		},
		OnStateChange: func(state string) {
			app.server.UpdatePlayerState(state)
		},
		OnEnded: func() {
			app.server.HandlePlayerEnded()
		},
	})
	if err := app.mpv.Start(); err != nil {
		log.Printf("[Headless] Warning: mpv failed to start: %v", err)
	}

	if err := app.server.Start(); err != nil {
		app.ssdpError = err.Error()
		log.Printf("[Headless] SSDP startup warning: %v", err)
	}
	if port, err := app.startIntercomHTTPS(); err != nil {
		app.httpsError = err.Error()
		log.Printf("[Headless] HTTPS startup warning: %v", err)
	} else {
		app.httpsPort = port
		log.Printf("[Headless] Secure Web UI (麦克风喊话): https://%s:%d/", app.server.GetIP(), port)
	}

	log.Printf("[Headless] DLNA_TT running! Web UI: http://%s:%d/ | Audio: %q", app.server.GetIP(), app.server.GetPort(), app.audioDevice)

	stopWatchdog := make(chan struct{})
	go app.bluetoothWatchdog(stopWatchdog)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	close(stopWatchdog)
	log.Println("[Headless] Shutting down...")
	if app.intercom != nil {
		app.intercom.close()
	}
	intercom.CleanupTempDir()
	if app.mpv != nil {
		app.mpv.StopProcess()
	}
	if app.server != nil {
		app.server.Stop()
	}
}

func (a *App) Emit(eventName string, data ...interface{}) {
	// A user/phone media command always wins over an active intercom broadcast.
	if a.intercom != nil && isMediaControlEvent(eventName) && a.intercom.isActive() {
		a.intercom.interrupt()
	}
	if a.mpv != nil {
		switch eventName {
		case "play-now":
			if len(data) > 0 {
				if m, ok := data[0].(map[string]interface{}); ok {
					if urlStr, ok := m["url"].(string); ok && urlStr != "" {
						if err := a.mpv.PlayURL(urlStr); err != nil {
							log.Printf("[Headless] mpv PlayURL error: %v", err)
						}
					}
				}
			}
		case "dlna-play":
			if err := a.mpv.Play(); err != nil {
				log.Printf("[Headless] mpv Play error: %v", err)
			}
		case "dlna-pause":
			if err := a.mpv.Pause(); err != nil {
				log.Printf("[Headless] mpv Pause error: %v", err)
			}
		case "dlna-stop":
			if err := a.mpv.Stop(); err != nil {
				log.Printf("[Headless] mpv Stop error: %v", err)
			}
		case "dlna-seek":
			if len(data) > 0 {
				if secs, ok := data[0].(float64); ok {
					if err := a.mpv.Seek(secs); err != nil {
						log.Printf("[Headless] mpv Seek error: %v", err)
					}
				}
			}
		case "dlna-volume":
			if len(data) > 0 {
				if vol, ok := data[0].(int); ok {
					_ = a.mpv.SetVolume(vol)
				}
			}
		case "dlna-mute":
			if len(data) > 0 {
				if muted, ok := data[0].(bool); ok {
					_ = a.mpv.SetMuted(muted)
				}
			}
		}
	}

	if a.sse != nil {
		var payload interface{}
		if len(data) > 0 {
			payload = data[0]
		}
		a.sse.broadcast(eventName, payload)
	}
}

func (a *App) loadSettings() AppSettings {
	raw, err := os.ReadFile(a.settingsPath)
	if err != nil {
		return AppSettings{}
	}
	var s AppSettings
	_ = json.Unmarshal(raw, &s)
	return s
}

func (a *App) saveSettingsToDisk(s AppSettings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(a.settingsPath, data, 0644)
}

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
		AutoStart:          false,
		HasSubscribers:     a.server.HasSubscribers(),
		Headless:           true,
		AudioDevice:        a.audioDevice,
		AudioDevices:       player.ListAudioDevices(),
		Intercom:           a.GetIntercomState(),
		HTTPSPort:          a.httpsPort,
		HTTPSError:         a.httpsError,
	}
}

func (a *App) GetLogs() []string {
	if a.logBuf == nil {
		return nil
	}
	return a.logBuf.Lines()
}

func (a *App) ClearLogs() {
	if a.logBuf != nil {
		a.logBuf.Clear()
	}
}

func (a *App) ScanLocalFiles() {
	if a.dl != nil {
		a.dl.ScanLocalFiles()
	}
}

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

func (a *App) NextTrack() string {
	return a.server.TriggerNextTrack()
}

func (a *App) ReportPlayerVolumeChange(volume int, muted bool) {
	a.server.UpdatePlayerVolume(volume, muted)
}

func (a *App) OpenDownloadDir() error {
	return errors.New("无头 NAS 模式不支持打开本地文件管理器")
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
		AudioDevice: a.audioDevice,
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
		"autoStart":          false,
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
	return player.ListAudioDevices()
}

func (a *App) SetAudioDevice(device string) error {
	device = strings.TrimSpace(device)
	a.audioDevice = device
	if a.mpv != nil {
		if err := a.mpv.SetAudioDevice(device); err != nil {
			return err
		}
	}
	_ = a.saveSettingsToDisk(AppSettings{
		SelectedIP:  a.server.GetIP(),
		DownloadDir: a.dl.GetDownloadDir(),
		DeviceName:  a.server.GetDeviceName(),
		DeviceUUID:  a.server.GetDeviceUUID(),
		AudioDevice: a.audioDevice,
	})
	a.Emit("audio-device", device)
	return nil
}

func (a *App) ConnectBluetooth(mac string) error {
	return player.ConnectBluetooth(mac)
}

func (a *App) bluetoothWatchdog(stopCh <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	failCount := 0
	lastDev := ""
	ticks := 0
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			dev := a.audioDevice
			if dev != lastDev {
				lastDev = dev
				failCount = 0
				ticks = 0
			}
			if !strings.HasPrefix(dev, "alsa/bluealsa:DEV=") {
				continue
			}
			ticks++
			// Back off when target speaker stays offline: after 3 failures check every 30s, after 6 check every 60s
			if failCount >= 6 && ticks%6 != 0 {
				continue
			} else if failCount >= 3 && ticks%3 != 0 {
				continue
			}
			rest := strings.TrimPrefix(dev, "alsa/bluealsa:DEV=")
			mac := strings.SplitN(rest, ",", 2)[0]
			if mac == "" {
				continue
			}
			reconnected, err := player.EnsureBluetoothConnected(mac)
			if err != nil {
				failCount++
				continue
			}
			failCount = 0
			if reconnected {
				log.Printf("[Bluetooth] Auto-reconnected to %s", mac)
				if a.mpv != nil {
					_ = a.mpv.SetAudioDevice(dev)
				}
				a.Emit("audio-devices", player.ListAudioDevices())
			}
		}
	}
}

func (a *App) ScanBluetooth() ([]player.ScannedBluetoothDevice, error) {
	return player.ScanBluetooth(6)
}

func (a *App) PairAndSwitchBluetooth(mac string) (string, error) {
	if err := player.PairAndConnectBluetooth(mac); err != nil {
		return "", err
	}
	devID := fmt.Sprintf("alsa/bluealsa:DEV=%s,PROFILE=a2dp", strings.TrimSpace(mac))
	if err := a.SetAudioDevice(devID); err != nil {
		return devID, err
	}
	return devID, nil
}

func (a *App) RemoteControl(action, url string, value float64) error {
	if a.mpv == nil {
		return errors.New("mpv 播放器未启动")
	}
	// Web UI remote-control commands bypass Emit(), so they must interrupt an
	// active intercom broadcast here as well (user commands always win).
	switch action {
	case "play-url", "play", "pause", "stop", "seek":
		a.interruptIntercomForControl()
	}
	switch action {
	case "play-url":
		return a.mpv.PlayURL(url)
	case "play":
		return a.mpv.Play()
	case "pause":
		return a.mpv.Pause()
	case "stop":
		return a.mpv.Stop()
	case "seek":
		return a.mpv.Seek(value)
	case "volume":
		vol := int(value)
		a.server.UpdatePlayerVolume(vol, false)
		return a.mpv.SetVolume(vol)
	case "mute":
		muted := value > 0
		vol, _ := a.server.GetVolume()
		a.server.UpdatePlayerVolume(vol, muted)
		return a.mpv.SetMuted(muted)
	default:
		return fmt.Errorf("unknown action: %s", action)
	}
}

func newUUIDv4() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

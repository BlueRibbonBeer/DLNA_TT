package main

import (
	"context"
	"encoding/base64"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dlna_tt/internal/dlna"
	"dlna_tt/internal/intercom"
)

// IntercomState is the current voice-broadcast ("喊话") state exposed to clients.
type IntercomState struct {
	State     string  `json:"state"` // "idle" or "playing"
	ID        string  `json:"id,omitempty"`
	From      string  `json:"from,omitempty"`
	Duration  float64 `json:"duration,omitempty"`
	StartedAt int64   `json:"startedAt,omitempty"`
	URL       string  `json:"url,omitempty"`
}

// IntercomSendResult is the result of uploading a recorded clip.
type IntercomSendResult struct {
	OK    bool   `json:"ok"`
	Busy  bool   `json:"busy,omitempty"`
	ID    string `json:"id,omitempty"`
	Error string `json:"error,omitempty"`
}

// IntercomPlayPayload is broadcast with the "intercom-play" event.
type IntercomPlayPayload struct {
	ID       string  `json:"id"`
	URL      string  `json:"url"`
	From     string  `json:"from"`
	Duration float64 `json:"duration"`
}

// intercomManager coordinates clip storage, busy-state and the finalization timer.
// Platform-specific playback hooks (intercomPlay / intercomEnd) are implemented
// in app.go (desktop) and headless_app.go (NAS).
type intercomManager struct {
	mu     sync.Mutex
	store  *intercom.Store
	emit   func(eventName string, data ...interface{})
	play   func(clip *intercom.Clip, st IntercomState) error
	onEnd  func(id string, interrupted bool)
	active *IntercomState
	timer  *time.Timer
	stopCh chan struct{}
	once   sync.Once
}

func newIntercomManager(app *App) *intercomManager {
	m := &intercomManager{
		store:  intercom.NewStore(intercom.DefaultMaxClips, intercom.DefaultClipTTL),
		emit:   app.Emit,
		play:   app.intercomPlay,
		onEnd:  app.intercomEnd,
		stopCh: make(chan struct{}),
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopCh:
				return
			case <-ticker.C:
				m.store.Cleanup()
			}
		}
	}()
	return m
}

func (m *intercomManager) close() {
	m.once.Do(func() { close(m.stopCh) })
}

func (m *intercomManager) snapshot() IntercomState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return IntercomState{State: "idle"}
	}
	return *m.active
}

func (m *intercomManager) isActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active != nil
}

func (m *intercomManager) armTimerLocked(id string, d time.Duration) {
	if m.timer != nil {
		m.timer.Stop()
	}
	m.timer = time.AfterFunc(d, func() { m.finish(id) })
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}

func (m *intercomManager) send(mime, from string, data []byte, duration float64) IntercomSendResult {
	m.mu.Lock()
	if m.active != nil {
		m.mu.Unlock()
		return IntercomSendResult{OK: false, Busy: true, Error: "正在喊话中，请稍候"}
	}
	clip, err := m.store.Put(mime, data, duration)
	if err != nil {
		m.mu.Unlock()
		return IntercomSendResult{OK: false, Error: err.Error()}
	}
	if strings.TrimSpace(from) == "" {
		from = "局域网客户端"
	}
	from = truncateRunes(from, 24)
	url := "/api/intercom/audio?id=" + clip.ID
	st := IntercomState{
		State:     "playing",
		ID:        clip.ID,
		From:      from,
		Duration:  clip.Duration,
		StartedAt: time.Now().UnixMilli(),
		URL:       url,
	}
	m.active = &st
	// Natural end of the broadcast: reported clip duration plus a small tail
	// (covers decoder/startup latency so the end of the voice is never cut).
	// Headless pause/resume mode may finish earlier via mpv's end-of-file event.
	dur := clip.Duration
	if dur <= 0 || dur > intercom.MaxClipSeconds {
		dur = intercom.MaxClipSeconds
	}
	m.armTimerLocked(clip.ID, time.Duration((dur+0.8)*float64(time.Second)))
	m.mu.Unlock()

	m.emit("intercom-state", st)
	m.emit("intercom-play", IntercomPlayPayload{ID: clip.ID, URL: url, From: from, Duration: clip.Duration})

	if err := m.play(clip, st); err != nil {
		log.Printf("[Intercom] Playback start failed: %v", err)
		m.finish(clip.ID)
		return IntercomSendResult{OK: false, Error: "启动喊话播放失败: " + err.Error()}
	}
	return IntercomSendResult{OK: true, ID: clip.ID}
}

// finish ends the active intercom clip naturally (mpv finished, client reported
// completion, or the duration timer elapsed) and triggers platform cleanup.
func (m *intercomManager) finish(id string) {
	m.mu.Lock()
	if m.active == nil || (id != "" && m.active.ID != id) {
		m.mu.Unlock()
		return
	}
	doneID := m.active.ID
	m.active = nil
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.mu.Unlock()

	if m.onEnd != nil {
		m.onEnd(doneID, false)
	}
	m.emit("intercom-end", map[string]interface{}{"id": doneID})
	m.emit("intercom-state", IntercomState{State: "idle"})
}

// interrupt ends the active intercom clip because a user/media command took
// over (e.g. the phone paused or switched track while an intercom clip played).
func (m *intercomManager) interrupt() {
	m.mu.Lock()
	if m.active == nil {
		m.mu.Unlock()
		return
	}
	doneID := m.active.ID
	m.active = nil
	if m.timer != nil {
		m.timer.Stop()
		m.timer = nil
	}
	m.mu.Unlock()

	if m.onEnd != nil {
		m.onEnd(doneID, true)
	}
	m.emit("intercom-end", map[string]interface{}{"id": doneID, "interrupted": true})
	m.emit("intercom-state", IntercomState{State: "idle"})
}

// isMediaControlEvent reports whether an emitted event replaces/stops playback
// and therefore must interrupt an active intercom clip.
func isMediaControlEvent(eventName string) bool {
	switch eventName {
	case "play-now", "dlna-play", "dlna-pause", "dlna-stop", "dlna-seek":
		return true
	}
	return false
}

// initIntercom prepares the intercom manager. Must be called during startup
// before GetInitialState / any HTTP request is served.
func (a *App) initIntercom() {
	intercom.CleanupTempDir()
	a.intercom = newIntercomManager(a)
}

// GetIntercomState returns the current intercom state (Wails binding + /api/intercom/state).
func (a *App) GetIntercomState() IntercomState {
	if a.intercom == nil {
		return IntercomState{State: "idle"}
	}
	return a.intercom.snapshot()
}

// SendIntercom accepts a base64-encoded recording from the Wails desktop UI.
func (a *App) SendIntercom(base64Data, mime, from string, duration float64) IntercomSendResult {
	if a.intercom == nil {
		return IntercomSendResult{OK: false, Error: "喊话服务尚未初始化"}
	}
	base64Data = strings.TrimSpace(base64Data)
	if len(base64Data) > base64.StdEncoding.EncodedLen(intercom.MaxClipBytes)+16 {
		return IntercomSendResult{OK: false, Error: "录音数据超过大小上限（5MB）"}
	}
	raw, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		return IntercomSendResult{OK: false, Error: "录音数据编码错误"}
	}
	return a.intercom.send(mime, from, raw, duration)
}

// sendIntercomRaw accepts raw audio bytes (HTTP upload path).
func (a *App) sendIntercomRaw(mime, from string, data []byte, duration float64) IntercomSendResult {
	if a.intercom == nil {
		return IntercomSendResult{OK: false, Error: "喊话服务尚未初始化"}
	}
	return a.intercom.send(mime, from, data, duration)
}

// SendIntercomTTS synthesizes text to speech via Edge TTS and plays it as an intercom clip.
func (a *App) SendIntercomTTS(text, voice, from string) IntercomSendResult {
	if a.intercom == nil {
		return IntercomSendResult{OK: false, Error: "喊话服务尚未初始化"}
	}
	if a.intercom.isActive() {
		return IntercomSendResult{OK: false, Busy: true, Error: "正在喊话中，请稍候"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	mp3Data, dur, err := intercom.SynthesizeEdgeTTS(ctx, text, voice)
	if err != nil {
		return IntercomSendResult{OK: false, Error: err.Error()}
	}
	return a.intercom.send("audio/mpeg", from, mp3Data, dur)
}

// ReportIntercomFinished lets a desktop client report that local intercom
// playback ended, so the busy state is released immediately.
func (a *App) ReportIntercomFinished(id string) {
	if a.intercom == nil {
		return
	}
	a.intercom.finish(strings.TrimSpace(id))
}

// interruptIntercomForControl interrupts an active clip before a media command
// takes over playback. Safe to call when no intercom is active.
func (a *App) interruptIntercomForControl() {
	if a.intercom != nil {
		a.intercom.interrupt()
	}
}

// startIntercomHTTPS starts the self-signed HTTPS listener on the DLNA server so
// browsers on the LAN get a secure context for microphone recording.
func (a *App) startIntercomHTTPS() (int, error) {
	ips := make([]string, 0, 8)
	for _, item := range dlna.GetAllIPs() {
		ips = append(ips, item.Address)
	}
	certPath := filepath.Join(a.baseDir, "intercom-cert.pem")
	keyPath := filepath.Join(a.baseDir, "intercom-key.pem")
	cert, regenerated, err := intercom.EnsureSelfSignedCert(certPath, keyPath, ips)
	if err != nil {
		return 0, err
	}
	if regenerated {
		log.Printf("[Intercom] Generated self-signed HTTPS certificate: %s", certPath)
	}
	if err := a.server.StartHTTPS(dlna.DefaultHTTPSPort, cert); err != nil {
		return 0, err
	}
	return dlna.DefaultHTTPSPort, nil
}

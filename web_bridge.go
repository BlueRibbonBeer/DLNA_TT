package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"dlna_tt/internal/dlna"
	"dlna_tt/internal/intercom"
)

type sseHub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

func newSSEHub() *sseHub {
	return &sseHub{
		clients: make(map[chan []byte]struct{}),
	}
}

func (h *sseHub) addClient() chan []byte {
	ch := make(chan []byte, 32)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *sseHub) removeClient(ch chan []byte) {
	h.mu.Lock()
	if _, ok := h.clients[ch]; ok {
		delete(h.clients, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *sseHub) broadcast(eventName string, data interface{}) {
	payload, err := json.Marshal(map[string]interface{}{
		"event": eventName,
		"data":  data,
	})
	if err != nil {
		return
	}
	h.mu.Lock()
	for ch := range h.clients {
		select {
		case ch <- payload:
		default:
			// Drop slow client message rather than blocking
		}
	}
	h.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *App) registerWebRoutes(srv *dlna.Server, assets embed.FS) {
	if sub, err := fs.Sub(assets, "frontend"); err == nil {
		srv.RegisterRoute("/", http.FileServer(http.FS(sub)))
	}

	srv.RegisterRoute("/api/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		ch := a.sse.addClient()
		defer a.sse.removeClient(ch)

		// Send initial ping
		_, _ = fmt.Fprintf(w, ": connected\n\n")
		flusher.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case msg, open := <-ch:
				if !open {
					return
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
				flusher.Flush()
			}
		}
	}))

	srv.RegisterRoute("/api/state", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetInitialState())
	}))

	srv.RegisterRoute("/api/clear-queue", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ClearQueue()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/task/pause", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.PauseTask(body.ID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/task/resume", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ResumeTask(body.ID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/task/remove", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.RemoveTask(body.ID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/progress", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CurrentTime float64 `json:"currentTime"`
			Duration    float64 `json:"duration"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ReportPlayProgress(body.CurrentTime, body.Duration)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/state", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			State string `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ReportPlayerStateChange(body.State)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/media", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URI      string `json:"uri"`
			Title    string `json:"title"`
			Creator  string `json:"creator"`
			AlbumArt string `json:"albumArt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ReportPlayerMediaChange(body.URI, body.Title, body.Creator, body.AlbumArt)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/ended", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ReportPlayerEnded()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/volume", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Volume int  `json:"volume"`
			Muted  bool `json:"muted"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ReportPlayerVolumeChange(body.Volume, body.Muted)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/player/next", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"result": a.NextTrack()})
	}))

	srv.RegisterRoute("/api/has-subscribers", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"hasSubscribers": a.HasSubscribers()})
	}))

	srv.RegisterRoute("/api/scan-local", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ScanLocalFiles()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/logs", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetLogs())
	}))

	srv.RegisterRoute("/api/logs/clear", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.ClearLogs()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/refresh-interfaces", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.RefreshInterfaces())
	}))

	srv.RegisterRoute("/api/save-settings", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SelectedIP  string `json:"selectedIp"`
			DownloadDir string `json:"downloadDir"`
			DeviceName  string `json:"deviceName"`
			AutoStart   bool   `json:"autoStart"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, http.StatusOK, a.SaveSettings(body.SelectedIP, body.DownloadDir, body.DeviceName, body.AutoStart))
	}))

	srv.RegisterRoute("/api/open-download-dir", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := a.OpenDownloadDir()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	srv.RegisterRoute("/api/audio-devices", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.ListAudioDevices())
	}))

	srv.RegisterRoute("/api/audio-device", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Device string `json:"device"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := a.SetAudioDevice(body.Device); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "device": body.Device})
	}))

	srv.RegisterRoute("/api/bluetooth/connect", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MAC string `json:"mac"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := a.ConnectBluetooth(body.MAC); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "devices": a.ListAudioDevices()})
	}))

	srv.RegisterRoute("/api/bluetooth/scan", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		devs, err := a.ScanBluetooth()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "devices": devs})
	}))

	srv.RegisterRoute("/api/bluetooth/pair", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MAC string `json:"mac"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		devID, err := a.PairAndSwitchBluetooth(body.MAC)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      true,
			"device":  devID,
			"devices": a.ListAudioDevices(),
		})
	}))

	srv.RegisterRoute("/api/player/control", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action string  `json:"action"`
			URL    string  `json:"url"`
			Value  float64 `json:"value"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := a.RemoteControl(body.Action, body.URL, body.Value); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))

	// --- Intercom ("喊话") API ---
	srv.RegisterRoute("/api/intercom/send", http.HandlerFunc(a.handleIntercomSend))
	srv.RegisterRoute("/api/intercom/audio", http.HandlerFunc(a.handleIntercomAudio))
	srv.RegisterRoute("/api/intercom/finished", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.ReportIntercomFinished(body.ID)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	srv.RegisterRoute("/api/intercom/state", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.GetIntercomState())
	}))
	srv.RegisterRoute("/api/intercom/voices", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, intercom.SupportedTTSVoices)
	}))
	srv.RegisterRoute("/api/intercom/tts", http.HandlerFunc(a.handleIntercomTTS))
}

func (a *App) handleIntercomTTS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, IntercomSendResult{OK: false, Error: "仅支持 POST"})
		return
	}
	var body struct {
		Text  string `json:"text"`
		Voice string `json:"voice"`
		From  string `json:"from"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, IntercomSendResult{OK: false, Error: "请求参数格式错误"})
		return
	}
	res := a.SendIntercomTTS(body.Text, body.Voice, body.From)
	status := http.StatusOK
	if !res.OK {
		if res.Busy {
			status = http.StatusConflict
		} else {
			status = http.StatusBadRequest
		}
	}
	writeJSON(w, status, res)
}

// handleIntercomSend accepts a raw audio upload: POST /api/intercom/send?from=<name>&duration=<sec>
// with the audio bytes as request body and the audio MIME type in Content-Type.
func (a *App) handleIntercomSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, IntercomSendResult{OK: false, Error: "仅支持 POST"})
		return
	}
	query := r.URL.Query()
	from := query.Get("from")
	duration, _ := strconv.ParseFloat(query.Get("duration"), 64)
	mime := r.Header.Get("Content-Type")

	r.Body = http.MaxBytesReader(w, r.Body, intercom.MaxClipBytes+1024)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		msg := "读取录音数据失败"
		status := http.StatusBadRequest
		if errors.As(err, &maxErr) {
			msg = "录音数据超过大小上限（5MB）"
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, IntercomSendResult{OK: false, Error: msg})
		return
	}
	res := a.sendIntercomRaw(mime, from, data, duration)
	status := http.StatusOK
	if !res.OK {
		switch {
		case res.Busy:
			status = http.StatusConflict
		case strings.Contains(res.Error, "上限"):
			status = http.StatusRequestEntityTooLarge
		default:
			status = http.StatusBadRequest
		}
	}
	writeJSON(w, status, res)
}

// handleIntercomAudio serves a stored clip: GET /api/intercom/audio?id=<id>.
func (a *App) handleIntercomAudio(w http.ResponseWriter, r *http.Request) {
	if a.intercom == nil {
		http.Error(w, "intercom not ready", http.StatusServiceUnavailable)
		return
	}
	clip := a.intercom.store.Get(r.URL.Query().Get("id"))
	if clip == nil {
		http.Error(w, "clip not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", clip.Mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(clip.Data)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(clip.Data)
	}
}

package dlna

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"dlna_tt/internal/downloader"
)

const (
	DefaultPort       = 38200
	DefaultHTTPSPort  = 38443
	DefaultDeviceName = "DLNA TT"
)

// NetInterface represents an active IPv4 network interface.
type NetInterface struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// MediaState holds the current or next DLNA media state.
type MediaState struct {
	URI       string `json:"uri"`
	Title     string `json:"title"`
	Creator   string `json:"creator,omitempty"`
	AlbumArt  string `json:"albumArt,omitempty"`
	MediaType string `json:"mediaType,omitempty"` // "audio" or "video"
	State     string `json:"state"`
	Metadata  string `json:"metadata,omitempty"`
}

// PlayerProgress holds current playback position and total duration in seconds.
type PlayerProgress struct {
	CurrentTime float64 `json:"currentTime"`
	Duration    float64 `json:"duration"`
}

type subscription struct {
	sid         string
	callbackURL string
	seq         int
}

// EventEmitter abstracts frontend event broadcasting (e.g. Wails runtime.EventsEmit).
type EventEmitter interface {
	Emit(eventName string, data ...interface{})
}

// Server hosts the HTTP UPnP/DLNA endpoints, GENA eventing, and SSDP discovery.
type Server struct {
	mu            sync.RWMutex
	ip            string
	port          int
	deviceName    string
	deviceUUID    string
	volume        int
	muted         bool
	currentMedia  MediaState
	nextMedia     MediaState
	progress      PlayerProgress
	subs          map[string]*subscription
	renderingSubs map[string]*subscription
	downloader    *downloader.Downloader
	ssdp          *SSDPServer
	httpServer    *http.Server
	httpsServer   *http.Server
	httpsPort     int
	mux           *http.ServeMux
	emitter       EventEmitter
	httpClient    *http.Client
	extraRoutes   map[string]http.Handler
}

// GetDefaultDeviceName returns "DLNA TT (<hostname>)" when hostname is available.
func GetDefaultDeviceName() string {
	host, err := os.Hostname()
	if err == nil && strings.TrimSpace(host) != "" {
		return fmt.Sprintf("%s (%s)", DefaultDeviceName, strings.TrimSpace(host))
	}
	return DefaultDeviceName
}

// NewServer creates a new DLNA server.
func NewServer(bindIP, deviceName, deviceUUID string, dl *downloader.Downloader, emitter EventEmitter) *Server {
	if strings.TrimSpace(deviceName) == "" {
		deviceName = GetDefaultDeviceName()
	}
	if strings.TrimSpace(deviceUUID) == "" {
		deviceUUID = "f47ac10b-58cc-4372-a567-0e02b2c3d479"
	}
	s := &Server{
		ip:         bindIP,
		port:       DefaultPort,
		deviceName: strings.TrimSpace(deviceName),
		deviceUUID: strings.TrimSpace(deviceUUID),
		volume:     100,
		muted:      false,
		currentMedia: MediaState{
			Title: "暂无媒体",
			State: "STOPPED",
		},
		subs:          make(map[string]*subscription),
		renderingSubs: make(map[string]*subscription),
		downloader:    dl,
		ssdp:          NewSSDPServer(DefaultPort, strings.TrimSpace(deviceUUID)),
		emitter:       emitter,
		httpClient:    &http.Client{Timeout: 5 * time.Second},
		extraRoutes:   make(map[string]http.Handler),
	}
	return s
}

// RegisterRoute registers an additional HTTP handler (e.g. Web UI & API) on the DLNA HTTP server.
func (s *Server) RegisterRoute(pattern string, handler http.Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.extraRoutes[pattern] = handler
}

func (s *Server) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/description.xml", s.handleDescription)
	mux.HandleFunc("/xml/AVTransport.xml", s.handleAVTransportXML)
	mux.HandleFunc("/xml/ConnectionManager.xml", s.handleConnectionManagerXML)
	mux.HandleFunc("/xml/RenderingControl.xml", s.handleRenderingControlXML)
	mux.HandleFunc("/icon.png", s.handleIcon)
	mux.HandleFunc("/upnp/event/AVTransport", s.handleEventSub)
	mux.HandleFunc("/upnp/event/RenderingControl", s.handleRenderingEventSub)
	mux.HandleFunc("/upnp/control/ConnectionManager", s.handleConnectionManager)
	mux.HandleFunc("/upnp/control/AVTransport", s.handleAVTransport)
	mux.HandleFunc("/upnp/control/RenderingControl", s.handleRenderingControl)
	mux.HandleFunc("/media/", s.handleMedia)
	mux.HandleFunc("/media-cover", s.handleMediaCover)
	mux.HandleFunc("/proxy", s.handleProxy)
	s.mu.RLock()
	extra := make(map[string]http.Handler, len(s.extraRoutes))
	for pattern, handler := range s.extraRoutes {
		extra[pattern] = handler
	}
	s.mu.RUnlock()
	for pattern, handler := range extra {
		mux.Handle(pattern, handler)
	}
	return mux
}

// Start starts the HTTP server and SSDP discovery.
func (s *Server) Start() error {
	mux := s.buildMux()
	s.mu.Lock()
	s.mux = mux
	s.mu.Unlock()

	s.httpServer = &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", s.port),
		Handler: mux,
	}

	go func() {
		log.Printf("[HTTP] DLNA Service listening on http://%s:%d/description.xml", s.ip, s.port)
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[HTTP] Server error: %v", err)
		}
	}()

	return s.ssdp.Start(s.ip)
}

// StartHTTPS starts an additional TLS listener serving the same routes (Web UI,
// API and UPnP). It is mainly used so that browsers on the LAN get a secure
// context and may access the microphone for the intercom feature.
// RegisterRoute must be called before Start/StartHTTPS. It returns once the
// listener socket has been bound, or an error when the port is unavailable.
func (s *Server) StartHTTPS(port int, cert tls.Certificate) error {
	if port <= 0 {
		port = DefaultHTTPSPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return fmt.Errorf("HTTPS 端口 %d 监听失败: %w", port, err)
	}
	s.mu.Lock()
	mux := s.mux
	if mux == nil {
		s.mu.Unlock()
		_ = ln.Close()
		return fmt.Errorf("HTTP 服务尚未启动，无法启动 HTTPS")
	}
	srv := &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", port),
		Handler: mux,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		},
	}
	s.httpsServer = srv
	s.httpsPort = port
	ip := s.ip
	s.mu.Unlock()

	tlsLn := tls.NewListener(ln, srv.TLSConfig)
	go func() {
		log.Printf("[HTTPS] Secure Web UI listening on https://%s:%d/", ip, port)
		if err := srv.Serve(tlsLn); err != nil && err != http.ErrServerClosed {
			log.Printf("[HTTPS] Server error: %v", err)
		}
	}()
	return nil
}

// GetHTTPSPort returns the port of the HTTPS listener, or 0 when not started.
func (s *Server) GetHTTPSPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.httpsPort
}

// GetProgress returns the last known playback position and duration.
func (s *Server) GetProgress() PlayerProgress {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.progress
}

// Stop shuts down SSDP and HTTP servers.
func (s *Server) Stop() {
	s.ssdp.Stop()
	if s.httpServer != nil {
		_ = s.httpServer.Close()
	}
	s.mu.RLock()
	httpsSrv := s.httpsServer
	s.mu.RUnlock()
	if httpsSrv != nil {
		_ = httpsSrv.Close()
	}
}

// SwitchInterface updates the active IP and restarts SSDP broadcast.
func (s *Server) SwitchInterface(newIP string) error {
	s.mu.Lock()
	s.ip = newIP
	s.mu.Unlock()
	return s.ssdp.Start(newIP)
}

// SetDeviceName updates the advertised UPnP friendlyName and refreshes SSDP announcements.
func (s *Server) SetDeviceName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = GetDefaultDeviceName()
	}
	s.mu.Lock()
	s.deviceName = trimmed
	ip := s.ip
	s.mu.Unlock()
	return s.ssdp.Start(ip)
}

// GetDeviceName returns the current UPnP friendlyName.
func (s *Server) GetDeviceName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deviceName
}

// GetDeviceUUID returns this device's unique UPnP UDN UUID.
func (s *Server) GetDeviceUUID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deviceUUID
}

// HasSubscribers reports whether any phone is currently subscribed to AVTransport events.
func (s *Server) HasSubscribers() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs) > 0
}

// GetVolume returns the current volume (0-100) and mute state.
func (s *Server) GetVolume() (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.volume, s.muted
}

// UpdatePlayerVolume updates volume/mute from the desktop player and notifies RenderingControl subscribers.
func (s *Server) UpdatePlayerVolume(volume int, muted bool) {
	if volume < 0 {
		volume = 0
	} else if volume > 100 {
		volume = 100
	}
	s.mu.Lock()
	changed := s.volume != volume || s.muted != muted
	s.volume = volume
	s.muted = muted
	s.mu.Unlock()
	if changed {
		go s.notifyRenderingSubscribers()
	}
}

// GetIP returns the currently selected IPv4 address.
func (s *Server) GetIP() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ip
}

// GetPort returns the HTTP port.
func (s *Server) GetPort() int {
	return s.port
}

// GetMediaState returns a copy of currentMedia.
func (s *Server) GetMediaState() MediaState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.currentMedia
}

// UpdatePlayProgress updates playback position from the frontend player.
func (s *Server) UpdatePlayProgress(currentTime, duration float64) {
	s.mu.Lock()
	oldTime := s.progress.CurrentTime
	s.progress.CurrentTime = currentTime
	s.progress.Duration = duration
	shouldNotify := absFloat(currentTime-oldTime) > 3
	s.mu.Unlock()

	if shouldNotify {
		go s.notifySubscribers()
	}
}

// UpdatePlayerState updates transport state from the frontend player.
func (s *Server) UpdatePlayerState(state string) {
	s.mu.Lock()
	if s.currentMedia.State == state {
		s.mu.Unlock()
		return
	}
	s.currentMedia.State = state
	snapshot := s.currentMedia
	s.mu.Unlock()

	log.Printf("[Web Player Sync] State -> %s", state)
	s.emit("media-state", snapshot)
	go s.notifySubscribers()
}

// UpdatePlayerMedia updates current URI/title/creator/albumArt when the user plays a local file.
func (s *Server) UpdatePlayerMedia(uri, title, creator, albumArt string) {
	s.mu.Lock()
	s.currentMedia.URI = uri
	s.currentMedia.Title = title
	s.currentMedia.Creator = creator
	s.currentMedia.AlbumArt = albumArt
	snapshot := s.currentMedia
	s.mu.Unlock()

	log.Printf("[Web Player Sync] Media -> %s (%s)", title, uri)
	s.emit("media-state", snapshot)
	go s.notifySubscribers()
}

// HandlePlayerEnded handles track completion from the frontend player.
func (s *Server) HandlePlayerEnded() {
	s.mu.Lock()
	if s.nextMedia.URI != "" {
		log.Printf("[Web Player Sync] Song ended. Auto switching to next: %s", s.nextMedia.Title)
		s.currentMedia.URI = s.nextMedia.URI
		s.currentMedia.Title = s.nextMedia.Title
		s.currentMedia.Creator = s.nextMedia.Creator
		s.currentMedia.AlbumArt = s.nextMedia.AlbumArt
		s.currentMedia.Metadata = s.nextMedia.Metadata
		s.currentMedia.State = "PLAYING"
		s.progress = PlayerProgress{}
		s.nextMedia = MediaState{}
		snapshot := s.currentMedia
		s.mu.Unlock()

		s.emit("play-now", map[string]interface{}{
			"url":       snapshot.URI,
			"title":     snapshot.Title,
			"creator":   snapshot.Creator,
			"albumArt":  snapshot.AlbumArt,
			"mediaType": snapshot.MediaType,
			"auto":      true,
		})
		s.emit("media-state", snapshot)
		go s.notifySubscribers()
		return
	}

	s.progress.CurrentTime = s.progress.Duration
	s.currentMedia.State = "STOPPED"
	snapshot := s.currentMedia
	subsCount := len(s.subs)
	s.mu.Unlock()

	log.Printf("[Web Player Sync] Song ended (%s). State -> STOPPED, subs=%d", snapshot.Title, subsCount)
	s.emit("media-state", snapshot)
	go s.notifySubscribers()
}

// TriggerNextTrack switches to preloaded nextMedia if available, otherwise signals STOPPED to prompt the phone to push the next track.
func (s *Server) TriggerNextTrack() string {
	s.mu.Lock()
	if s.nextMedia.URI != "" {
		log.Printf("[Control] Next track -> preloaded: %s", s.nextMedia.Title)
		s.currentMedia = MediaState{
			URI:      s.nextMedia.URI,
			Title:    s.nextMedia.Title,
			Metadata: s.nextMedia.Metadata,
			State:    "PLAYING",
		}
		s.progress = PlayerProgress{}
		s.nextMedia = MediaState{}
		snapshot := s.currentMedia
		s.mu.Unlock()

		s.emit("play-now", map[string]interface{}{
			"url":   snapshot.URI,
			"title": snapshot.Title,
			"auto":  true,
		})
		s.emit("media-state", snapshot)
		go s.notifySubscribers()
		return "preloaded"
	}

	if s.progress.Duration > 0 {
		s.progress.CurrentTime = s.progress.Duration
	}
	s.currentMedia.State = "STOPPED"
	snapshot := s.currentMedia
	subsCount := len(s.subs)
	s.mu.Unlock()

	log.Printf("[Control] Next track requested -> signaling STOPPED to phone (subs=%d)", subsCount)
	s.emit("dlna-stop")
	s.emit("media-state", snapshot)
	go s.notifySubscribers()
	if subsCount == 0 {
		return "no-subscriber"
	}
	return "notified"
}

func (s *Server) emit(event string, data ...interface{}) {
	if s.emitter != nil {
		s.emitter.Emit(event, data...)
	}
}

func (s *Server) handleDescription(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(GetDescriptionXML(s.GetIP(), s.port, s.deviceUUID, s.GetDeviceName())))
}

func (s *Server) handleAVTransportXML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(AVTransportXML))
}

func (s *Server) handleConnectionManagerXML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(ConnectionManagerXML))
}

func (s *Server) handleRenderingControlXML(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	_, _ = w.Write([]byte(RenderingControlXML))
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	img, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(img)))
	_, _ = w.Write(img)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request) {
	dir := s.downloader.GetDownloadDir()
	http.StripPrefix("/media/", http.FileServer(http.Dir(dir))).ServeHTTP(w, r)
}

func (s *Server) handleMediaCover(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Query().Get("file"))
	if name == "" || name == "." || name == "/" {
		http.NotFound(w, r)
		return
	}
	fullPath := filepath.Join(s.downloader.GetDownloadDir(), name)
	data, mime := downloader.ReadMP3Cover(fullPath)
	if len(data) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "max-age=3600")
	_, _ = w.Write(data)
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.URL.Query().Get("url"))
	if target == "" || (!strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://")) {
		http.Error(w, "Invalid url", http.StatusBadRequest)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}

	proxyClient := &http.Client{Timeout: 0}
	resp, err := proxyClient.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for _, hdr := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges"} {
		if v := resp.Header.Get(hdr); v != "" {
			w.Header().Set(hdr, v)
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) handleEventSub(w http.ResponseWriter, r *http.Request) {
	s.handleGENASubscribe(w, r, s.subs, s.notifySubscribers, "AVTransport")
}

func (s *Server) handleRenderingEventSub(w http.ResponseWriter, r *http.Request) {
	s.handleGENASubscribe(w, r, s.renderingSubs, s.notifyRenderingSubscribers, "RenderingControl")
}

func (s *Server) handleGENASubscribe(w http.ResponseWriter, r *http.Request, subMap map[string]*subscription, notifyFn func(), serviceName string) {
	method := strings.ToUpper(r.Method)
	switch method {
	case "SUBSCRIBE":
		callback := r.Header.Get("CALLBACK")
		sid := r.Header.Get("SID")

		s.mu.Lock()
		if sid == "" && callback != "" {
			sid = fmt.Sprintf("uuid:%08x-%04x-%04x", rand.Uint32(), rand.Uint32()&0xffff, rand.Uint32()&0xffff)
			subMap[sid] = &subscription{
				sid:         sid,
				callbackURL: callback,
				seq:         0,
			}
			log.Printf("[%s Eventing] New Subscription: %s -> %s", serviceName, sid, callback)
		} else if sid != "" {
			sub, ok := subMap[sid]
			if !ok {
				s.mu.Unlock()
				http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
				return
			}
			sub.seq = 0
			log.Printf("[%s Eventing] Subscription Renewed: %s", serviceName, sid)
		} else {
			s.mu.Unlock()
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		s.mu.Unlock()

		w.Header().Set("DATE", time.Now().UTC().Format(time.RFC1123))
		w.Header().Set("SERVER", ssdpServerSig)
		w.Header().Set("SID", sid)
		w.Header().Set("TIMEOUT", "Second-1800")
		w.Header().Set("CONTENT-LENGTH", "0")
		w.WriteHeader(http.StatusOK)

		go func() {
			time.Sleep(100 * time.Millisecond)
			notifyFn()
		}()

	case "UNSUBSCRIBE":
		sid := r.Header.Get("SID")
		s.mu.Lock()
		_, ok := subMap[sid]
		if ok {
			delete(subMap, sid)
			log.Printf("[%s Eventing] Unsubscription: %s", serviceName, sid)
		}
		s.mu.Unlock()
		if !ok {
			http.Error(w, "Precondition Failed", http.StatusPreconditionFailed)
			return
		}
		w.WriteHeader(http.StatusOK)

	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleRenderingControl(w http.ResponseWriter, r *http.Request) {
	action := r.Header.Get("SOAPACTION")
	rawBody, _ := io.ReadAll(r.Body)
	fields := extractSOAPFields(rawBody)

	var respXML string
	switch {
	case strings.Contains(action, "GetVolume"):
		s.mu.RLock()
		vol := s.volume
		s.mu.RUnlock()
		respXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetVolumeResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1">
      <CurrentVolume>%d</CurrentVolume>
    </u:GetVolumeResponse>
  </s:Body>
</s:Envelope>`, vol)

	case strings.Contains(action, "SetVolume"):
		vol, err := strconv.Atoi(strings.TrimSpace(fields["DesiredVolume"]))
		if err != nil {
			vol = 100
		}
		if vol < 0 {
			vol = 0
		} else if vol > 100 {
			vol = 100
		}
		s.mu.Lock()
		s.volume = vol
		s.mu.Unlock()
		log.Printf("[UPnP] SetVolume -> %d", vol)
		s.emit("dlna-volume", vol)
		go s.notifyRenderingSubscribers()
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetVolumeResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"/>
  </s:Body>
</s:Envelope>`

	case strings.Contains(action, "GetMute"):
		s.mu.RLock()
		muted := s.muted
		s.mu.RUnlock()
		muteVal := 0
		if muted {
			muteVal = 1
		}
		respXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetMuteResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1">
      <CurrentMute>%d</CurrentMute>
    </u:GetMuteResponse>
  </s:Body>
</s:Envelope>`, muteVal)

	case strings.Contains(action, "SetMute"):
		rawMute := strings.TrimSpace(strings.ToLower(fields["DesiredMute"]))
		muted := rawMute == "1" || rawMute == "true"
		s.mu.Lock()
		s.muted = muted
		s.mu.Unlock()
		log.Printf("[UPnP] SetMute -> %v", muted)
		s.emit("dlna-mute", muted)
		go s.notifyRenderingSubscribers()
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetMuteResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"/>
  </s:Body>
</s:Envelope>`

	case strings.Contains(action, "ListPresets"):
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:ListPresetsResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1">
      <CurrentPresetNameList>FactoryDefaults</CurrentPresetNameList>
    </u:ListPresetsResponse>
  </s:Body>
</s:Envelope>`

	case strings.Contains(action, "SelectPreset"):
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SelectPresetResponse xmlns:u="urn:schemas-upnp-org:service:RenderingControl:1"/>
  </s:Body>
</s:Envelope>`

	default:
		respXML = soapFaultXML(401, "Invalid Action")
	}

	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("EXT", "")
	_, _ = w.Write([]byte(respXML))
}

func (s *Server) notifyRenderingSubscribers() {
	s.mu.Lock()
	if len(s.renderingSubs) == 0 {
		s.mu.Unlock()
		return
	}
	vol := s.volume
	muteVal := 0
	if s.muted {
		muteVal = 1
	}
	targets := make([]*subscription, 0, len(s.renderingSubs))
	seqs := make([]int, 0, len(s.renderingSubs))
	for _, sub := range s.renderingSubs {
		targets = append(targets, sub)
		seqs = append(seqs, sub.seq)
		sub.seq++
	}
	s.mu.Unlock()

	innerEvent := fmt.Sprintf(`<Event xmlns="urn:schemas-upnp-org:metadata-1-0/RCS/">
  <InstanceID val="0">
    <Volume channel="Master" val="%d"/>
    <Mute channel="Master" val="%d"/>
  </InstanceID>
</Event>`, vol, muteVal)

	body := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property>
    <LastChange>%s</LastChange>
  </e:property>
</e:propertyset>`, escapeXML(innerEvent))

	s.postGenaNotifications(targets, seqs, body, s.renderingSubs, "RenderingControl")
}

func (s *Server) handleConnectionManager(w http.ResponseWriter, r *http.Request) {
	action := r.Header.Get("SOAPACTION")
	var respXML string
	switch {
	case strings.Contains(action, "GetProtocolInfo"):
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetProtocolInfoResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <Source></Source>
      <Sink>http-get:*:audio/mpeg:*,http-get:*:audio/mp4:*,http-get:*:audio/x-ms-wma:*,http-get:*:audio/wav:*,http-get:*:audio/ogg:*,http-get:*:audio/flac:*,http-get:*:video/mp4:*,http-get:*:video/x-msvideo:*,http-get:*:video/x-matroska:*,http-get:*:video/quicktime:*</Sink>
    </u:GetProtocolInfoResponse>
  </s:Body>
</s:Envelope>`
	case strings.Contains(action, "GetCurrentConnectionIDs"):
		respXML = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetCurrentConnectionIDsResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <ConnectionIDs>0</ConnectionIDs>
    </u:GetCurrentConnectionIDsResponse>
  </s:Body>
</s:Envelope>`
	default:
		respXML = soapFaultXML(401, "Invalid Action")
	}

	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("EXT", "")
	_, _ = w.Write([]byte(respXML))
}

func (s *Server) handleAVTransport(w http.ResponseWriter, r *http.Request) {
	action := r.Header.Get("SOAPACTION")
	rawBody, _ := io.ReadAll(r.Body)
	fields := extractSOAPFields(rawBody)

	if !strings.Contains(action, "GetPositionInfo") && !strings.Contains(action, "GetTransportInfo") {
		log.Printf("[UPnP] AVTransport Action: %s", action)
	}

	var respXML string

	switch {
	case strings.Contains(action, "SetAVTransportURI"):
		uri := fields["CurrentURI"]
		metaXML := fields["CurrentURIMetaData"]
		title, creator, albumArt, upnpClass := parseDIDLMetadata(metaXML)
		mediaType := detectMediaType(uri, upnpClass)
		log.Printf("[UPnP] Push Request! Type=%s Title=%q Creator=%q URL=%s", mediaType, title, creator, uri)

		s.mu.Lock()
		s.currentMedia = MediaState{
			URI:       uri,
			Title:     title,
			Creator:   creator,
			AlbumArt:  albumArt,
			MediaType: mediaType,
			State:     "STOPPED",
			Metadata:  metaXML,
		}
		s.progress = PlayerProgress{}
		s.nextMedia = MediaState{}
		snapshot := s.currentMedia
		s.mu.Unlock()

		if uri != "" {
			filename := buildFilename(uri, title, mediaType)
			s.downloader.AddTask(uri, filename, creator, albumArt)
		}

		s.emit("push-received", map[string]interface{}{
			"url":       uri,
			"title":     title,
			"mediaType": mediaType,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		})
		s.emit("media-state", snapshot)
		s.emit("play-now", map[string]interface{}{
			"url":       uri,
			"title":     title,
			"creator":   creator,
			"albumArt":  albumArt,
			"mediaType": mediaType,
		})
		go s.notifySubscribers()

		respXML = soapEmptyResponse("SetAVTransportURIResponse")

	case strings.Contains(action, "SetNextAVTransportURI"):
		nextURI := fields["NextURI"]
		nextMeta := fields["NextURIMetaData"]
		if nextURI == "" {
			s.mu.Lock()
			s.nextMedia = MediaState{}
			s.mu.Unlock()
		} else {
			title, creator, albumArt, upnpClass := parseDIDLMetadata(nextMeta)
			mediaType := detectMediaType(nextURI, upnpClass)
			log.Printf("[UPnP] Queue Next: [%s] %s (%s)", mediaType, title, nextURI)
			s.mu.Lock()
			s.nextMedia = MediaState{
				URI:       nextURI,
				Title:     title,
				Creator:   creator,
				AlbumArt:  albumArt,
				MediaType: mediaType,
				Metadata:  nextMeta,
			}
			s.mu.Unlock()
			s.downloader.AddTask(nextURI, buildFilename(nextURI, title, mediaType), creator, albumArt)
		}
		go s.notifySubscribers()
		respXML = soapEmptyResponse("SetNextAVTransportURIResponse")

	case strings.Contains(action, "Next"):
		s.mu.Lock()
		hasNext := s.nextMedia.URI != ""
		var snapshot MediaState
		if hasNext {
			s.currentMedia = MediaState{
				URI:       s.nextMedia.URI,
				Title:     s.nextMedia.Title,
				Creator:   s.nextMedia.Creator,
				AlbumArt:  s.nextMedia.AlbumArt,
				MediaType: s.nextMedia.MediaType,
				Metadata:  s.nextMedia.Metadata,
				State:     "PLAYING",
			}
			s.progress = PlayerProgress{}
			s.nextMedia = MediaState{}
			snapshot = s.currentMedia
		}
		s.mu.Unlock()
		if hasNext {
			s.emit("play-now", map[string]interface{}{
				"url":       snapshot.URI,
				"title":     snapshot.Title,
				"creator":   snapshot.Creator,
				"albumArt":  snapshot.AlbumArt,
				"mediaType": snapshot.MediaType,
				"auto":      true,
			})
			s.emit("media-state", snapshot)
			go s.notifySubscribers()
		}
		respXML = soapEmptyResponse("NextResponse")

	case strings.Contains(action, "Previous"):
		respXML = soapEmptyResponse("PreviousResponse")

	case strings.Contains(action, "Play"):
		s.mu.Lock()
		s.currentMedia.State = "PLAYING"
		snapshot := s.currentMedia
		s.mu.Unlock()
		s.emit("media-state", snapshot)
		s.emit("dlna-play")
		go s.notifySubscribers()
		respXML = soapEmptyResponse("PlayResponse")

	case strings.Contains(action, "Pause"):
		s.mu.Lock()
		s.currentMedia.State = "PAUSED_PLAYBACK"
		snapshot := s.currentMedia
		s.mu.Unlock()
		s.emit("media-state", snapshot)
		s.emit("dlna-pause")
		go s.notifySubscribers()
		respXML = soapEmptyResponse("PauseResponse")

	case strings.Contains(action, "Stop"):
		s.mu.Lock()
		s.currentMedia.State = "STOPPED"
		snapshot := s.currentMedia
		s.mu.Unlock()
		s.emit("media-state", snapshot)
		s.emit("dlna-stop")
		go s.notifySubscribers()
		respXML = soapEmptyResponse("StopResponse")

	case strings.Contains(action, "Seek"):
		target := fields["Target"]
		secs := parseTimeToSeconds(target)
		log.Printf("[UPnP] Seek requested to: %s (%.0fs)", target, secs)
		s.mu.Lock()
		s.progress.CurrentTime = secs
		s.mu.Unlock()
		s.emit("dlna-seek", secs)
		go s.notifySubscribers()
		respXML = soapEmptyResponse("SeekResponse")

	case strings.Contains(action, "GetTransportInfo"):
		s.mu.RLock()
		state := s.currentMedia.State
		s.mu.RUnlock()
		respXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <CurrentTransportState>%s</CurrentTransportState>
      <CurrentTransportStatus>OK</CurrentTransportStatus>
      <CurrentSpeed>1</CurrentSpeed>
    </u:GetTransportInfoResponse>
  </s:Body>
</s:Envelope>`, state)

	case strings.Contains(action, "GetPositionInfo"):
		s.mu.RLock()
		cur := s.currentMedia
		prog := s.progress
		s.mu.RUnlock()
		rel := formatSecondsToTime(prog.CurrentTime)
		dur := formatSecondsToTime(prog.Duration)
		respXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <Track>1</Track>
      <TrackDuration>%s</TrackDuration>
      <TrackMetaData>%s</TrackMetaData>
      <TrackURI>%s</TrackURI>
      <RelTime>%s</RelTime>
      <AbsTime>%s</AbsTime>
      <RelCount>0</RelCount>
      <AbsCount>0</AbsCount>
    </u:GetPositionInfoResponse>
  </s:Body>
</s:Envelope>`, dur, escapeXML(cur.Metadata), escapeXML(cur.URI), rel, rel)

	case strings.Contains(action, "GetMediaInfo"):
		s.mu.RLock()
		cur := s.currentMedia
		nxt := s.nextMedia
		dur := formatSecondsToTime(s.progress.Duration)
		s.mu.RUnlock()
		respXML = fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetMediaInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <NrTracks>1</NrTracks>
      <MediaDuration>%s</MediaDuration>
      <CurrentURI>%s</CurrentURI>
      <CurrentURIMetaData>%s</CurrentURIMetaData>
      <NextURI>%s</NextURI>
      <NextURIMetaData>%s</NextURIMetaData>
      <PlayMedium>NETWORK</PlayMedium>
      <RecordMedium>NOT_IMPLEMENTED</RecordMedium>
      <WriteStatus>NOT_IMPLEMENTED</WriteStatus>
    </u:GetMediaInfoResponse>
  </s:Body>
</s:Envelope>`, dur, escapeXML(cur.URI), escapeXML(cur.Metadata), escapeXML(nxt.URI), escapeXML(nxt.Metadata))

	default:
		respXML = soapFaultXML(401, "Invalid Action")
	}

	w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
	w.Header().Set("EXT", "")
	_, _ = w.Write([]byte(respXML))
}

func (s *Server) notifySubscribers() {
	s.mu.Lock()
	if len(s.subs) == 0 {
		s.mu.Unlock()
		return
	}
	cur := s.currentMedia
	nxt := s.nextMedia
	prog := s.progress
	targets := make([]*subscription, 0, len(s.subs))
	seqs := make([]int, 0, len(s.subs))
	for _, sub := range s.subs {
		targets = append(targets, sub)
		seqs = append(seqs, sub.seq)
		sub.seq++
	}
	s.mu.Unlock()

	rel := formatSecondsToTime(prog.CurrentTime)
	dur := formatSecondsToTime(prog.Duration)

	innerEvent := fmt.Sprintf(`<Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/">
  <InstanceID val="0">
    <TransportState val="%s"/>
    <TransportStatus val="OK"/>
    <AVTransportURI val="%s"/>
    <AVTransportURIMetaData val="%s"/>
    <NextAVTransportURI val="%s"/>
    <NextAVTransportURIMetaData val="%s"/>
    <CurrentTrackURI val="%s"/>
    <CurrentTrackMetaData val="%s"/>
    <CurrentTrackDuration val="%s"/>
    <RelativeTimePosition val="%s"/>
    <AbsoluteTimePosition val="%s"/>
  </InstanceID>
</Event>`,
		cur.State,
		escapeXML(cur.URI),
		escapeXML(cur.Metadata),
		escapeXML(nxt.URI),
		escapeXML(nxt.Metadata),
		escapeXML(cur.URI),
		escapeXML(cur.Metadata),
		dur, rel, rel,
	)

	body := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property>
    <LastChange>%s</LastChange>
  </e:property>
</e:propertyset>`, escapeXML(innerEvent))

	s.postGenaNotifications(targets, seqs, body, s.subs, "AVTransport")
}

func (s *Server) postGenaNotifications(targets []*subscription, seqs []int, body string, subMap map[string]*subscription, serviceName string) {
	for i, sub := range targets {
		rawURL := strings.TrimSpace(strings.Split(strings.NewReplacer("<", "", ">", "").Replace(sub.callbackURL), ",")[0])
		if rawURL == "" {
			continue
		}
		req, err := http.NewRequest("NOTIFY", rawURL, strings.NewReader(body))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
		req.Header.Set("NT", "upnp:event")
		req.Header.Set("NTS", "upnp:propchange")
		req.Header.Set("SID", sub.sid)
		req.Header.Set("SEQ", strconv.Itoa(seqs[i]))
		req.Close = true

		resp, err := s.httpClient.Do(req)
		if err != nil {
			msg := err.Error()
			log.Printf("[%s Eventing] Failed to notify %s (%s)", serviceName, sub.sid, msg)
			if strings.Contains(msg, "refused") || strings.Contains(msg, "unreachable") {
				s.mu.Lock()
				delete(subMap, sub.sid)
				s.mu.Unlock()
			}
			continue
		}
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusPreconditionFailed {
			s.mu.Lock()
			delete(subMap, sub.sid)
			s.mu.Unlock()
		} else {
			log.Printf("[%s Eventing] NOTIFY OK (%d) -> %s [seq=%d]", serviceName, resp.StatusCode, rawURL, seqs[i])
		}
	}
}

// GetAllIPs returns all active non-loopback IPv4 interfaces.
func GetAllIPs() []NetInterface {
	var list []NetInterface
	ifaces, err := net.Interfaces()
	if err != nil {
		return list
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() {
				continue
			}
			list = append(list, NetInterface{
				Name:    iface.Name,
				Address: ip4.String(),
			})
		}
	}
	return list
}

// GetLocalIP picks preferredIP if active, otherwise auto-selects the best physical LAN IPv4.
func GetLocalIP(preferredIP string) string {
	ips := GetAllIPs()
	if preferredIP != "" {
		for _, item := range ips {
			if item.Address == preferredIP {
				return preferredIP
			}
		}
	}
	for _, item := range ips {
		lower := strings.ToLower(item.Name)
		isVirtual := strings.Contains(lower, "virtual") || strings.Contains(lower, "vbox") ||
			strings.Contains(lower, "vmware") || strings.Contains(lower, "hyper-v") ||
			strings.Contains(lower, "wsl") || strings.Contains(lower, "vethernet") ||
			strings.Contains(lower, "tailscale") || strings.Contains(lower, "zerotier") ||
			strings.Contains(lower, "loopback") || strings.Contains(lower, "host-only")
		isProxy := strings.HasPrefix(item.Address, "198.18.")
		isLAN := strings.HasPrefix(item.Address, "192.168.") || strings.HasPrefix(item.Address, "10.")
		if !isVirtual && !isProxy && isLAN {
			return item.Address
		}
	}
	for _, item := range ips {
		if !strings.HasPrefix(item.Address, "198.18.") {
			return item.Address
		}
	}
	if len(ips) > 0 {
		return ips[0].Address
	}
	return "127.0.0.1"
}

func extractSOAPFields(raw []byte) map[string]string {
	out := make(map[string]string)
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var stack []string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				key := stack[len(stack)-1]
				val := string(t)
				if strings.TrimSpace(val) != "" {
					out[key] += val
				}
			}
		}
	}
	return out
}

func parseDIDLMetadata(metaXML string) (string, string, string, string) {
	if strings.TrimSpace(metaXML) == "" {
		return "Unknown Media", "", "", ""
	}
	fields := extractSOAPFields([]byte(metaXML))
	title := strings.TrimSpace(fields["title"])
	if title == "" {
		title = "Unknown Media"
	}
	creator := strings.TrimSpace(fields["creator"])
	albumArt := strings.TrimSpace(fields["albumArtURI"])
	upnpClass := strings.TrimSpace(fields["class"])
	return title, creator, albumArt, upnpClass
}

func detectMediaType(rawURL, upnpClass string) string {
	lowerClass := strings.ToLower(upnpClass)
	if strings.Contains(lowerClass, "videoitem") {
		return "video"
	}
	if strings.Contains(lowerClass, "audioitem") || strings.Contains(lowerClass, "musictrack") {
		return "audio"
	}
	lowerURL := strings.ToLower(rawURL)
	if u, err := url.Parse(rawURL); err == nil {
		ext := strings.ToLower(path.Ext(u.Path))
		switch ext {
		case ".mp4", ".mkv", ".webm", ".mov", ".avi", ".m4v", ".ts", ".m3u8", ".flv":
			return "video"
		case ".mp3", ".m4a", ".flac", ".wav", ".ogg", ".aac", ".wma":
			return "audio"
		}
	}
	if strings.Contains(lowerURL, "video") || strings.Contains(lowerURL, "mime=video") {
		return "video"
	}
	return "audio"
}

func buildFilename(rawURL, title, mediaType string) string {
	ext := ""
	if u, err := url.Parse(rawURL); err == nil {
		ext = path.Ext(u.Path)
	}
	if ext != "" && !strings.HasSuffix(title, ext) {
		return title + ext
	}
	if ext == "" {
		if mediaType == "video" {
			return title + ".mp4"
		}
		return title + ".mp3"
	}
	return title
}

func parseTimeToSeconds(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		if len(parts) == 3 {
			h, _ := strconv.ParseFloat(parts[0], 64)
			m, _ := strconv.ParseFloat(parts[1], 64)
			sec, _ := strconv.ParseFloat(parts[2], 64)
			return h*3600 + m*60 + sec
		}
		if len(parts) == 2 {
			m, _ := strconv.ParseFloat(parts[0], 64)
			sec, _ := strconv.ParseFloat(parts[1], 64)
			return m*60 + sec
		}
	}
	v, err := strconv.ParseFloat(s, 64)
	if err == nil {
		if v > 10000 {
			return v / 1000
		}
		return v
	}
	return 0
}

func formatSecondsToTime(seconds float64) string {
	if seconds < 0 {
		return "00:00:00"
	}
	total := int(seconds)
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

func escapeXML(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func soapEmptyResponse(name string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:%s xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`, name)
}

func soapFaultXML(code int, desc string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>%d</errorCode>
          <errorDescription>%s</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`, code, desc)
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// ResolveDefaultDownloadDir returns the default downloads folder next to the executable or cwd.
func ResolveDefaultDownloadDir(baseDir string) string {
	return filepath.Join(baseDir, "downloads")
}

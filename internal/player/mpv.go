package player

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Callbacks receives playback state updates from mpv.
type Callbacks struct {
	OnProgress    func(currentTime, duration float64)
	OnStateChange func(state string)
	OnEnded       func()
}

type ipcResult struct {
	data interface{}
	err  string
}

// MPVPlayer controls a background mpv instance over its JSON IPC socket.
type MPVPlayer struct {
	mu          sync.Mutex
	cmd         *exec.Cmd
	conn        net.Conn
	sockPath    string
	audioDevice string
	volume      int
	muted       bool
	paused      bool
	playing     bool
	currentTime float64
	duration    float64
	lastReport  time.Time
	reqID       atomic.Int64
	stopCh      chan struct{}
	stopped     atomic.Bool
	cb          Callbacks
	cbCh        chan func()

	// IPC command responses (request_id -> waiter).
	pendingMu sync.Mutex
	pending   map[int64]chan ipcResult

	// mpv version detection (minor version, e.g. 35 for 0.35.1). 0 = unknown.
	mpvMinor int

	// Intercom ("喊话") state.
	// suppressDLNA: while true, DLNA callbacks (progress/state/ended) are muted.
	suppressDLNA    bool
	intercomEntryID int64
	intercomDone    func()
	overlayActive   bool
}

// NewMPVPlayer creates a new MPVPlayer instance. Call Start() to launch mpv.
func NewMPVPlayer(audioDevice string, volume int, muted bool, cb Callbacks) *MPVPlayer {
	if volume < 0 || volume > 100 {
		volume = 80
	}
	return &MPVPlayer{
		sockPath:    filepath.Join(os.TempDir(), fmt.Sprintf("dlna_tt_mpv_%d.sock", os.Getpid())),
		audioDevice: strings.TrimSpace(audioDevice),
		volume:      volume,
		muted:       muted,
		stopCh:      make(chan struct{}),
		cb:          cb,
		cbCh:        make(chan func(), 64),
		pending:     make(map[int64]chan ipcResult),
	}
}

// dispatch queues a callback to run on the serial callback goroutine so that
// the IPC reader never blocks (callbacks may issue synchronous mpv commands).
func (p *MPVPlayer) dispatch(fn func()) {
	if fn == nil {
		return
	}
	select {
	case p.cbCh <- fn:
	default:
		go fn()
	}
}

func (p *MPVPlayer) callbackLoop() {
	for {
		select {
		case <-p.stopCh:
			return
		case fn := <-p.cbCh:
			fn()
		}
	}
}

// Start launches the background mpv process and connects to its IPC socket.
func (p *MPVPlayer) Start() error {
	if _, err := exec.LookPath("mpv"); err != nil {
		return fmt.Errorf("mpv not found in PATH: %w", err)
	}
	if err := p.launchProcess(); err != nil {
		return err
	}
	go p.callbackLoop()
	go p.monitorLoop()
	return nil
}

func (p *MPVPlayer) launchProcess() error {
	p.mu.Lock()

	_ = os.Remove(p.sockPath)
	args := []string{
		"--idle=yes",
		"--no-video",
		"--no-terminal",
		"--audio-display=no",
		"--keep-open=no",
		"--ao=alsa",
		fmt.Sprintf("--input-ipc-server=%s", p.sockPath),
		fmt.Sprintf("--volume=%d", p.volume),
		"--user-agent=Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36",
	}
	if p.muted {
		args = append(args, "--mute=yes")
	}
	if p.audioDevice != "" {
		args = append(args, "--audio-device="+p.audioDevice)
	}

	cmd := exec.Command("mpv", args...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		p.mu.Unlock()
		return fmt.Errorf("failed to start mpv: %w", err)
	}
	p.cmd = cmd

	// Wait briefly for IPC socket creation
	var conn net.Conn
	var err error
	for i := 0; i < 30; i++ {
		conn, err = net.Dial("unix", p.sockPath)
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		p.mu.Unlock()
		return fmt.Errorf("failed to connect to mpv IPC socket: %w", err)
	}
	p.conn = conn
	// A fresh mpv process has no intercom state.
	p.suppressDLNA = false
	p.intercomEntryID = 0
	p.intercomDone = nil
	p.overlayActive = false

	// Subscribe to property updates
	_ = p.writeCommandLocked(conn, "observe_property", 1, "time-pos")
	_ = p.writeCommandLocked(conn, "observe_property", 2, "duration")
	_ = p.writeCommandLocked(conn, "observe_property", 3, "pause")

	if minor := detectMPVMinor(); minor > 0 {
		p.mpvMinor = minor
	}
	log.Printf("[MPV] Started (pid=%d, device=%q, minor=%d)", cmd.Process.Pid, p.audioDevice, p.mpvMinor)
	p.mu.Unlock()
	return nil
}

// detectMPVMinor runs "mpv --version" once and extracts the minor version.
// Running the binary is simpler and race-free compared to querying the IPC
// socket before the event reader loop has started.
func detectMPVMinor() int {
	out, err := exec.Command("mpv", "--version").Output()
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "mpv ") {
			if minor := ParseMPVMinor(line); minor > 0 {
				return minor
			}
		}
	}
	return 0
}

// GetVersion returns the mpv version string and records its minor version.
// The IPC reader loop must already be running when calling this.
func (p *MPVPlayer) GetVersion() (string, error) {
	data, err := p.sendCommandSync("get_property", "mpv-version")
	if err != nil {
		return "", err
	}
	ver, _ := data.(string)
	if minor := ParseMPVMinor(ver); minor > 0 {
		p.mu.Lock()
		p.mpvMinor = minor
		p.mu.Unlock()
	}
	return ver, nil
}

// ParseMPVMinor extracts the minor version from strings like "mpv 0.35.1" or "mpv 0.38.0-123".
func ParseMPVMinor(version string) int {
	fields := strings.Fields(strings.TrimSpace(version))
	for _, f := range fields {
		f = strings.TrimPrefix(f, "v")
		parts := strings.Split(f, ".")
		if len(parts) < 2 {
			continue
		}
		major, err1 := strconv.Atoi(parts[0])
		minor, err2 := strconv.Atoi(parts[1])
		if err1 == nil && err2 == nil {
			if major == 0 {
				return minor
			}
			// Future major versions: treat as newer than any 0.x.
			return 1000 + major
		}
	}
	return 0
}

func (p *MPVPlayer) monitorLoop() {
	for !p.stopped.Load() {
		p.mu.Lock()
		conn := p.conn
		cmd := p.cmd
		p.mu.Unlock()

		if conn != nil {
			p.readEvents(conn)
		}

		if p.stopped.Load() {
			return
		}

		// Clean up old process and restart
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Wait()
		}
		log.Printf("[MPV] IPC disconnected, restarting mpv in 1s...")
		select {
		case <-p.stopCh:
			return
		case <-time.After(1 * time.Second):
		}
		if err := p.launchProcess(); err != nil {
			log.Printf("[MPV] Restart failed: %v", err)
		}
	}
}

func (p *MPVPlayer) readEvents(conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 512*1024)
	for scanner.Scan() {
		var msg struct {
			Event           string      `json:"event"`
			Name            string      `json:"name"`
			Data            interface{} `json:"data"`
			Reason          string      `json:"reason"`
			Error           string      `json:"error"`
			RequestID       int64       `json:"request_id"`
			PlaylistEntryID int64       `json:"playlist_entry_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
			continue
		}

		if msg.Event == "" {
			// Command response: {"request_id":N,"error":"success","data":...}
			if msg.RequestID != 0 {
				p.pendingMu.Lock()
				ch := p.pending[msg.RequestID]
				delete(p.pending, msg.RequestID)
				p.pendingMu.Unlock()
				if ch != nil {
					ch <- ipcResult{data: msg.Data, err: msg.Error}
				}
			}
			continue
		}

		switch msg.Event {
		case "property-change":
			switch msg.Name {
			case "time-pos":
				if val, ok := msg.Data.(float64); ok {
					p.mu.Lock()
					p.currentTime = val
					dur := p.duration
					suppressed := p.suppressDLNA
					shouldReport := !suppressed && time.Since(p.lastReport) >= 500*time.Millisecond
					if shouldReport {
						p.lastReport = time.Now()
					}
					p.mu.Unlock()
					if shouldReport && p.cb.OnProgress != nil {
						cb := p.cb.OnProgress
						p.dispatch(func() { cb(val, dur) })
					}
				}
			case "duration":
				if val, ok := msg.Data.(float64); ok {
					p.mu.Lock()
					p.duration = val
					cur := p.currentTime
					suppressed := p.suppressDLNA
					p.mu.Unlock()
					if !suppressed && p.cb.OnProgress != nil {
						cb := p.cb.OnProgress
						p.dispatch(func() { cb(cur, val) })
					}
				}
			case "pause":
				if paused, ok := msg.Data.(bool); ok {
					p.mu.Lock()
					p.paused = paused
					isPlaying := p.playing
					suppressed := p.suppressDLNA
					p.mu.Unlock()
					if isPlaying && !suppressed && p.cb.OnStateChange != nil {
						cb := p.cb.OnStateChange
						state := "PLAYING"
						if paused {
							state = "PAUSED_PLAYBACK"
						}
						p.dispatch(func() { cb(state) })
					}
				}
			}

		case "start-file":
			p.mu.Lock()
			p.playing = true
			// The pause property persists across loadfile; do not assume playback
			// starts unpaused (a file loaded while paused reports PAUSED_PLAYBACK).
			pausedNow := p.paused
			p.currentTime = 0
			p.duration = 0
			suppressed := p.suppressDLNA
			p.mu.Unlock()
			if !suppressed && p.cb.OnStateChange != nil {
				cb := p.cb.OnStateChange
				state := "PLAYING"
				if pausedNow {
					state = "PAUSED_PLAYBACK"
				}
				p.dispatch(func() { cb(state) })
			}

		case "end-file":
			p.mu.Lock()
			p.playing = false
			isIntercom := p.intercomDone != nil && p.intercomEntryID != 0 && msg.PlaylistEntryID == p.intercomEntryID
			if isIntercom {
				done := p.intercomDone
				p.intercomDone = nil
				p.intercomEntryID = 0
				p.suppressDLNA = false
				p.mu.Unlock()
				// Never run user callbacks on the IPC reader goroutine: they may
				// issue synchronous mpv commands that need this loop to read replies.
				go done()
				break
			}
			suppressed := p.suppressDLNA
			p.mu.Unlock()
			if suppressed {
				// The previous media file was replaced by an intercom clip.
				break
			}
			if msg.Reason == "eof" {
				if p.cb.OnEnded != nil {
					cb := p.cb.OnEnded
					p.dispatch(cb)
				}
			} else if msg.Reason == "stop" {
				if p.cb.OnStateChange != nil {
					cb := p.cb.OnStateChange
					p.dispatch(func() { cb("STOPPED") })
				}
			} else if msg.Reason == "error" {
				log.Printf("[MPV] Playback error ended (keeping DLNA state)")
			}
		}
	}
	p.failPending()
}

// failPending wakes up all synchronous command waiters (e.g. after IPC disconnect).
func (p *MPVPlayer) failPending() {
	p.pendingMu.Lock()
	for id, ch := range p.pending {
		select {
		case ch <- ipcResult{err: "ipc disconnected"}:
		default:
		}
		delete(p.pending, id)
	}
	p.pendingMu.Unlock()
}

func (p *MPVPlayer) writeCommandWithIDLocked(conn net.Conn, id int64, args ...interface{}) error {
	if conn == nil {
		return fmt.Errorf("mpv not connected")
	}
	payload := map[string]interface{}{
		"command":    args,
		"request_id": id,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Write(b)
	_ = conn.SetWriteDeadline(time.Time{})
	if err != nil && p.cmd != nil && p.cmd.Process != nil {
		log.Printf("[MPV] IPC write failed (%v), killing mpv for auto-restart", err)
		_ = p.cmd.Process.Kill()
	}
	return err
}

func (p *MPVPlayer) writeCommandLocked(conn net.Conn, args ...interface{}) error {
	return p.writeCommandWithIDLocked(conn, p.reqID.Add(1), args...)
}

func (p *MPVPlayer) sendCommand(args ...interface{}) error {
	p.mu.Lock()
	conn := p.conn
	err := p.writeCommandLocked(conn, args...)
	p.mu.Unlock()
	return err
}

// sendCommandSync sends a command and waits for mpv's response.
func (p *MPVPlayer) sendCommandSync(args ...interface{}) (interface{}, error) {
	p.mu.Lock()
	conn := p.conn
	if conn == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("mpv not connected")
	}
	id := p.reqID.Add(1)
	ch := make(chan ipcResult, 1)
	p.pendingMu.Lock()
	p.pending[id] = ch
	p.pendingMu.Unlock()
	err := p.writeCommandWithIDLocked(conn, id, args...)
	p.mu.Unlock()
	if err != nil {
		p.pendingMu.Lock()
		delete(p.pending, id)
		p.pendingMu.Unlock()
		return nil, err
	}
	select {
	case res := <-ch:
		if res.err != "" && res.err != "success" {
			return res.data, fmt.Errorf("mpv: %s", res.err)
		}
		return res.data, nil
	case <-time.After(3 * time.Second):
		p.pendingMu.Lock()
		delete(p.pending, id)
		p.pendingMu.Unlock()
		return nil, fmt.Errorf("mpv command timeout: %v", args)
	}
}

// PlayURL loads and starts playing a media URL or local file path.
func (p *MPVPlayer) PlayURL(url string) error {
	p.clearIntercomFlags()
	// Unpause before loading so the new file's start-file event reports PLAYING.
	_ = p.sendCommand("set_property", "pause", false)
	return p.sendCommand("loadfile", url, "replace")
}

// PlayURLAt loads a URL starting at startSec (seconds) and optionally keeps it paused.
func (p *MPVPlayer) PlayURLAt(url string, startSec float64, pauseAfter bool) error {
	p.clearIntercomFlags()
	if startSec < 0 {
		startSec = 0
	}
	startOpt := fmt.Sprintf("start=%.3f", startSec)
	p.mu.Lock()
	minor := p.mpvMinor
	p.mu.Unlock()

	if pauseAfter {
		// Set pause before loading so the restored track never blips audibly.
		_, _ = p.sendCommandSync("set_property", "pause", true)
	}
	tryNew := func() error {
		_, err := p.sendCommandSync("loadfile", url, "replace", -1, startOpt)
		return err
	}
	tryOld := func() error {
		_, err := p.sendCommandSync("loadfile", url, "replace", startOpt)
		return err
	}
	var err error
	if minor >= 38 {
		err = tryNew()
	} else if minor > 0 && minor < 38 {
		err = tryOld()
		if err != nil {
			err = tryNew()
		}
	} else {
		// Unknown version: try the modern form first, then the legacy one.
		err = tryNew()
		if err != nil {
			err = tryOld()
		}
	}
	if err != nil {
		return err
	}
	if pauseAfter {
		return nil
	}
	return p.Play()
}

// Play resumes playback.
func (p *MPVPlayer) Play() error {
	return p.sendCommand("set_property", "pause", false)
}

// Pause pauses playback.
func (p *MPVPlayer) Pause() error {
	return p.sendCommand("set_property", "pause", true)
}

// Stop stops playback.
func (p *MPVPlayer) Stop() error {
	return p.sendCommand("stop")
}

// Seek seeks to an absolute position in seconds.
func (p *MPVPlayer) Seek(seconds float64) error {
	return p.sendCommand("seek", seconds, "absolute")
}

// SetVolume sets volume (0-100).
func (p *MPVPlayer) SetVolume(volume int) error {
	if volume < 0 {
		volume = 0
	} else if volume > 100 {
		volume = 100
	}
	p.mu.Lock()
	p.volume = volume
	p.mu.Unlock()
	return p.sendCommand("set_property", "volume", volume)
}

// SetMuted sets mute state.
func (p *MPVPlayer) SetMuted(muted bool) error {
	p.mu.Lock()
	p.muted = muted
	p.mu.Unlock()
	return p.sendCommand("set_property", "mute", muted)
}

// GetTimePos queries mpv for the exact current playback position in seconds.
func (p *MPVPlayer) GetTimePos() (float64, error) {
	data, err := p.sendCommandSync("get_property", "time-pos")
	if err != nil {
		return 0, err
	}
	if v, ok := data.(float64); ok {
		return v, nil
	}
	return 0, fmt.Errorf("time-pos unavailable")
}

// SetAudioDevice switches the mpv audio-device by restarting mpv cleanly so ALSA/BlueALSA never deadlocks.
func (p *MPVPlayer) SetAudioDevice(device string) error {
	device = strings.TrimSpace(device)
	p.mu.Lock()
	changed := p.audioDevice != device
	p.audioDevice = device
	if changed && p.cmd != nil && p.cmd.Process != nil {
		log.Printf("[MPV] Switching audio device to %q, restarting mpv...", device)
		_ = p.cmd.Process.Kill()
	}
	p.mu.Unlock()
	return nil
}

// GetAudioDevice returns the currently configured audio device.
func (p *MPVPlayer) GetAudioDevice() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.audioDevice
}

// StopProcess terminates the mpv process and cleans up its IPC socket.
func (p *MPVPlayer) StopProcess() {
	if !p.stopped.CompareAndSwap(false, true) {
		return
	}
	close(p.stopCh)
	p.mu.Lock()
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	p.mu.Unlock()
	_ = os.Remove(p.sockPath)
}

// ---------------------------------------------------------------------------
// Intercom ("喊话") support
// ---------------------------------------------------------------------------

func (p *MPVPlayer) clearIntercomFlags() {
	p.mu.Lock()
	p.suppressDLNA = false
	p.intercomEntryID = 0
	p.intercomDone = nil
	p.mu.Unlock()
}

// SuppressDLNA is true while an intercom clip replaces normal media playback;
// DLNA state callbacks are muted so phones do not see bogus stop/next events.
func (p *MPVPlayer) SuppressDLNA() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.suppressDLNA
}

// PlayIntercomOverlay mixes the intercom clip on top of the currently playing
// music without touching playback state or track selection: an audio filter
// chain (af=lavfi) attenuates the running music, loads the intercom clip with
// the "amovie" source filter (which starts at its own 0s when the filter graph
// is created) and combines both with amix. The music keeps playing at musicGain
// while the intercom clip plays at intercomGain (both relative to mpv volume).
//
// Note: mpv's lavfi-complex + audio-add approach was tried first and rejected:
// an external audio track added mid-playback is aligned to the main file's
// timeline (so only the tail of the clip plays), and clearing lavfi-complex
// leaves the music audio track unselected, stopping playback entirely.
//
// Returns an error when the filter graph cannot be applied; the caller should
// then fall back to PlayIntercomReplace.
func (p *MPVPlayer) PlayIntercomOverlay(file string, musicGain, intercomGain float64) error {
	// The file name is embedded in a filter-graph option without quoting;
	// only allow the safe characters of our own temp clip paths.
	if file == "" || strings.ContainsAny(file, "\"';,:[]=|\\ \t\r\n") {
		return fmt.Errorf("unsupported intercom path for overlay: %q", file)
	}
	icSource := "amovie=filename=" + file
	if intercomGain != 1.0 {
		icSource += fmt.Sprintf(",volume=%.4f", intercomGain)
	}
	graph := fmt.Sprintf("volume=%.4f[m];%s[ic];[m][ic]amix=inputs=2:normalize=0:duration=first", musicGain, icSource)
	afValue := fmt.Sprintf(`lavfi=graph="%s"`, graph)
	if _, err := p.sendCommandSync("set_property", "af", afValue); err != nil {
		_, _ = p.sendCommandSync("set_property", "af", "")
		return fmt.Errorf("af lavfi failed: %w", err)
	}
	p.mu.Lock()
	p.overlayActive = true
	p.mu.Unlock()
	return nil
}

// ClearIntercomOverlay removes the audio filter chain, immediately restoring
// the music to its unducked volume. No track re-selection is needed.
func (p *MPVPlayer) ClearIntercomOverlay() {
	p.mu.Lock()
	active := p.overlayActive
	p.overlayActive = false
	p.mu.Unlock()
	if !active {
		return
	}
	_, _ = p.sendCommandSync("set_property", "af", "")
}

// PlayIntercomReplace stops the current media and plays the intercom clip
// instead. DLNA callbacks are suppressed until the clip ends; onDone is invoked
// (from a separate goroutine) when mpv reports the end of the intercom clip.
func (p *MPVPlayer) PlayIntercomReplace(file string, onDone func()) error {
	p.mu.Lock()
	p.suppressDLNA = true
	p.intercomDone = onDone
	p.intercomEntryID = 0
	p.mu.Unlock()

	data, err := p.sendCommandSync("loadfile", file, "replace")
	if err != nil {
		p.mu.Lock()
		p.suppressDLNA = false
		p.intercomDone = nil
		p.mu.Unlock()
		return err
	}
	entryID := int64(0)
	if f, ok := data.(float64); ok {
		entryID = int64(f)
	}
	p.mu.Lock()
	p.intercomEntryID = entryID
	p.mu.Unlock()
	_, _ = p.sendCommandSync("set_property", "pause", false)
	return nil
}

// CancelIntercomFlags clears intercom bookkeeping without touching playback;
// used when a user/media command takes over during an intercom clip.
func (p *MPVPlayer) CancelIntercomFlags() {
	p.mu.Lock()
	p.suppressDLNA = false
	p.intercomEntryID = 0
	p.intercomDone = nil
	p.mu.Unlock()
}

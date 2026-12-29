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
	go p.monitorLoop()
	return nil
}

func (p *MPVPlayer) launchProcess() error {
	p.mu.Lock()
	defer p.mu.Unlock()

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
		return fmt.Errorf("failed to connect to mpv IPC socket: %w", err)
	}
	p.conn = conn

	// Subscribe to property updates
	_ = p.writeCommandLocked(conn, "observe_property", 1, "time-pos")
	_ = p.writeCommandLocked(conn, "observe_property", 2, "duration")
	_ = p.writeCommandLocked(conn, "observe_property", 3, "pause")

	log.Printf("[MPV] Started (pid=%d, device=%q)", cmd.Process.Pid, p.audioDevice)
	return nil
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
			Event  string      `json:"event"`
			Name   string      `json:"name"`
			Data   interface{} `json:"data"`
			Reason string      `json:"reason"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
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
					shouldReport := time.Since(p.lastReport) >= 500*time.Millisecond
					if shouldReport {
						p.lastReport = time.Now()
					}
					p.mu.Unlock()
					if shouldReport && p.cb.OnProgress != nil {
						p.cb.OnProgress(val, dur)
					}
				}
			case "duration":
				if val, ok := msg.Data.(float64); ok {
					p.mu.Lock()
					p.duration = val
					cur := p.currentTime
					p.mu.Unlock()
					if p.cb.OnProgress != nil {
						p.cb.OnProgress(cur, val)
					}
				}
			case "pause":
				if paused, ok := msg.Data.(bool); ok {
					p.mu.Lock()
					p.paused = paused
					isPlaying := p.playing
					p.mu.Unlock()
					if isPlaying && p.cb.OnStateChange != nil {
						if paused {
							p.cb.OnStateChange("PAUSED_PLAYBACK")
						} else {
							p.cb.OnStateChange("PLAYING")
						}
					}
				}
			}

		case "start-file":
			p.mu.Lock()
			p.playing = true
			p.paused = false
			p.currentTime = 0
			p.duration = 0
			p.mu.Unlock()
			if p.cb.OnStateChange != nil {
				p.cb.OnStateChange("PLAYING")
			}

		case "end-file":
			p.mu.Lock()
			p.playing = false
			p.mu.Unlock()
			if msg.Reason == "eof" {
				if p.cb.OnEnded != nil {
					p.cb.OnEnded()
				}
			} else if msg.Reason == "stop" {
				if p.cb.OnStateChange != nil {
					p.cb.OnStateChange("STOPPED")
				}
			} else if msg.Reason == "error" {
				log.Printf("[MPV] Playback error ended")
				if p.cb.OnStateChange != nil {
					p.cb.OnStateChange("STOPPED")
				}
			}
		}
	}
}

func (p *MPVPlayer) writeCommandLocked(conn net.Conn, args ...interface{}) error {
	if conn == nil {
		return fmt.Errorf("mpv not connected")
	}
	payload := map[string]interface{}{
		"command":    args,
		"request_id": p.reqID.Add(1),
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

func (p *MPVPlayer) sendCommand(args ...interface{}) error {
	p.mu.Lock()
	conn := p.conn
	err := p.writeCommandLocked(conn, args...)
	p.mu.Unlock()
	return err
}

// PlayURL loads and starts playing a media URL or local file path.
func (p *MPVPlayer) PlayURL(url string) error {
	if err := p.sendCommand("loadfile", url, "replace"); err != nil {
		return err
	}
	return p.sendCommand("set_property", "pause", false)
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

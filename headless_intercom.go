//go:build headless

package main

import (
	"errors"
	"fmt"
	"log"
	"os"

	"dlna_tt/internal/intercom"
)

const (
	icModeOverlay = "overlay"
	icModeReplace = "replace"
)

// intercomSnapshot captures everything needed to undo the ducking / replace
// effect once the intercom clip has finished.
type intercomSnapshot struct {
	mode       string
	origVolume int
	origMuted  bool
	hasMedia   bool
	uri        string
	pos        float64
	resumePlay bool
}

// intercomPlay is the headless (NAS + mpv) platform hook.
//
//   - Music playing: the intercom clip is mixed on top of the ducked music via
//     mpv's lavfi-complex (amix), so the music keeps playing at ~20% volume.
//   - Music paused / stopped, or overlay unsupported: playback is temporarily
//     replaced by the intercom clip and restored afterwards.
//   - The intercom itself plays at max(original volume, 60%) and is audible even
//     when the player was muted; volume/mute are restored on completion.
func (a *App) intercomPlay(clip *intercom.Clip, st IntercomState) error {
	if a.mpv == nil {
		return errors.New("mpv 播放器未启动")
	}
	path, err := clip.WriteTempFile()
	if err != nil {
		return fmt.Errorf("写入临时音频文件失败: %w", err)
	}

	media := a.server.GetMediaState()
	prog := a.server.GetProgress()
	origVol, origMuted := a.server.GetVolume()
	if origVol < 0 {
		origVol = 0
	} else if origVol > 100 {
		origVol = 100
	}

	snap := intercomSnapshot{
		origVolume: origVol,
		origMuted:  origMuted,
		hasMedia:   media.URI != "" && (media.State == "PLAYING" || media.State == "PAUSED_PLAYBACK"),
		uri:        media.URI,
		pos:        prog.CurrentTime,
		resumePlay: media.State == "PLAYING",
	}
	// Prefer mpv's exact position over the throttled (~0.5s) progress reports,
	// so a replace-mode restore resumes precisely where playback stopped.
	if snap.hasMedia && !snap.resumePlay {
		if exact, err := a.mpv.GetTimePos(); err == nil && exact >= 0 {
			snap.pos = exact
		}
	}
	if snap.pos < 0 {
		snap.pos = 0
	}

	targetVol := origVol
	if targetVol < 60 {
		targetVol = 60
	}
	if targetVol > 100 {
		targetVol = 100
	}
	_ = a.mpv.SetVolume(targetVol)
	if origMuted {
		_ = a.mpv.SetMuted(false)
	}

	started := false
	if snap.hasMedia && snap.resumePlay {
		musicAbs := float64(origVol) * 0.2
		if musicAbs < 2 {
			musicAbs = 2
		}
		musicGain := musicAbs / float64(targetVol)
		if err := a.mpv.PlayIntercomOverlay(path, musicGain, 1.0); err == nil {
			snap.mode = icModeOverlay
			started = true
			log.Printf("[Intercom] Overlay mode: music gain=%.3f, intercom volume=%d%%", musicGain, targetVol)
		} else {
			log.Printf("[Intercom] Overlay unavailable (%v), falling back to pause/resume", err)
		}
	}
	if !started {
		snap.mode = icModeReplace
		clipID := clip.ID
		done := func() { a.intercom.finish(clipID) }
		if err := a.mpv.PlayIntercomReplace(path, done); err != nil {
			_ = a.mpv.SetVolume(origVol)
			if origMuted {
				_ = a.mpv.SetMuted(true)
			}
			_ = os.Remove(path)
			return fmt.Errorf("播放喊话失败: %w", err)
		}
		log.Printf("[Intercom] Replace mode (hasMedia=%v resumePlay=%v pos=%.1f)", snap.hasMedia, snap.resumePlay, snap.pos)
	}

	a.icMu.Lock()
	a.icSnap = snap
	a.icPath = path
	a.icMu.Unlock()
	return nil
}

// intercomEnd is the headless platform hook called by the intercom manager when
// a clip finishes naturally, its timer elapses, or a media command interrupts it.
func (a *App) intercomEnd(id string, interrupted bool) {
	a.icMu.Lock()
	snap := a.icSnap
	path := a.icPath
	a.icSnap = intercomSnapshot{}
	a.icPath = ""
	a.icMu.Unlock()

	if path != "" {
		defer os.Remove(path)
	}
	if a.mpv == nil {
		return
	}

	switch snap.mode {
	case icModeOverlay:
		a.mpv.ClearIntercomOverlay()
		_ = a.mpv.SetVolume(snap.origVolume)
		_ = a.mpv.SetMuted(snap.origMuted)
	case icModeReplace:
		// Restore volume/mute first so the restored track never blips at the
		// intercom volume.
		_ = a.mpv.SetVolume(snap.origVolume)
		_ = a.mpv.SetMuted(snap.origMuted)
		if interrupted {
			if snap.hasMedia {
				// Hand playback back to the media paused at its saved position;
				// the incoming user/phone command (play/pause/stop/seek/new URL)
				// decides what happens next.
				_ = a.mpv.PlayURLAt(snap.uri, snap.pos, true)
			} else {
				a.mpv.CancelIntercomFlags()
				_ = a.mpv.Stop()
			}
			return
		}
		if snap.hasMedia {
			pos := snap.pos
			if snap.resumePlay && pos > 0.6 {
				// Progress is reported in ~0.5s steps; rewind slightly to avoid skipping.
				pos -= 0.5
			}
			if err := a.mpv.PlayURLAt(snap.uri, pos, !snap.resumePlay); err != nil {
				log.Printf("[Intercom] Failed to restore media %q: %v", snap.uri, err)
			}
		}
	}
}

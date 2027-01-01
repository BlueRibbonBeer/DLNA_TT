// Package intercom provides temporary in-memory storage for voice broadcast
// ("喊话") clips and the self-signed certificate helper used by the HTTPS
// front-end that allows browsers on the LAN to access the microphone.
package intercom

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// MaxClipBytes is the maximum size of a single recorded clip (5 MB).
	MaxClipBytes = 5 << 20
	// MaxClipSeconds is the maximum duration of a single clip.
	MaxClipSeconds = 60.0
	// DefaultMaxClips is how many recent clips are kept in memory.
	DefaultMaxClips = 8
	// DefaultClipTTL is how long a clip stays available after it was sent.
	DefaultClipTTL = 3 * time.Minute
)

var (
	// ErrTooLarge is returned when a clip exceeds MaxClipBytes.
	ErrTooLarge = errors.New("录音数据超过大小上限")
	// ErrEmpty is returned when a clip has no data.
	ErrEmpty = errors.New("录音数据为空")
	// ErrBadMime is returned when the content type is not an audio type.
	ErrBadMime = errors.New("不支持的音频格式")
	// ErrTooLong is returned when the reported duration exceeds MaxClipSeconds.
	ErrTooLong = errors.New("喊话时长超过上限（60 秒）")
)

// Clip is a single recorded voice clip kept in memory.
type Clip struct {
	ID        string
	Mime      string
	Data      []byte
	Duration  float64
	CreatedAt time.Time
}

// Store is a small thread-safe, size-bounded in-memory clip store.
type Store struct {
	mu       sync.Mutex
	clips    map[string]*Clip
	order    []string
	maxClips int
	ttl      time.Duration
	now      func() time.Time
}

// NewStore creates a Store holding at most maxClips clips for at most ttl.
func NewStore(maxClips int, ttl time.Duration) *Store {
	if maxClips <= 0 {
		maxClips = DefaultMaxClips
	}
	if ttl <= 0 {
		ttl = DefaultClipTTL
	}
	return &Store{
		clips:    make(map[string]*Clip),
		maxClips: maxClips,
		ttl:      ttl,
		now:      time.Now,
	}
}

// NormalizeMime lower-cases the media type part and keeps parameters (e.g. codecs=opus).
func NormalizeMime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "audio/webm"
	}
	parts := strings.Split(raw, ";")
	base := strings.ToLower(strings.TrimSpace(parts[0]))
	if len(parts) == 1 {
		return base
	}
	rest := strings.TrimSpace(strings.Join(parts[1:], ";"))
	if rest == "" {
		return base
	}
	return base + "; " + rest
}

// ExtForMime returns a file extension suitable for storing the clip as a temp file.
func ExtForMime(mime string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch base {
	case "audio/webm":
		return ".webm"
	case "audio/ogg":
		return ".ogg"
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac":
		return ".m4a"
	case "audio/mpeg", "audio/mp3":
		return ".mp3"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	default:
		return ".webm"
	}
}

func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Put validates and stores a clip, evicting the oldest clips when full.
func (s *Store) Put(mime string, data []byte, duration float64) (*Clip, error) {
	if len(data) == 0 {
		return nil, ErrEmpty
	}
	if len(data) > MaxClipBytes {
		return nil, ErrTooLarge
	}
	mime = NormalizeMime(mime)
	if !strings.HasPrefix(mime, "audio/") {
		return nil, ErrBadMime
	}
	if duration < 0 {
		duration = 0
	}
	if duration > MaxClipSeconds+1 {
		return nil, ErrTooLong
	}
	if duration > MaxClipSeconds {
		duration = MaxClipSeconds
	}

	clip := &Clip{
		ID:        newID(),
		Mime:      mime,
		Data:      data,
		Duration:  duration,
		CreatedAt: s.now(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(s.now())
	for len(s.order) >= s.maxClips {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.clips, oldest)
	}
	s.clips[clip.ID] = clip
	s.order = append(s.order, clip.ID)
	return clip, nil
}

// Get returns the clip with the given id, or nil.
func (s *Store) Get(id string) *Clip {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clip := s.clips[id]
	if clip == nil {
		return nil
	}
	if s.now().Sub(clip.CreatedAt) > s.ttl {
		delete(s.clips, id)
		s.removeFromOrderLocked(id)
		return nil
	}
	return clip
}

// Delete removes a clip by id.
func (s *Store) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.clips[id]; !ok {
		return
	}
	delete(s.clips, id)
	s.removeFromOrderLocked(id)
}

// Cleanup removes expired clips and returns how many were removed.
func (s *Store) Cleanup() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictExpiredLocked(s.now())
}

// Count returns the number of clips currently stored (including not-yet-cleaned expired ones).
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clips)
}

func (s *Store) evictExpiredLocked(now time.Time) int {
	removed := 0
	for id, clip := range s.clips {
		if now.Sub(clip.CreatedAt) > s.ttl {
			delete(s.clips, id)
			removed++
		}
	}
	if removed > 0 {
		kept := s.order[:0]
		for _, id := range s.order {
			if _, ok := s.clips[id]; ok {
				kept = append(kept, id)
			}
		}
		s.order = kept
	}
	return removed
}

func (s *Store) removeFromOrderLocked(id string) {
	kept := s.order[:0]
	for _, existing := range s.order {
		if existing != id {
			kept = append(kept, existing)
		}
	}
	s.order = kept
}

// WriteTempFile writes the clip to a private temporary file and returns its path.
// The caller is responsible for removing the file.
func (c *Clip) WriteTempFile() (string, error) {
	dir := filepath.Join(os.TempDir(), "dlna_tt_intercom")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, c.ID+ExtForMime(c.Mime))
	if err := os.WriteFile(path, c.Data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// CleanupTempDir removes any leftover temp files from previous runs.
func CleanupTempDir() {
	_ = os.RemoveAll(filepath.Join(os.TempDir(), "dlna_tt_intercom"))
}

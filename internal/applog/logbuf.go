package applog

import (
	"bytes"
	"sync"
)

// RingBuffer is a thread-safe line-based log buffer keeping the latest maxLines entries.
type RingBuffer struct {
	mu       sync.Mutex
	lines    []string
	maxLines int
	partial  bytes.Buffer
}

// NewRingBuffer creates a RingBuffer retaining up to maxLines log lines.
func NewRingBuffer(maxLines int) *RingBuffer {
	if maxLines <= 0 {
		maxLines = 200
	}
	return &RingBuffer{
		maxLines: maxLines,
	}
}

// Write implements io.Writer so it can be passed to log.SetOutput.
func (r *RingBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.partial.Write(p)
	for {
		line, err := r.partial.ReadString('\n')
		if err != nil {
			// Put incomplete trailing text back into partial buffer
			r.partial.WriteString(line)
			break
		}
		trimmed := string(bytes.TrimRight([]byte(line), "\r\n"))
		if trimmed != "" {
			r.lines = append(r.lines, trimmed)
			if len(r.lines) > r.maxLines {
				r.lines = r.lines[len(r.lines)-r.maxLines:]
			}
		}
	}
	return len(p), nil
}

// Lines returns a copy of all buffered log lines.
func (r *RingBuffer) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.lines))
	copy(out, r.lines)
	return out
}

// Clear empties the log buffer.
func (r *RingBuffer) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = nil
	r.partial.Reset()
}

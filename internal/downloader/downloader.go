package downloader

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bogem/id3v2/v2"
)

const (
	maxConcurrent = 5
	maxQueueSize  = 50
)

var invalidFilenameChars = regexp.MustCompile(`[\\/:*?"<>|]`)

// DownloadTask represents a single media download item in the queue.
type DownloadTask struct {
	ID              string `json:"id"`
	URL             string `json:"url"`
	Filename        string `json:"filename"`
	Creator         string `json:"creator,omitempty"`
	AlbumArt        string `json:"albumArt,omitempty"`
	Status          string `json:"status"` // pending, downloading, completed, failed, paused
	Progress        int    `json:"progress"`
	TotalBytes      int64  `json:"totalBytes"`
	DownloadedBytes int64  `json:"downloadedBytes"`
	Error           string `json:"error,omitempty"`
	AddedAt         string `json:"addedAt"`
}

// Downloader manages concurrent media downloads and local MP3 ID3 deduplication.
type Downloader struct {
	mu             sync.Mutex
	queue          []*DownloadTask
	downloadDir    string
	onStatusChange func([]DownloadTask)
	cancels        map[string]context.CancelFunc
	activeCount    int
}

var supportedMediaExts = map[string]bool{
	".mp3":  true,
	".m4a":  true,
	".flac": true,
	".wav":  true,
	".ogg":  true,
	".aac":  true,
	".mp4":  true,
	".mkv":  true,
	".webm": true,
	".mov":  true,
	".avi":  true,
}

// New creates a new Downloader saving files to downloadDir.
func New(downloadDir string, onStatusChange func([]DownloadTask)) *Downloader {
	_ = os.MkdirAll(downloadDir, 0755)
	d := &Downloader{
		downloadDir:    downloadDir,
		onStatusChange: onStatusChange,
		cancels:        make(map[string]context.CancelFunc),
	}
	d.ScanLocalFiles()
	return d
}

// ScanLocalFiles scans downloadDir for existing media files and adds them as completed tasks if not already queued.
func (d *Downloader) ScanLocalFiles() {
	d.mu.Lock()
	dir := d.downloadDir
	entries, err := os.ReadDir(dir)
	if err != nil {
		d.mu.Unlock()
		return
	}

	existingNames := make(map[string]bool, len(d.queue))
	for _, t := range d.queue {
		existingNames[t.Filename] = true
	}

	added := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if !supportedMediaExts[ext] || existingNames[name] {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() <= 0 {
			continue
		}
		var creator string
		if ext == ".mp3" {
			creator = readMP3Artist(filepath.Join(dir, name))
		}
		d.queue = append(d.queue, &DownloadTask{
			ID:              randomID(),
			URL:             "local://" + name,
			Filename:        name,
			Creator:         creator,
			Status:          "completed",
			Progress:        100,
			TotalBytes:      info.Size(),
			DownloadedBytes: info.Size(),
			AddedAt:         info.ModTime().UTC().Format(time.RFC3339),
		})
		existingNames[name] = true
		added++
	}
	d.pruneLocked()
	d.mu.Unlock()

	if added > 0 {
		log.Printf("[Downloader] Scanned %d existing media files in %s", added, dir)
		d.notify()
	}
}

// GetDownloadDir returns the current download directory.
func (d *Downloader) GetDownloadDir() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.downloadDir
}

// SetDownloadDir updates the download directory and creates it if needed.
func (d *Downloader) SetDownloadDir(newDir string) error {
	abs, err := filepath.Abs(newDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0755); err != nil {
		return err
	}
	d.mu.Lock()
	d.downloadDir = abs
	d.mu.Unlock()
	log.Printf("[Downloader] Download directory updated to: %s", abs)
	d.ScanLocalFiles()
	return nil
}

// GetTasks returns a snapshot of the current download queue.
func (d *Downloader) GetTasks() []DownloadTask {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshotLocked()
}

func (d *Downloader) snapshotLocked() []DownloadTask {
	out := make([]DownloadTask, len(d.queue))
	for i, t := range d.queue {
		out[i] = *t
	}
	return out
}

func (d *Downloader) notify() {
	if d.onStatusChange != nil {
		d.onStatusChange(d.GetTasks())
	}
}

// AddTask enqueues a media download with local file & ID3 artist deduplication.
func (d *Downloader) AddTask(rawURL, filename, creator, albumArt string) {
	d.mu.Lock()
	for _, t := range d.queue {
		if t.URL == rawURL {
			d.mu.Unlock()
			log.Printf("[Downloader] URL already in queue: %s", rawURL)
			return
		}
	}

	cleanName := strings.TrimSpace(invalidFilenameChars.ReplaceAllString(filename, "_"))
	if cleanName == "" {
		ext := ".media"
		if u, err := url.Parse(rawURL); err == nil {
			if e := path.Ext(u.Path); e != "" {
				ext = e
			}
		}
		cleanName = fmt.Sprintf("media_%d%s", time.Now().UnixMilli(), ext)
	}

	dir := d.downloadDir
	filePath := filepath.Join(dir, cleanName)
	shouldSkip := false
	var localSize int64

	if info, err := os.Stat(filePath); err == nil && info.Size() > 0 {
		localSize = info.Size()
		if strings.HasSuffix(strings.ToLower(cleanName), ".mp3") {
			localArtist := readMP3Artist(filePath)
			targetArtist := strings.TrimSpace(creator)
			if localArtist == targetArtist {
				shouldSkip = true
			} else {
				log.Printf("[Downloader] File %q exists but artist differs (Local: %q, Target: %q).", cleanName, localArtist, targetArtist)
				prefix := "new_"
				if targetArtist != "" {
					prefix = invalidFilenameChars.ReplaceAllString(targetArtist, "_") + " - "
				}
				cleanName = prefix + cleanName
				filePath = filepath.Join(dir, cleanName)
				if info2, err2 := os.Stat(filePath); err2 == nil && info2.Size() > 0 {
					if readMP3Artist(filePath) == targetArtist {
						shouldSkip = true
						localSize = info2.Size()
					}
				}
			}
		} else {
			shouldSkip = true
		}
	}

	status := "pending"
	progress := 0
	var downloaded int64
	if shouldSkip {
		status = "completed"
		progress = 100
		downloaded = localSize
		log.Printf("[Downloader] File %q already exists locally with matching artist. Skipping download.", cleanName)
	}

	task := &DownloadTask{
		ID:              randomID(),
		URL:             rawURL,
		Filename:        cleanName,
		Creator:         creator,
		AlbumArt:        strings.TrimSpace(albumArt),
		Status:          status,
		Progress:        progress,
		TotalBytes:      localSize,
		DownloadedBytes: downloaded,
		AddedAt:         time.Now().UTC().Format(time.RFC3339),
	}

	d.queue = append(d.queue, task)
	d.pruneLocked()
	log.Printf("[Downloader] Added task: %s (%s)", cleanName, rawURL)
	d.mu.Unlock()

	d.notify()
	d.processQueue()
}

func (d *Downloader) pruneLocked() {
	for len(d.queue) > maxQueueSize {
		idx := -1
		for i, t := range d.queue {
			if t.Status == "completed" || t.Status == "failed" {
				idx = i
				break
			}
		}
		if idx == -1 {
			break
		}
		d.queue = append(d.queue[:idx], d.queue[idx+1:]...)
	}
}

func (d *Downloader) processQueue() {
	for {
		d.mu.Lock()
		if d.activeCount >= maxConcurrent {
			d.mu.Unlock()
			return
		}
		var next *DownloadTask
		for _, t := range d.queue {
			if t.Status == "pending" {
				next = t
				break
			}
		}
		if next == nil {
			d.mu.Unlock()
			return
		}
		next.Status = "downloading"
		next.Error = ""
		d.activeCount++
		dir := d.downloadDir
		d.mu.Unlock()

		d.notify()
		go d.downloadOne(next, dir)
	}
}

func (d *Downloader) downloadOne(task *DownloadTask, dir string) {
	defer func() {
		d.mu.Lock()
		if d.activeCount > 0 {
			d.activeCount--
		}
		delete(d.cancels, task.ID)
		d.mu.Unlock()
		d.notify()
		d.processQueue()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	d.mu.Lock()
	d.cancels[task.ID] = cancel
	d.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, task.URL, nil)
	if err != nil {
		d.markFailed(task, err.Error())
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return
		}
		d.markFailed(task, err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		d.markFailed(task, fmt.Sprintf("Request failed with status code %d", resp.StatusCode))
		return
	}

	_ = os.MkdirAll(dir, 0755)
	filePath := filepath.Join(dir, task.Filename)
	out, err := os.Create(filePath)
	if err != nil {
		d.markFailed(task, err.Error())
		return
	}

	d.mu.Lock()
	task.TotalBytes = resp.ContentLength
	task.DownloadedBytes = 0
	d.mu.Unlock()

	buf := make([]byte, 32*1024)
	lastEmit := time.Now()
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, wErr := out.Write(buf[:n]); wErr != nil {
				_ = out.Close()
				_ = os.Remove(filePath)
				d.markFailed(task, wErr.Error())
				return
			}
			d.mu.Lock()
			task.DownloadedBytes += int64(n)
			if task.TotalBytes > 0 {
				pct := int((task.DownloadedBytes * 100) / task.TotalBytes)
				if pct > 100 {
					pct = 100
				}
				task.Progress = pct
			}
			d.mu.Unlock()

			if time.Since(lastEmit) > 300*time.Millisecond {
				lastEmit = time.Now()
				d.notify()
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			_ = out.Close()
			_ = os.Remove(filePath)
			if ctx.Err() == context.Canceled {
				return
			}
			d.markFailed(task, readErr.Error())
			return
		}
	}
	_ = out.Close()

	if strings.HasSuffix(strings.ToLower(task.Filename), ".mp3") {
		writeMP3Tags(filePath, strings.TrimSuffix(task.Filename, filepath.Ext(task.Filename)), task.Creator, task.AlbumArt)
	}

	d.mu.Lock()
	task.Status = "completed"
	task.Progress = 100
	if task.TotalBytes <= 0 {
		task.TotalBytes = task.DownloadedBytes
	}
	d.mu.Unlock()
	log.Printf("[Downloader] Download completed: %s", task.Filename)
}

func (d *Downloader) markFailed(task *DownloadTask, errMsg string) {
	d.mu.Lock()
	if task.Status == "paused" {
		d.mu.Unlock()
		return
	}
	task.Status = "failed"
	task.Error = errMsg
	d.mu.Unlock()
	log.Printf("[Downloader] Download failed for %s: %s", task.Filename, errMsg)
}

// PauseTask pauses a pending or downloading task.
func (d *Downloader) PauseTask(id string) {
	d.mu.Lock()
	for _, t := range d.queue {
		if t.ID == id && (t.Status == "pending" || t.Status == "downloading") {
			t.Status = "paused"
			if cancel, ok := d.cancels[id]; ok {
				cancel()
			}
			break
		}
	}
	d.mu.Unlock()
	d.notify()
}

// ResumeTask resumes a paused or failed task.
func (d *Downloader) ResumeTask(id string) {
	d.mu.Lock()
	for _, t := range d.queue {
		if t.ID == id && (t.Status == "paused" || t.Status == "failed") {
			t.Status = "pending"
			t.Progress = 0
			t.DownloadedBytes = 0
			t.Error = ""
			break
		}
	}
	d.mu.Unlock()
	d.notify()
	d.processQueue()
}

// RemoveTask removes a task from the queue and cancels it if active.
func (d *Downloader) RemoveTask(id string) {
	d.mu.Lock()
	if cancel, ok := d.cancels[id]; ok {
		cancel()
		delete(d.cancels, id)
	}
	for i, t := range d.queue {
		if t.ID == id {
			d.queue = append(d.queue[:i], d.queue[i+1:]...)
			break
		}
	}
	d.mu.Unlock()
	d.notify()
}

// ClearQueue clears all non-downloading tasks.
func (d *Downloader) ClearQueue() {
	d.mu.Lock()
	var kept []*DownloadTask
	for _, t := range d.queue {
		if t.Status == "downloading" {
			kept = append(kept, t)
		}
	}
	d.queue = kept
	d.mu.Unlock()
	d.notify()
}

func readMP3Artist(filePath string) string {
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: true})
	if err != nil {
		return ""
	}
	defer tag.Close()
	return strings.TrimSpace(tag.Artist())
}

// ReadMP3Cover extracts the embedded cover art bytes and MIME type from an MP3 file.
func ReadMP3Cover(filePath string) ([]byte, string) {
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: true})
	if err != nil {
		return nil, ""
	}
	defer tag.Close()
	pics := tag.GetFrames(tag.CommonID("Attached picture"))
	for _, f := range pics {
		pic, ok := f.(id3v2.PictureFrame)
		if ok && len(pic.Picture) > 0 {
			mime := pic.MimeType
			if mime == "" {
				mime = "image/jpeg"
			}
			return pic.Picture, mime
		}
	}
	return nil, ""
}

func writeMP3Tags(filePath, title, artist, albumArtURL string) {
	tag, err := id3v2.Open(filePath, id3v2.Options{Parse: true})
	if err != nil {
		return
	}
	defer tag.Close()
	tag.SetDefaultEncoding(id3v2.EncodingUTF8)
	if title != "" {
		tag.SetTitle(title)
	}
	if artist != "" {
		tag.SetArtist(artist)
	}
	if albumArtURL != "" && (strings.HasPrefix(albumArtURL, "http://") || strings.HasPrefix(albumArtURL, "https://")) {
		if imgData, mime := fetchCoverBytes(albumArtURL); len(imgData) > 0 {
			tag.AddAttachedPicture(id3v2.PictureFrame{
				Encoding:    id3v2.EncodingUTF8,
				MimeType:    mime,
				PictureType: id3v2.PTFrontCover,
				Description: "Front cover",
				Picture:     imgData,
			})
			log.Printf("[Downloader] Embedded album cover (%s, %d bytes) into %s", mime, len(imgData), filepath.Base(filePath))
		}
	}
	if err := tag.Save(); err != nil {
		log.Printf("[Downloader] Failed to write ID3 tags to %s: %v", filepath.Base(filePath), err)
	} else {
		log.Printf("[Downloader] ID3 tags written to %s.", filepath.Base(filePath))
	}
}

func fetchCoverBytes(rawURL string) ([]byte, string) {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[Downloader] Failed to fetch album cover (%s): %v", rawURL, err)
		return nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, ""
	}
	// Cap cover download at 10 MB
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil || len(data) == 0 {
		return nil, ""
	}
	mime := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	if !strings.HasPrefix(mime, "image/") {
		mime = http.DetectContentType(data)
		if !strings.HasPrefix(mime, "image/") {
			mime = "image/jpeg"
		}
	}
	return data, mime
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

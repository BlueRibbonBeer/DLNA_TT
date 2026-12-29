package downloader

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteMP3TagsEmbedsCover(t *testing.T) {
	fakePNG := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(fakePNG)
	}))
	defer srv.Close()

	mp3Path := filepath.Join(t.TempDir(), "test.mp3")
	dummyMP3 := make([]byte, 256)
	dummyMP3[0] = 0xff
	dummyMP3[1] = 0xfb
	dummyMP3[2] = 0x90
	if err := os.WriteFile(mp3Path, dummyMP3, 0644); err != nil {
		t.Fatal(err)
	}

	writeMP3Tags(mp3Path, "Test Song", "Test Artist", srv.URL)

	if got := readMP3Artist(mp3Path); got != "Test Artist" {
		t.Fatalf("artist = %q, want Test Artist", got)
	}
	cover, mime := ReadMP3Cover(mp3Path)
	if mime != "image/png" {
		t.Fatalf("cover mime = %q, want image/png", mime)
	}
	if !bytes.Equal(cover, fakePNG) {
		t.Fatalf("cover bytes mismatch: got %d bytes, want %d", len(cover), len(fakePNG))
	}
}

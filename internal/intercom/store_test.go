package intercom

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStorePutGetAndValidation(t *testing.T) {
	s := NewStore(3, time.Minute)

	clip, err := s.Put("audio/webm;codecs=opus", []byte("hello"), 1.5)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if clip.Mime != "audio/webm; codecs=opus" {
		t.Fatalf("unexpected mime: %q", clip.Mime)
	}
	if got := s.Get(clip.ID); got == nil || !bytes.Equal(got.Data, []byte("hello")) {
		t.Fatalf("Get returned %+v", got)
	}
	if s.Get("missing") != nil {
		t.Fatalf("expected nil for unknown id")
	}
	if _, err := s.Put("audio/webm", nil, 1); err != ErrEmpty {
		t.Fatalf("expected ErrEmpty, got %v", err)
	}
	if _, err := s.Put("audio/webm", []byte("x"), MaxClipSeconds+5); err != ErrTooLong {
		t.Fatalf("expected ErrTooLong, got %v", err)
	}
	if _, err := s.Put("text/plain", []byte("x"), 1); err != ErrBadMime {
		t.Fatalf("expected ErrBadMime, got %v", err)
	}
	if _, err := s.Put("audio/webm", make([]byte, MaxClipBytes+1), 1); err != ErrTooLarge {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
}

func TestStoreEvictsOldestAndExpires(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewStore(2, time.Minute)
	s.now = func() time.Time { return now }

	c1, _ := s.Put("audio/webm", []byte("1"), 1)
	c2, _ := s.Put("audio/webm", []byte("2"), 1)
	c3, _ := s.Put("audio/webm", []byte("3"), 1)
	if s.Count() != 2 {
		t.Fatalf("expected 2 clips, got %d", s.Count())
	}
	if s.Get(c1.ID) != nil {
		t.Fatalf("oldest clip should have been evicted")
	}
	if s.Get(c2.ID) == nil || s.Get(c3.ID) == nil {
		t.Fatalf("newer clips should remain")
	}

	now = now.Add(2 * time.Minute)
	if s.Get(c2.ID) != nil {
		t.Fatalf("expired clip should not be returned")
	}
	if s.Cleanup() != 1 {
		t.Fatalf("expected 1 expired clip to be cleaned")
	}
}

func TestWriteTempFileAndCleanup(t *testing.T) {
	clip := &Clip{ID: "abc", Mime: "audio/mp4", Data: []byte("data")}
	path, err := clip.WriteTempFile()
	if err != nil {
		t.Fatalf("WriteTempFile: %v", err)
	}
	if filepath.Ext(path) != ".m4a" {
		t.Fatalf("unexpected ext: %s", path)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "data" {
		t.Fatalf("temp file content mismatch: %v", err)
	}
	CleanupTempDir()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temp file should be removed: %v", err)
	}
}

func TestExtForMime(t *testing.T) {
	cases := map[string]string{
		"audio/webm":             ".webm",
		"audio/webm;codecs=opus": ".webm",
		"audio/ogg":              ".ogg",
		"audio/mp4":              ".m4a",
		"audio/mpeg":             ".mp3",
		"audio/x-unknown":        ".webm",
	}
	for mime, want := range cases {
		if got := ExtForMime(mime); got != want {
			t.Errorf("ExtForMime(%q) = %q, want %q", mime, got, want)
		}
	}
}

func TestEnsureSelfSignedCertCoversIPsAndCaches(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	ips := []string{"192.168.1.10", "10.0.0.5"}

	cert, generated, err := EnsureSelfSignedCert(certPath, keyPath, ips)
	if err != nil {
		t.Fatalf("EnsureSelfSignedCert: %v", err)
	}
	if !generated {
		t.Fatalf("expected a new certificate")
	}
	if cert.Leaf == nil {
		t.Fatalf("leaf not parsed")
	}
	have := map[string]bool{}
	for _, s := range CertIPsFromCert(cert.Leaf) {
		have[s] = true
	}
	for _, want := range []string{"192.168.1.10", "10.0.0.5", "127.0.0.1"} {
		if !have[want] {
			t.Errorf("certificate missing IP SAN %s", want)
		}
	}
	// Verify it is a usable TLS keypair for server auth.
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	if _, err := tls.X509KeyPair(certPEM, mustRead(t, keyPath)); err != nil {
		t.Fatalf("keypair unusable: %v", err)
	}

	// Second call should reuse the cached files.
	_, generated, err = EnsureSelfSignedCert(certPath, keyPath, ips)
	if err != nil || generated {
		t.Fatalf("expected cached cert, generated=%v err=%v", generated, err)
	}

	// Adding a new IP must regenerate the certificate.
	_, generated, err = EnsureSelfSignedCert(certPath, keyPath, append(ips, "172.16.0.9"))
	if err != nil || !generated {
		t.Fatalf("expected regenerated cert for new IP, generated=%v err=%v", generated, err)
	}
}

func TestEnsureSelfSignedCertRegeneratesCorruptFiles(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, generated, err := EnsureSelfSignedCert(certPath, keyPath, []string{"192.168.1.2"})
	if err != nil || !generated || cert.Leaf == nil {
		t.Fatalf("expected regenerated cert, generated=%v err=%v", generated, err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

//go:build !headless

package main

import (
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestIntercomApp() *App {
	a := &App{}
	a.intercom = newIntercomManager(a)
	return a
}

func waitForState(t *testing.T, a *App, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if got := a.GetIntercomState().State; got == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("state did not become %q in %v (currently %q)", want, timeout, a.GetIntercomState().State)
}

func TestIntercomBusyRejectsSecondClip(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	first := a.sendIntercomRaw("audio/webm", "测试端", []byte("clip-1"), 1.5)
	if !first.OK || first.ID == "" {
		t.Fatalf("first send should succeed: %+v", first)
	}
	if st := a.GetIntercomState(); st.State != "playing" || st.From != "测试端" || st.ID != first.ID {
		t.Fatalf("unexpected state: %+v", st)
	}

	second := a.sendIntercomRaw("audio/webm", "other", []byte("clip-2"), 1.0)
	if second.OK || !second.Busy {
		t.Fatalf("second send should be rejected as busy: %+v", second)
	}
	if !strings.Contains(second.Error, "请稍候") {
		t.Fatalf("busy error should mention 请稍候, got %q", second.Error)
	}

	// Unknown id must not finish the active clip.
	a.ReportIntercomFinished("not-the-active-id")
	if got := a.GetIntercomState().State; got != "playing" {
		t.Fatalf("wrong id should not finish the clip, state=%q", got)
	}

	// Finishing the active clip releases the busy state.
	a.ReportIntercomFinished(first.ID)
	if got := a.GetIntercomState().State; got != "idle" {
		t.Fatalf("expected idle after finish, got %q", got)
	}

	// A new clip is accepted again.
	third := a.sendIntercomRaw("audio/webm", "测试端", []byte("clip-3"), 1.0)
	if !third.OK {
		t.Fatalf("send after finish should succeed: %+v", third)
	}
	a.ReportIntercomFinished(third.ID)
}

func TestIntercomTimerFinishesClip(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	res := a.sendIntercomRaw("audio/webm", "timer", []byte("short"), 0.1)
	if !res.OK {
		t.Fatalf("send failed: %+v", res)
	}
	// Timer fires at duration + 0.6s.
	waitForState(t, a, "idle", 3*time.Second)

	// After natural completion the clip stays downloadable until TTL cleanup.
	if a.intercom.store.Get(res.ID) == nil {
		t.Fatalf("clip should still be available shortly after playback")
	}
}

func TestIntercomInterruptReleasesImmediately(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	res := a.sendIntercomRaw("audio/webm", "phone", []byte("long clip"), 30)
	if !res.OK {
		t.Fatalf("send failed: %+v", res)
	}
	a.interruptIntercomForControl()
	if got := a.GetIntercomState().State; got != "idle" {
		t.Fatalf("expected idle after interrupt, got %q", got)
	}
	next := a.sendIntercomRaw("audio/webm", "phone", []byte("next"), 1)
	if !next.OK {
		t.Fatalf("send after interrupt should succeed: %+v", next)
	}
	a.ReportIntercomFinished(next.ID)
}

func TestIntercomValidationAndBase64(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	if r := a.sendIntercomRaw("text/plain", "x", []byte("data"), 1); r.OK || r.Error == "" {
		t.Fatalf("non-audio mime should be rejected: %+v", r)
	}
	if r := a.sendIntercomRaw("audio/webm", "x", nil, 1); r.OK {
		t.Fatalf("empty clip should be rejected: %+v", r)
	}
	if r := a.sendIntercomRaw("audio/webm", "x", []byte("data"), 120); r.OK {
		t.Fatalf("too long clip should be rejected: %+v", r)
	}
	if r := a.sendIntercomRaw("audio/webm", "x", make([]byte, 6<<20), 1); r.OK {
		t.Fatalf("oversized clip should be rejected: %+v", r)
	}
	if r := a.SendIntercom("not-base64!!", "audio/webm", "x", 1); r.OK {
		t.Fatalf("invalid base64 should be rejected: %+v", r)
	}

	b64 := base64.StdEncoding.EncodeToString([]byte("hello"))
	r := a.SendIntercom(b64, "audio/webm", "Wails", 0.2)
	if !r.OK {
		t.Fatalf("valid base64 clip should be accepted: %+v", r)
	}
	a.ReportIntercomFinished(r.ID)
}

func TestIntercomConcurrentSendsOnlyOneWins(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	const n = 12
	results := make([]IntercomSendResult, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = a.sendIntercomRaw("audio/webm", "race", []byte("data"), 0.2)
		}(i)
	}
	close(start)
	wg.Wait()

	okCount := 0
	winner := ""
	for _, r := range results {
		if r.OK {
			okCount++
			winner = r.ID
		} else if !r.Busy {
			t.Fatalf("rejected result should be busy: %+v", r)
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly one winner, got %d", okCount)
	}
	a.ReportIntercomFinished(winner)
}

func TestIntercomStatePayload(t *testing.T) {
	a := newTestIntercomApp()
	defer a.intercom.close()

	res := a.sendIntercomRaw("audio/webm;codecs=opus", "Android 手机", []byte("abc"), 2.0)
	if !res.OK {
		t.Fatalf("send failed: %+v", res)
	}
	st := a.GetIntercomState()
	if st.URL != "/api/intercom/audio?id="+res.ID {
		t.Fatalf("unexpected URL: %q", st.URL)
	}
	if st.Duration != 2.0 || st.StartedAt == 0 {
		t.Fatalf("unexpected state fields: %+v", st)
	}
	if clip := a.intercom.store.Get(res.ID); clip == nil || clip.Mime != "audio/webm; codecs=opus" {
		t.Fatalf("unexpected stored clip: %+v", clip)
	}
	a.ReportIntercomFinished(res.ID)
}

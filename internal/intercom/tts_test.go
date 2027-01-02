package intercom

import (
	"context"
	"testing"
	"time"
)

func TestSynthesizeEdgeTTS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	mp3, dur, err := SynthesizeEdgeTTS(ctx, "吃饭啦，请下楼", "zh-CN-XiaoxiaoNeural")
	if err != nil {
		t.Fatalf("SynthesizeEdgeTTS failed: %v", err)
	}
	if len(mp3) < 1000 {
		t.Fatalf("expected >= 1000 MP3 bytes, got %d", len(mp3))
	}
	if dur < 1.0 {
		t.Fatalf("expected duration >= 1.0s, got %.2f", dur)
	}
	t.Logf("Synthesized %d bytes (~%.2fs)", len(mp3), dur)
}

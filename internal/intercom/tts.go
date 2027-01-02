package intercom

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	edgeTrustedClientToken = "6A5AA1D4EAFF4E9FB37E23D68491D6F4"
	edgeSecMSGECVersion    = "2-143.0.3650.75"
	edgeWSSBase            = "wss://speech.platform.bing.com/consumer/speech/synthesize/readaloud/edge/v1"
	edgeOutputFormat       = "audio-24khz-48kbitrate-mono-mp3"
	edgeDefaultVoice       = "zh-CN-XiaoxiaoNeural"
	edgeMP3BytesPerSec     = 6000.0 // 48 kbps = 6000 bytes/sec
	MaxTTSTextRunes        = 500
)

// TTSVoice describes a selectable Edge TTS voice.
type TTSVoice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// SupportedTTSVoices lists curated Chinese/English Edge TTS voices.
var SupportedTTSVoices = []TTSVoice{
	{ID: "zh-CN-XiaoxiaoNeural", Label: "晓晓 (女声 · 自然亲切)"},
	{ID: "zh-CN-YunxiNeural", Label: "云希 (男声 · 阳光开朗)"},
	{ID: "zh-CN-YunjianNeural", Label: "云健 (男声 · 沉稳播音)"},
	{ID: "zh-CN-XiaoyiNeural", Label: "晓伊 (女声 · 活泼清晰)"},
	{ID: "zh-HK-HiuGaaiNeural", Label: "晓佳 (粤语女声)"},
	{ID: "en-US-JennyNeural", Label: "Jenny (English)"},
}

func isAllowedVoice(voice string) bool {
	for _, v := range SupportedTTSVoices {
		if v.ID == voice {
			return true
		}
	}
	return false
}

func randomHex16() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func escapeXMLText(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// SynthesizeEdgeTTS converts text into MP3 audio bytes using Microsoft Edge's
// online ReadAloud WebSocket service, returning (mp3Bytes, estimatedDurationSec, err).
func SynthesizeEdgeTTS(ctx context.Context, text, voice string) ([]byte, float64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, 0, fmt.Errorf("喊话文字不能为空")
	}
	if len([]rune(text)) > MaxTTSTextRunes {
		return nil, 0, fmt.Errorf("喊话文字过长（最多 %d 字）", MaxTTSTextRunes)
	}
	voice = strings.TrimSpace(voice)
	if !isAllowedVoice(voice) {
		voice = edgeDefaultVoice
	}

	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}

	connID := randomHex16()
	secGEC := generateSecMSGECv2(time.Now().UTC())
	wsURL := fmt.Sprintf("%s?TrustedClientToken=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=%s&ConnectionId=%s",
		edgeWSSBase, edgeTrustedClientToken, secGEC, edgeSecMSGECVersion, connID)

	headers := http.Header{}
	headers.Set("Pragma", "no-cache")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Origin", "chrome-extension://jdiccldimpdaibmpdkjnbmckianbfold")
	headers.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36 Edg/143.0.0.0")
	headers.Set("Accept-Language", "en-US,en;q=0.9")
	headers.Set("Cookie", fmt.Sprintf("muid=%s;", generateMUID()))

	dialer := websocket.Dialer{
		HandshakeTimeout: 8 * time.Second,
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil && resp != nil && resp.StatusCode == http.StatusForbidden {
		if serverDate := resp.Header.Get("Date"); serverDate != "" {
			if srvTime, perr := http.ParseTime(serverDate); perr == nil {
				secGEC = generateSecMSGECv2(srvTime.UTC())
				wsURL = fmt.Sprintf("%s?TrustedClientToken=%s&Sec-MS-GEC=%s&Sec-MS-GEC-Version=%s&ConnectionId=%s",
					edgeWSSBase, edgeTrustedClientToken, secGEC, edgeSecMSGECVersion, connID)
				conn, resp, err = dialer.DialContext(ctx, wsURL, headers)
			}
		}
	}
	if err != nil {
		if resp != nil {
			return nil, 0, fmt.Errorf("连接语音合成服务失败 (HTTP %d): %w", resp.StatusCode, err)
		}
		return nil, 0, fmt.Errorf("连接语音合成服务失败: %w", err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(deadline)
		_ = conn.SetWriteDeadline(deadline)
	}

	ts := time.Now().UTC().Format("Mon Jan 02 2006 15:04:05 GMT+0000 (Coordinated Universal Time)")
	configMsg := fmt.Sprintf("X-Timestamp:%s\r\nContent-Type:application/json; charset=utf-8\r\nPath:speech.config\r\n\r\n"+
		`{"context":{"synthesis":{"audio":{"metadataoptions":{"sentenceBoundaryEnabled":"false","wordBoundaryEnabled":"false"},"outputFormat":"%s"}}}}`,
		ts, edgeOutputFormat)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(configMsg)); err != nil {
		return nil, 0, fmt.Errorf("发送语音配置失败: %w", err)
	}

	reqID := randomHex16()
	ssml := fmt.Sprintf(
		"<speak version='1.0' xmlns='http://www.w3.org/2001/10/synthesis' xml:lang='zh-CN'><voice name='%s'><prosody pitch='+0Hz' rate='+0%%' volume='+0%%'>%s</prosody></voice></speak>",
		voice, escapeXMLText(text),
	)
	ssmlMsg := fmt.Sprintf("X-RequestId:%s\r\nContent-Type:application/ssml+xml\r\nX-Timestamp:%sZ\r\nPath:ssml\r\n\r\n%s",
		reqID, ts, ssml)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(ssmlMsg)); err != nil {
		return nil, 0, fmt.Errorf("发送语音文本失败: %w", err)
	}

	var audioBuf bytes.Buffer
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return nil, 0, fmt.Errorf("接收合成音频失败: %w", err)
		}
		if msgType == websocket.TextMessage {
			if strings.Contains(string(data), "Path:turn.end") {
				break
			}
			continue
		}
		if msgType == websocket.BinaryMessage && len(data) >= 2 {
			headerLen := int(binary.BigEndian.Uint16(data[:2]))
			if 2+headerLen <= len(data) {
				hdr := string(data[2 : 2+headerLen])
				if strings.Contains(hdr, "Path:audio") {
					audioBuf.Write(data[2+headerLen:])
				}
			}
		}
	}

	out := audioBuf.Bytes()
	if len(out) == 0 {
		return nil, 0, fmt.Errorf("语音合成返回空音频")
	}
	dur := float64(len(out)) / edgeMP3BytesPerSec
	if dur < 1.0 {
		dur = 1.0
	}
	return out, dur, nil
}

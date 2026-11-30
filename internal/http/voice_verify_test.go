package http

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"finnri/internal/ai"
	"finnri/internal/config"
	"finnri/internal/database"
	"finnri/internal/models"
)

type testClip struct {
	declared   float64 // what the `mvhd` label says
	plays      float64 // how long the listed audio really is
	rate       int     // default 8000
	aot        int     // default 2, AAC-LC
	frameBytes int     // default 130, about 8 kbps
	traks      int     // default 1
	handler    string  // default soun
	fragmented bool
	extraBytes int // bytes the sample table doesn't account for
}

func testBox(kind string, bodies ...[]byte) []byte {
	out := make([]byte, 8)
	copy(out[4:], kind)
	for _, body := range bodies {
		out = append(out, body...)
	}
	binary.BigEndian.PutUint32(out, uint32(len(out)))
	return out
}

func be32(values ...int) []byte {
	out := make([]byte, 4*len(values))
	for i, value := range values {
		binary.BigEndian.PutUint32(out[4*i:], uint32(value))
	}
	return out
}

// bytes lays the file out as a phone does: ftyp, mdat, then moov.
func (c testClip) bytes() []byte {
	if c.rate == 0 {
		c.rate = 8000
	}
	if c.aot == 0 {
		c.aot = 2
	}
	if c.frameBytes == 0 {
		c.frameBytes = 130
	}
	if c.traks == 0 {
		c.traks = 1
	}
	if c.handler == "" {
		c.handler = "soun"
	}
	frames := int(math.Round(c.plays * float64(c.rate) / 1024))
	index := map[int]int{44100: 4, 22050: 7, 8000: 11}[c.rate]
	config := uint16(c.aot<<11 | index<<7 | 1<<3)
	esds := []byte{0, 0, 0, 0,
		0x03, 0x19, 0, 0, 0,
		0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x05, 0x02, byte(config >> 8), byte(config),
		0x06, 0x01, 0x02}
	entry := testBox("mp4a", make([]byte, 28), testBox("esds", esds))
	stbl := testBox("stbl", testBox("stsd", be32(0, 1), entry), testBox("stsz", be32(0, c.frameBytes, frames)))
	hdlr := testBox("hdlr", be32(0, 0), []byte(c.handler), make([]byte, 13))
	trak := testBox("trak", testBox("mdia", hdlr, testBox("minf", stbl)))

	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000)
	binary.BigEndian.PutUint32(mvhd[16:20], uint32(c.declared*1000))
	moov := [][]byte{testBox("mvhd", mvhd)}
	for range c.traks {
		moov = append(moov, trak)
	}
	file := testBox("ftyp", []byte("M4A \x00\x00\x00\x00"))
	file = append(file, testBox("mdat", make([]byte, frames*c.frameBytes+c.extraBytes))...)
	file = append(file, testBox("moov", moov...)...)
	if c.fragmented {
		file = append(file, testBox("moof", make([]byte, 64))...)
	}
	return file
}

// Real files from two encoders at every quality a Finnri recorder has used:
// the app on staging, the widget, and the app on Google Play. Each is 3 s.
func TestRealEncodersFilesAreVerified(t *testing.T) {
	names, err := filepath.Glob("testdata/voice/*.m4a")
	if err != nil || len(names) != 4 {
		t.Fatalf("fixtures = %v, %v", names, err)
	}
	for _, name := range names {
		t.Run(filepath.Base(name), func(t *testing.T) {
			audio, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			seconds, problem := mp4AudioSeconds(audio)
			if problem != "" || seconds < 2.9 || seconds > 3.3 {
				t.Fatalf("seconds=%v problem=%q", seconds, problem)
			}
			if action, tooLong := classifyVoiceParseAction(audio); tooLong || action != ai.ActionTransactionParseVoiceShort {
				t.Fatalf("got (%q, %v)", action, tooLong)
			}
		})
	}
}

// SEC-15: the `mvhd` label is the sender's to write.
func TestVoiceLengthIsNotTakenOnTheLabelAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		clip    testClip
		action  ai.ActionCode
		tooLong bool
	}{
		{"five minutes labelled twenty seconds", testClip{declared: 20, plays: 300}, "", true},
		{"ninety seconds labelled twenty", testClip{declared: 20, plays: 90}, ai.ActionTransactionParseVoiceMedium, false},
		{"honest short clip", testClip{declared: 20, plays: 20.1}, ai.ActionTransactionParseVoiceShort, false},
		// An encoder's first frames make the list a little longer than the label.
		{"just under the line stays short", testClip{declared: 29.9, plays: 30.2}, ai.ActionTransactionParseVoiceShort, false},
		{"just under two minutes is still read", testClip{declared: 119.8, plays: 120.2}, ai.ActionTransactionParseVoiceMedium, false},
		// A label longer than the list is believed: it never costs less.
		{"label longer than the audio", testClip{declared: 60, plays: 20}, ai.ActionTransactionParseVoiceMedium, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action, tooLong := classifyVoiceParseAction(tc.clip.bytes())
			if action != tc.action || tooLong != tc.tooLong {
				t.Fatalf("got (%q, %v), want (%q, %v)", action, tooLong, tc.action, tc.tooLong)
			}
		})
	}
}

func TestVoiceFilesWhoseLengthCannotBeVerified(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
		audio         []byte
	}{
		{"not MPEG-4, such as an MP3", "not_mp4", append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), make([]byte, 4096)...)},
		{"audio in fragments", "fragmented", testClip{declared: 20, plays: 20, fragmented: true}.bytes()},
		{"two audio tracks", "tracks", testClip{declared: 20, plays: 20, traks: 2}.bytes()},
		{"a track that isn't sound", "not_audio", testClip{declared: 20, plays: 20, handler: "vide"}.bytes()},
		{"another codec", "codec", testClip{declared: 20, plays: 20, aot: 42}.bytes()},
		{"nothing listed", "no_samples", testClip{declared: 20, plays: 0}.bytes()},
		{"audio the list leaves out", "unlisted_bytes", testClip{declared: 20, plays: 20, extraBytes: 300 * 1024}.bytes()},
		{"label only", "tracks", mp4WithDuration(20, 4096)},
		{"nothing at all", "not_mp4", nil},
		{"cut off", "not_mp4", testClip{declared: 20, plays: 20}.bytes()[:900]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, problem := mp4AudioSeconds(tc.audio); problem != tc.problem {
				t.Fatalf("problem = %q, want %q", problem, tc.problem)
			}
		})
	}
}

// Damaged or hostile files must be refused or read, never crash the server.
func TestVoiceParserSurvivesDamagedFiles(t *testing.T) {
	real, err := os.ReadFile("testdata/voice/app_22050_mono_32k.m4a")
	if err != nil {
		t.Fatal(err)
	}
	for length := 0; length < len(real); length += 7 {
		mp4AudioSeconds(real[:length])
	}
	// Every byte of the tables, set to values that make sizes and counts lie.
	start := len(real) - 3000
	for offset := max(start, 0); offset < len(real); offset++ {
		for _, value := range []byte{0x00, 0x01, 0x7f, 0xff} {
			damaged := append([]byte(nil), real...)
			damaged[offset] = value
			mp4AudioSeconds(damaged)
			classifyVoiceParseAction(damaged)
		}
	}
}

// heardParser counts what reaches speech-to-text, which is what costs money.
type heardParser struct {
	fixtureParser
	heard *int
}

func (p heardParser) Transcribe(context.Context, string, []byte, string) (string, error) {
	*p.heard++
	// Stops the request here: nothing after speech-to-text is under test.
	return "", errors.New("stop here")
}

func postVoice(t *testing.T, requireVerified bool, audio []byte) (status int, body string, heard, charged int, logged string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server := &Server{
		cfg:    &config.Config{ReqTimeoutSec: 2, TZDefault: "Asia/Kolkata", MaxUploadMB: 15, AIVoiceRequireVerified: requireVerified},
		parser: heardParser{heard: &heard},
	}
	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	part, _ := writer.CreateFormFile("audio", "recording.m4a")
	_, _ = part.Write(audio)
	_ = writer.Close()
	request := httptest.NewRequest("POST", "/v1/parse", &form)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	ctx.Request = request
	user := attachParseCreditUser(t, ctx)

	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	server.handleParse(ctx)

	var events int64
	if err := database.DB.Model(&models.AIUsageEvent{}).Where("user_id = ?", user.ID).Count(&events).Error; err != nil {
		t.Fatal(err)
	}
	return response.Code, response.Body.String(), heard, int(events), logs.String()
}

func TestVoiceParseWithUnverifiableAudio(t *testing.T) {
	mp3 := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x00"), make([]byte, 300*1024)...)
	t.Run("by default it is read as before, and logged", func(t *testing.T) {
		status, body, heard, _, logged := postVoice(t, false, mp3)
		if heard != 1 || status != 502 {
			t.Fatalf("status=%d heard=%d body=%s", status, heard, body)
		}
		if !strings.Contains(logged, "voice_unverified reason=not_mp4") {
			t.Fatalf("log = %q", logged)
		}
	})
	t.Run("required, it is refused before anything is charged or sent", func(t *testing.T) {
		status, body, heard, charged, logged := postVoice(t, true, mp3)
		if status != 415 || !strings.Contains(body, `"unsupported_audio"`) || !strings.Contains(body, `"message"`) {
			t.Fatalf("status=%d body=%s", status, body)
		}
		if heard != 0 || charged != 0 {
			t.Fatalf("heard=%d charged=%d", heard, charged)
		}
		if !strings.Contains(logged, "voice_unverified reason=not_mp4") {
			t.Fatalf("log = %q", logged)
		}
	})
}

func TestVoiceParseReadsAFinnriRecordingEitherWay(t *testing.T) {
	audio, err := os.ReadFile("testdata/voice/widget_44100_mono_96k.m4a")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []bool{false, true} {
		t.Run(fmt.Sprintf("required=%v", required), func(t *testing.T) {
			status, body, heard, _, logged := postVoice(t, required, audio)
			if heard != 1 || status != 502 {
				t.Fatalf("status=%d heard=%d body=%s", status, heard, body)
			}
			if strings.Contains(logged, "voice_unverified") || strings.Contains(logged, "voice_length_corrected") {
				t.Fatalf("log = %q", logged)
			}
		})
	}
}

func TestVoiceParseWithAFalseLabel(t *testing.T) {
	t.Run("too long is refused, whatever the setting", func(t *testing.T) {
		status, body, heard, charged, logged := postVoice(t, false, testClip{declared: 20, plays: 300}.bytes())
		if status != 413 || !strings.Contains(body, "audio_too_long_for_ai") || heard != 0 || charged != 0 {
			t.Fatalf("status=%d heard=%d charged=%d body=%s", status, heard, charged, body)
		}
		if !strings.Contains(logged, "voice_length_corrected labelled=20.0 listed=300.0") {
			t.Fatalf("log = %q", logged)
		}
	})
}

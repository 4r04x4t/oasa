package transcribe

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseWhisperJSON(t *testing.T) {
	lines, err := parseWhisperJSON([]byte(`{"transcription":[
		{"offsets":{"from":0,"to":2500},"text":"  Jó   reggelt "},
		{"offsets":{"from":2500,"to":4000},"text":"   "},
		{"offsets":{"from":4000,"to":6100},"text":"Hírek\nkövetkeznek"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0].Text != "Jó reggelt" || lines[1].Text != "Hírek következnek" ||
		lines[1].Start != 4*time.Second || lines[1].End != 6100*time.Millisecond {
		t.Fatalf("lines=%+v", lines)
	}
	if _, err := parseWhisperJSON([]byte(`{"transcription":[{"offsets":{"from":5000,"to":1000},"text":"x"}]}`)); err == nil {
		t.Fatal("reversed timestamps accepted")
	}
	if _, err := parseWhisperJSON([]byte(`not json`)); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestCleanLinesTruncatesAndClamps(t *testing.T) {
	long := strings.Repeat("é", 3000)
	lines := Clamp([]Line{{Start: 9 * time.Second, End: 12 * time.Second, Text: long}}, 10*time.Second)
	if len(lines) != 1 || len(lines[0].Text) > maxLineBytes || !strings.HasPrefix(long, lines[0].Text) ||
		lines[0].Start != 9*time.Second || lines[0].End != 10*time.Second {
		t.Fatalf("lines=%d %v %v", len(lines[0].Text), lines[0].Start, lines[0].End)
	}
	if Clamp([]Line{{Start: -time.Second, End: 0, Text: "x"}}, time.Minute) != nil {
		t.Fatal("negative timestamp accepted")
	}
}

func TestValidLanguage(t *testing.T) {
	for _, ok := range []string{"auto", "hu", "en", "yue"} {
		if !ValidLanguage(ok) {
			t.Errorf("%s rejected", ok)
		}
	}
	for _, bad := range []string{"", "HU", "hungarian", "h", "-l", "hu;rm"} {
		if ValidLanguage(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A stand-in for whisper-cli that checks its arguments and writes the JSON
// output file the real executable produces with -oj -of PREFIX.
const fakeWhisper = `#!/bin/sh
model= audio= lang= prefix= json=0
while [ $# -gt 0 ]; do
  case "$1" in
    -m) model=$2; shift 2;;
    -f) audio=$2; shift 2;;
    -l) lang=$2; shift 2;;
    -of) prefix=$2; shift 2;;
    -oj) json=1; shift;;
    -np) shift;;
    -t) shift 2;;
    *) echo "unexpected argument $1" >&2; exit 2;;
  esac
done
[ "$json" = 1 ] && [ -s "$model" ] && [ -f "$audio" ] || { echo "bad invocation" >&2; exit 3; }
[ "$lang" = fail ] && { echo "model error" >&2; exit 4; }
printf '{"transcription":[{"offsets":{"from":0,"to":1500},"text":" lang=%s"}]}' "$lang" > "$prefix.json"
`

func TestWhisperCPPRunsLocalExecutable(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "whisper-cli")
	model := filepath.Join(dir, "model.bin")
	audio := filepath.Join(dir, "audio.wav")
	for path, content := range map[string]string{binary: fakeWhisper, model: "model", audio: "audio"} {
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := NewWhisperCPP(binary, filepath.Join(dir, "missing.bin"), 0); err == nil {
		t.Fatal("missing model accepted")
	}
	engine, err := NewWhisperCPP(binary, model, 4)
	if err != nil {
		t.Fatal(err)
	}
	if engine.External() || engine.AudioFormat() != "wav" {
		t.Fatal("local engine misreports itself")
	}
	lines, err := engine.Transcribe(context.Background(), audio, "hu")
	if err != nil || len(lines) != 1 || lines[0].Text != "lang=hu" || lines[0].End != 1500*time.Millisecond {
		t.Fatalf("lines=%+v err=%v", lines, err)
	}
	if _, err := engine.Transcribe(context.Background(), audio, "-x"); err == nil {
		t.Fatal("option-like language accepted")
	}
	if _, err := engine.Transcribe(context.Background(), audio, "fail"); err == nil {
		t.Fatal("failed run reported as success")
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".whisper-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestOpenAICompatibleRequestAndParsing(t *testing.T) {
	var gotAuth, gotModel, gotLanguage, gotFormat string
	var gotAudio []byte
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://elsewhere.invalid/", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/reject" {
			http.Error(w, "quota", http.StatusTooManyRequests)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
		}
		gotModel, gotLanguage, gotFormat = r.FormValue("model"), r.FormValue("language"), r.FormValue("response_format")
		file, _, err := r.FormFile("file")
		if err == nil {
			gotAudio, _ = io.ReadAll(file)
		}
		_, _ = w.Write([]byte(`{"text":"a b","segments":[{"start":0.5,"end":2.25,"text":" Első "},{"start":2.25,"end":3,"text":"második"}]}`))
	}))
	defer server.Close()
	audio := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(audio, []byte("synthetic audio"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://example.test/v1/audio/transcriptions", "https://user:pw@example.test/x", "https://example.test/x?key=1"} {
		if _, err := NewOpenAICompatible(bad, "test-key-123", "model"); err == nil {
			t.Errorf("accepted endpoint %s", bad)
		}
	}
	engine, err := NewOpenAICompatible(server.URL+"/v1/audio/transcriptions", "test-key-123", "whisper-test")
	if err != nil {
		t.Fatal(err)
	}
	// Trust the test server's certificate while keeping the redirect policy.
	client := server.Client()
	client.CheckRedirect = engine.Client.CheckRedirect
	engine.Client = client
	if !engine.External() || engine.AudioFormat() != "mp3" {
		t.Fatal("cloud engine misreports itself")
	}
	lines, err := engine.Transcribe(context.Background(), audio, "hu")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer test-key-123" || gotModel != "whisper-test" || gotLanguage != "hu" || gotFormat != "verbose_json" ||
		string(gotAudio) != "synthetic audio" {
		t.Fatalf("request auth=%q model=%q lang=%q format=%q audio=%q", gotAuth, gotModel, gotLanguage, gotFormat, gotAudio)
	}
	if len(lines) != 2 || lines[0].Text != "Első" || lines[0].Start != 500*time.Millisecond || lines[1].End != 3*time.Second {
		t.Fatalf("lines=%+v", lines)
	}
	if _, err := engine.Transcribe(context.Background(), audio, "auto"); err != nil || gotLanguage != "" {
		t.Fatalf("auto language sent %q: %v", gotLanguage, err)
	}
	for _, path := range []string{"/redirect", "/reject"} {
		other := *engine
		other.Endpoint = server.URL + path
		_, err := other.Transcribe(context.Background(), audio, "hu")
		if err == nil || strings.Contains(err.Error(), "test-key-123") || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

func TestParseOpenAIWithoutSegments(t *testing.T) {
	lines, err := parseOpenAIJSON([]byte(`{"text":"egész szöveg","duration":12.5}`))
	if err != nil || len(lines) != 1 || lines[0].End != 12500*time.Millisecond {
		t.Fatalf("lines=%+v err=%v", lines, err)
	}
	if _, err := parseOpenAIJSON([]byte(`{"segments":[{"start":-1,"end":2,"text":"x"}]}`)); err == nil {
		t.Fatal("negative timestamp accepted")
	}
}

func TestSubtitleFormats(t *testing.T) {
	origin := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	lines := []TimedLine{
		{Start: origin.Add(1500 * time.Millisecond), End: origin.Add(3 * time.Second), Text: "Első --> második"},
		{Start: origin.Add(time.Hour + 2*time.Second), End: origin.Add(time.Hour + 4*time.Second), Text: "Harmadik"},
	}
	srt := SRT(lines, origin)
	if !strings.HasPrefix(srt, "1\n00:00:01,500 --> 00:00:03,000\nElső → második\n\n2\n01:00:02,000 --> 01:00:04,000\n") {
		t.Fatalf("srt=%q", srt)
	}
	vtt := VTT(lines, origin)
	if !strings.HasPrefix(vtt, "WEBVTT\n\n00:00:01.500 --> 00:00:03.000\n") {
		t.Fatalf("vtt=%q", vtt)
	}
	if text := Text(lines); !strings.HasPrefix(text, "[2026-01-01 12:00:01 UTC] Első --> második\n") {
		t.Fatalf("text=%q", text)
	}
}

package transcribe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testAccount = "0123456789abcdef0123456789abcdef"

// fakeWorkersAI is a stand-in for the Cloudflare REST API. No test ever
// calls the real service.
func fakeWorkersAI(t *testing.T, handle func(w http.ResponseWriter, body map[string]any)) (*WorkersAI, *int) {
	t.Helper()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != "/client/v4/accounts/"+testAccount+"/ai/run/@cf/openai/whisper-large-v3-turbo" ||
			r.Header.Get("Authorization") != "Bearer test-token-0123456789abcdef" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		var body map[string]any
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("body: %v", err)
		}
		handle(w, body)
	}))
	t.Cleanup(server.Close)
	engine, err := NewWorkersAI(strings.ToUpper(testAccount), "test-token-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	engine.BaseURL = server.URL + "/client/v4"
	return engine, &calls
}

func TestWorkersAIEngine(t *testing.T) {
	audio := filepath.Join(t.TempDir(), "a.mp3")
	if err := os.WriteFile(audio, []byte("fake mp3 bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	engine, calls := fakeWorkersAI(t, func(w http.ResponseWriter, body map[string]any) {
		decoded, _ := base64.StdEncoding.DecodeString(body["audio"].(string))
		if string(decoded) != "fake mp3 bytes" || body["language"] != "hu" || body["task"] != "transcribe" {
			t.Errorf("body=%v", body)
		}
		_, _ = w.Write([]byte(`{"success":true,"errors":[],"result":{"text":"Jó reggelt. Hírek.","segments":[
			{"start":0,"end":1.5,"text":" Jó reggelt.","avg_logprob":-0.105},
			{"start":1.5,"end":3.25,"text":" Hírek."}],"transcription_info":{"duration":3.3}}}`))
	})
	if engine.Name() != "workers-ai" || !engine.External() || engine.AudioFormat() != "mp3" || engine.ModelName() != WorkersAIModel ||
		engine.Account != testAccount {
		t.Fatal("engine identity")
	}
	lines, err := engine.Transcribe(context.Background(), audio, "hu")
	if err != nil || *calls != 1 {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0].Text != "Jó reggelt." || lines[1].End != 3250*time.Millisecond ||
		math.Abs(lines[0].Confidence-math.Exp(-0.105)) > 1e-9 || lines[1].Confidence != 0 {
		t.Fatalf("lines=%+v", lines)
	}
	// "auto" sends no language.
	engine2, _ := fakeWorkersAI(t, func(w http.ResponseWriter, body map[string]any) {
		if _, ok := body["language"]; ok {
			t.Error("language sent for auto")
		}
		_, _ = w.Write([]byte(`{"success":true,"result":{"text":"Szia","transcription_info":{"duration":2}}}`))
	})
	if lines, err := engine2.Transcribe(context.Background(), audio, "auto"); err != nil || len(lines) != 1 || lines[0].End != 2*time.Second {
		t.Fatalf("auto: %+v %v", lines, err)
	}
}

func TestWorkersAIErrors(t *testing.T) {
	audio := filepath.Join(t.TempDir(), "a.mp3")
	if err := os.WriteFile(audio, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		status     int
		retryAfter string
		body       string
		check      func(error) bool
	}{
		"429": {429, "30", `{"success":false,"errors":[{"code":10000,"message":"rate limited"}]}`, func(err error) bool {
			var busy *RetryLaterError
			return errors.As(err, &busy) && busy.After == 30*time.Second
		}},
		"capacity": {500, "", `{"success":false,"errors":[{"code":3040,"message":"Capacity temporarily exceeded"}]}`, func(err error) bool {
			var busy *RetryLaterError
			return errors.As(err, &busy) && busy.After == 10*time.Minute
		}},
		"free allocation": {429, "", `{"success":false,"errors":[{"code":4006,"message":"daily free allocation used up"}]}`, func(err error) bool {
			return errors.Is(err, ErrDailyAllocation)
		}},
		"published allocation code": {429, "", `{"success":false,"errors":[{"code":3036,"message":"You have used up your daily free allocation of 10,000 neurons"}]}`, func(err error) bool {
			return errors.Is(err, ErrDailyAllocation)
		}},
		"model not allowed": {403, "", `{"success":false,"errors":[{"code":3041,"message":"Account not allowed for private model"}]}`, func(err error) bool {
			var busy *RetryLaterError
			return err != nil && !errors.As(err, &busy) && strings.Contains(err.Error(), "may not use")
		}},
		"token": {403, "", `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "Workers AI permission") && !strings.Contains(err.Error(), "test-token")
		}},
		"invalid": {200, "", `{"success":true}`, func(err error) bool { return err != nil }},
	} {
		engine, _ := fakeWorkersAI(t, func(w http.ResponseWriter, _ map[string]any) {
			if test.retryAfter != "" {
				w.Header().Set("Retry-After", test.retryAfter)
			}
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.body))
		})
		if _, err := engine.Transcribe(context.Background(), audio, "en"); !test.check(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, bad := range [][2]string{{"", "test-token-0123456789abcdef"}, {"xyz", "test-token-0123456789abcdef"},
		{testAccount, "short"}, {testAccount, "token with spaces 0123456789"}} {
		if _, err := NewWorkersAI(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// Redirects are refused, so audio and the token never go elsewhere.
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("redirect followed") }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	engine, _ := NewWorkersAI(testAccount, "test-token-0123456789abcdef")
	engine.BaseURL = redirect.URL
	if _, err := engine.Transcribe(context.Background(), audio, "en"); err == nil {
		t.Fatal("redirect accepted")
	}
}

func TestNeuronEstimate(t *testing.T) {
	if NeuronsFor(10*time.Minute) != 466.3 || NeuronsFor(0) != 0 || NeuronsFor(time.Second) != 0.78 {
		t.Fatalf("%v %v", NeuronsFor(10*time.Minute), NeuronsFor(time.Second))
	}
	// The default budget of 9,500 Neurons is about 203 audio minutes.
	if minutes := 9500 / WorkersAINeuronsPerMinute; minutes < 200 || minutes > 210 {
		t.Fatal(minutes)
	}
}

type namedEngine struct{ name string }

func (n namedEngine) Name() string        { return n.name }
func (n namedEngine) External() bool      { return n.name != "local" }
func (n namedEngine) AudioFormat() string { return "wav" }
func (n namedEngine) Transcribe(context.Context, string, string) ([]Line, error) {
	return nil, nil
}

func TestEngineOrderAndFallback(t *testing.T) {
	order, err := ParseEngineOrder("")
	if err != nil || strings.Join(order, ",") != "local,workers-ai" {
		t.Fatalf("default order %v %v", order, err)
	}
	if order, err := ParseEngineOrder(" Workers-AI , whisper-local,openai-api"); err != nil || strings.Join(order, ",") != "workers-ai,local,cloud" {
		t.Fatalf("order %v %v", order, err)
	}
	for _, bad := range []string{"whisper", "workers-ai,workers-ai", "local,"} {
		if _, err := ParseEngineOrder(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	all := map[string]Engine{"local": namedEngine{"local"}, "workers-ai": namedEngine{"workers-ai"}, "cloud": namedEngine{"cloud"}}
	budget := map[string]bool{"workers-ai": true}
	left := func(key string) bool { return key != "workers-ai" || budget["workers-ai"] }
	cases := []struct {
		order    string
		engines  []string
		paid     bool
		budgetOK bool
		want     string
		wait     bool
	}{
		{"whisper-local,workers-ai", []string{"local", "workers-ai"}, false, true, "local", false},
		{"whisper-local,workers-ai", []string{"workers-ai"}, false, true, "workers-ai", false},
		{"whisper-local,workers-ai", []string{"workers-ai"}, false, false, "", true},
		// The paid API is never auto-selected, even when it is the only
		// configured engine or listed first, unless explicitly allowed.
		{"openai-api,whisper-local", []string{"cloud", "local"}, false, true, "local", false},
		{"openai-api", []string{"cloud"}, false, true, "", false},
		{"whisper-local,workers-ai", []string{"cloud"}, true, true, "", false},
		{"workers-ai,openai-api", []string{"workers-ai", "cloud"}, true, false, "cloud", false},
	}
	for i, c := range cases {
		order, _ := ParseEngineOrder(c.order)
		engines := map[string]Engine{}
		for _, key := range c.engines {
			engines[key] = all[key]
		}
		budget["workers-ai"] = c.budgetOK
		got := Select(order, engines, c.paid, left)
		if got.Engine != c.want || got.WaitBudget != c.wait {
			t.Errorf("case %d: %+v", i, got)
		}
	}
	if EngineName("cloud") != "openai-api" || EngineName("local") != "whisper-local" {
		t.Fatal("names")
	}
}

func TestSpeechScoreAndRanges(t *testing.T) {
	if SpeechScore(0, 0, 0) != 0 || SpeechScore(0.3, 12, 0.6) != 1 {
		t.Fatal("score bounds")
	}
	if music, talk := SpeechScore(0, 3.5, 0.2), SpeechScore(0.2, 6, 0.5); music >= 0.5 || talk < 0.5 {
		t.Fatalf("music=%v talk=%v", music, talk)
	}
	s := time.Second
	windows := []SpeechWindow{
		{Start: 0, End: 10 * s, Score: 0.9},
		{Start: 10 * s, End: 20 * s, Score: 0.2},
		{Start: 20 * s, End: 30 * s, Score: 0.8},
		{Start: 30 * s, End: 40 * s, Silent: true},
		{Start: 40 * s, End: 50 * s, Score: 0.1},
		{Start: 50 * s, End: 60 * s, Score: 0.6},
		{Start: 60 * s, End: 62 * s, Score: 0.7},
	}
	got := SpeechRanges(windows, 0.5, 10*s, 2*s, 15*s)
	want := []Range{{0, 32 * s}, {48 * s, 62 * s}}
	if len(got) != 1 || got[0] != want[0] {
		// The last range (14 s with padding) is shorter than 15 s.
		t.Fatalf("ranges=%v", got)
	}
	if got := SpeechRanges(windows, 0.5, 0, 0, 5*s); len(got) != 3 || got[2] != (Range{50 * s, 62 * s}) {
		t.Fatalf("unjoined=%v", got)
	}
}

func TestParseSpeechStats(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 313; i++ { // 10 s of 32 ms frames
		at := float64(i) * 0.032
		level := -20.0
		if int(at*10)%15 > 11 {
			level = -70 // pauses
		} else if i%3 == 0 {
			level = -34
		}
		b.WriteString("frame:" + strconv.Itoa(i) + " pts:" + strconv.Itoa(i*512) + " pts_time:" + strconv.FormatFloat(at, 'f', -1, 64) + "\n")
		b.WriteString("lavfi.aspectralstats.1.flatness=0.5\n")
		b.WriteString("lavfi.astats.1.RMS_level=" + strconv.FormatFloat(level, 'f', -1, 64) + "\n")
		if i%47 == 38 { // silencedetect reports each pause, repeated on reframed frames
			start := strconv.FormatFloat(at, 'f', 3, 64)
			b.WriteString("lavfi.silence_start=" + start + "\nlavfi.silence_start=" + start + "\n")
		}
		if i%47 == 46 {
			b.WriteString("lavfi.silence_end=" + strconv.FormatFloat(at, 'f', 3, 64) + "\n")
		}
	}
	windows, err := ParseSpeechStats(strings.NewReader(b.String()), SpeechOptions{})
	if err != nil || len(windows) != 1 || windows[0].Silent || windows[0].Pauses < 0.1 || windows[0].Flatness != 0.5 || windows[0].Score < 0.5 {
		t.Fatalf("windows=%+v err=%v", windows, err)
	}
	silent, _ := ParseSpeechStats(strings.NewReader("frame:0 pts:0 pts_time:0\nlavfi.astats.1.RMS_level=-inf\n"), SpeechOptions{})
	if len(silent) != 1 || !silent[0].Silent {
		t.Fatalf("silent=%+v", silent)
	}
}

// Generated fixtures: a steady tone (music-like) and noise bursts shaped
// like syllables with pauses (speech-like).
func TestSpeechDetectionOnGeneratedAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	fixtures := map[string][]string{
		"tone.wav":   {"-f", "lavfi", "-i", "sine=frequency=440:duration=20:sample_rate=16000"},
		"speech.wav": {"-f", "lavfi", "-i", "anoisesrc=color=pink:duration=20:sample_rate=16000:amplitude=0.5", "-af", "volume='if(lt(mod(t,1.5),1.1),0.6+0.4*sin(2*PI*4*t),0)':eval=frame"},
		"quiet.wav":  {"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono", "-t", "12"},
	}
	for name, args := range fixtures {
		args = append(append([]string{"-nostdin", "-v", "error", "-y"}, args...), filepath.Join(dir, name))
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
	}
	analyze := func(name string) []SpeechWindow {
		windows, err := AnalyzeSpeech(context.Background(), "ffmpeg", filepath.Join(dir, name), SpeechOptions{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return windows
	}
	tone, speech, quiet := analyze("tone.wav"), analyze("speech.wav"), analyze("quiet.wav")
	if len(tone) != 2 || len(speech) != 2 {
		t.Fatalf("windows tone=%d speech=%d", len(tone), len(speech))
	}
	for i := range tone {
		if tone[i].Score >= 0.3 || speech[i].Score < 0.5 {
			t.Errorf("window %d: tone %+v speech %+v", i, tone[i], speech[i])
		}
	}
	for _, w := range quiet {
		if !w.Silent || w.Score != 0 {
			t.Errorf("silence scored %+v", w)
		}
	}
	if got := SpeechRanges(speech, 0.5, 10*time.Second, 2*time.Second, 15*time.Second); len(got) != 1 || got[0].End < 19*time.Second {
		t.Fatalf("speech ranges %v", got)
	}
	if got := SpeechRanges(tone, 0.5, 10*time.Second, 2*time.Second, 15*time.Second); len(got) != 0 {
		t.Fatalf("tone ranges %v", got)
	}
}

func TestSubtitleAndJSONOutputs(t *testing.T) {
	origin := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	lines := []TimedLine{
		{Start: origin.Add(time.Hour + 2*time.Second + 5*time.Millisecond), End: origin.Add(time.Hour + 4*time.Second), Text: "A --> B", Confidence: 0.91234},
		{Start: origin.Add(25*time.Hour + 500*time.Millisecond), End: origin.Add(25*time.Hour + 2*time.Second), Text: "Másnap"},
	}
	srt := SRT(lines, origin)
	if srt != "1\n01:00:02,005 --> 01:00:04,000\nA → B\n\n2\n25:00:00,500 --> 25:00:02,000\nMásnap\n\n" {
		t.Fatalf("srt=%q", srt)
	}
	vtt := VTT(lines, origin)
	if vtt != "WEBVTT\n\n01:00:02.005 --> 01:00:04.000\nA → B\n\n25:00:00.500 --> 25:00:02.000\nMásnap\n\n" {
		t.Fatalf("vtt=%q", vtt)
	}
	if PlainText(lines) != "A --> B\nMásnap\n" || !strings.HasPrefix(Text(lines), "[2026-03-01 01:00:02 UTC] A --> B\n") {
		t.Fatal("text outputs")
	}
	segments := JSONSegments(lines)
	data, _ := json.Marshal(segments)
	if string(data) != `[{"start":"2026-03-01T01:00:02.005Z","end":"2026-03-01T01:00:04Z","text":"A --\u003e B","confidence":0.912},`+
		`{"start":"2026-03-02T01:00:00.5Z","end":"2026-03-02T01:00:02Z","text":"Másnap","confidence":null}]` {
		t.Fatalf("json=%s", data)
	}
}

// A blank line inside a (translated) text would end the cue early.
func TestCueTextHasNoBlankLines(t *testing.T) {
	origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lines := []TimedLine{
		{Start: origin, End: origin.Add(2 * time.Second), Text: "Translation:\n\n  Hello \r\n\r\nworld"},
		{Start: origin.Add(2 * time.Second), End: origin.Add(3 * time.Second), Text: "Bye"},
	}
	if srt := SRT(lines, origin); srt != "1\n00:00:00,000 --> 00:00:02,000\nTranslation:\nHello\nworld\n\n2\n00:00:02,000 --> 00:00:03,000\nBye\n\n" {
		t.Fatalf("srt %q", srt)
	}
	if vtt := VTT(lines, origin); vtt != "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nTranslation:\nHello\nworld\n\n00:00:02.000 --> 00:00:03.000\nBye\n\n" {
		t.Fatalf("vtt %q", vtt)
	}
}

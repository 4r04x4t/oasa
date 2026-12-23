package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

type fakeEngine struct {
	mu       sync.Mutex
	name     string
	external bool
	calls    int
	failOn   int
	block    chan struct{}
	formats  []string
}

func (f *fakeEngine) Name() string   { return f.name }
func (f *fakeEngine) External() bool { return f.external }
func (f *fakeEngine) AudioFormat() string {
	if f.external {
		return "mp3"
	}
	return "wav"
}

func (f *fakeEngine) Transcribe(ctx context.Context, audio, language string) ([]transcribe.Line, error) {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.mu.Unlock()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries",
		"stream=codec_name,sample_rate,channels", "-of", "csv=p=0", audio).Output()
	if err != nil {
		return nil, fmt.Errorf("rendered audio unreadable: %v", err)
	}
	f.mu.Lock()
	f.formats = append(f.formats, strings.TrimSpace(string(out)))
	f.mu.Unlock()
	if f.block != nil {
		close(f.block)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if call == f.failOn {
		return nil, errors.New("engine failure")
	}
	return []transcribe.Line{{Start: 200 * time.Millisecond, End: 800 * time.Millisecond, Text: fmt.Sprintf("call %d %s", call, language)}}, nil
}

func transcriptServer(t *testing.T) (*Server, time.Time) {
	t.Helper()
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s not installed", binary)
		}
	}
	dir := t.TempDir()
	recordings := filepath.Join(dir, "recordings")
	if err := os.Mkdir(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	origin := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		path := filepath.Join(recordings, fmt.Sprintf("%d.mp3", i))
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
			"-ac", "2", "-c:a", "libmp3lame", path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		start := origin.Add(time.Duration(i) * 3 * time.Second)
		if _, err := db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
			VALUES(1,?,?,?,?,3,'completed','2026-01-01')`, filepath.Base(path), path, start.Format(time.RFC3339Nano),
			start.Add(3*time.Second).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, recordings, filepath.Join(dir, "exports"), false)
	s.FFmpeg, s.FFprobe = "ffmpeg", "ffprobe"
	s.transcriptChunk = 2 * time.Second
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s, origin
}

func call(s *Server, method, path, user, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: user})
	r.Header.Set("Origin", "http://example.test")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func transcriptRequest(origin time.Time, from, to time.Duration, language, engine string) string {
	return fmt.Sprintf(`{"station_id":1,"start_time":%q,"end_time":%q,"language":%q,"engine":%q}`,
		origin.Add(from).Format(time.RFC3339Nano), origin.Add(to).Format(time.RFC3339Nano), language, engine)
}

func jobStatus(t *testing.T, s *Server, id string) (string, int, string) {
	t.Helper()
	var status, message string
	var done int
	if err := s.DB.QueryRow("SELECT status,chunks_done,error FROM go_transcript_jobs WHERE id=?", id).Scan(&status, &done, &message); err != nil {
		t.Fatal(err)
	}
	return status, done, message
}

func TestTranscriptJobsChunkResumeDownloadDelete(t *testing.T) {
	s, origin := transcriptServer(t)
	local := &fakeEngine{name: "local", failOn: 2}
	s.Transcribers = map[string]transcribe.Engine{"local": local}
	valid := transcriptRequest(origin, 500*time.Millisecond, 5500*time.Millisecond, "hu", "local")
	if w := call(s, http.MethodPost, "/api/transcripts", "viewer", valid); w.Code != http.StatusForbidden {
		t.Fatalf("viewer create=%d", w.Code)
	}
	for name, body := range map[string]string{
		"gap":            transcriptRequest(origin, 0, 8*time.Second, "hu", "local"),
		"too long":       transcriptRequest(origin, 0, 4*time.Hour+time.Second, "hu", "local"),
		"language":       transcriptRequest(origin, 0, time.Second, "-x", "local"),
		"unconfigured":   transcriptRequest(origin, 0, time.Second, "hu", "cloud"),
		"reversed range": transcriptRequest(origin, 2*time.Second, time.Second, "hu", "local"),
	} {
		if w := call(s, http.MethodPost, "/api/transcripts", "admin", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	w := call(s, http.MethodPost, "/api/transcripts", "admin", valid)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if local.calls != 0 {
		t.Fatal("request transcribed synchronously")
	}
	ctx := context.Background()
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, done, _ := jobStatus(t, s, created.ID); status != "failed" || done != 1 {
		t.Fatalf("after failure: %s %d", status, done)
	}
	if w := call(s, http.MethodGet, "/api/transcripts/"+created.ID+"/download?format=txt", "viewer", ""); w.Code != http.StatusConflict {
		t.Fatalf("incomplete download=%d", w.Code)
	}
	if w := call(s, http.MethodPost, "/api/transcripts/"+created.ID+"/resume", "admin", "{}"); w.Code != http.StatusAccepted {
		t.Fatalf("resume=%d %s", w.Code, w.Body)
	}
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, done, _ := jobStatus(t, s, created.ID); status != "completed" || done != 3 {
		t.Fatalf("after resume: %s %d", status, done)
	}
	// The first chunk was not transcribed again after the failure.
	if local.calls != 4 {
		t.Fatalf("engine calls=%d", local.calls)
	}
	for _, format := range local.formats {
		if format != "pcm_s16le,16000,1" {
			t.Fatalf("local engine received %q", format)
		}
	}
	var detail struct {
		Lines []struct {
			StartTime string `json:"start_time"`
			Text      string `json:"text"`
		} `json:"lines"`
	}
	w = call(s, http.MethodGet, "/api/transcripts/"+created.ID, "viewer", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Lines) != 3 {
		t.Fatalf("detail=%s err=%v", w.Body, err)
	}
	first, _ := time.Parse(time.RFC3339Nano, detail.Lines[0].StartTime)
	last, _ := time.Parse(time.RFC3339Nano, detail.Lines[2].StartTime)
	if !first.Equal(origin.Add(700*time.Millisecond)) || !last.After(origin.Add(3800*time.Millisecond)) ||
		detail.Lines[0].Text != "call 1 hu" || detail.Lines[2].Text != "call 4 hu" {
		t.Fatalf("lines=%+v", detail.Lines)
	}
	for format, want := range map[string]string{"txt": "[2026-01-01 12:00:00 UTC] call 1 hu", "srt": "00:00:00,200 --> 00:00:00,800",
		"vtt": "WEBVTT"} {
		w := call(s, http.MethodGet, "/api/transcripts/"+created.ID+"/download?format="+format, "viewer", "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) ||
			!strings.Contains(w.Header().Get("Content-Disposition"), created.ID+"."+format) {
			t.Fatalf("%s: %d %q", format, w.Code, w.Body)
		}
	}
	if w := call(s, http.MethodDelete, "/api/transcripts/"+created.ID, "viewer", ""); w.Code != http.StatusForbidden {
		t.Fatalf("viewer delete=%d", w.Code)
	}
	if w := call(s, http.MethodDelete, "/api/transcripts/"+created.ID, "admin", ""); w.Code != http.StatusOK {
		t.Fatalf("delete=%d", w.Code)
	}
	var lines int
	if err := s.DB.QueryRow("SELECT count(*) FROM go_transcript_lines").Scan(&lines); err != nil || lines != 0 {
		t.Fatalf("lines after delete=%d err=%v", lines, err)
	}
	var segments int
	if err := s.DB.QueryRow("SELECT count(*) FROM segments").Scan(&segments); err != nil || segments != 2 {
		t.Fatal("deleting a transcript touched recordings")
	}
}

func TestExternalTranscriptIsNotResumedAutomatically(t *testing.T) {
	s, origin := transcriptServer(t)
	cloud := &fakeEngine{name: "cloud", external: true, block: make(chan struct{})}
	s.Transcribers = map[string]transcribe.Engine{"cloud": cloud, "local": &fakeEngine{name: "local"}}
	var list struct {
		Engines []struct {
			Name     string `json:"name"`
			External bool   `json:"external"`
		} `json:"engines"`
	}
	if err := json.Unmarshal(call(s, http.MethodGet, "/api/transcripts", "viewer", "").Body.Bytes(), &list); err != nil ||
		len(list.Engines) != 2 || list.Engines[0].Name != "local" || list.Engines[1].External != true {
		t.Fatalf("engines=%+v err=%v", list.Engines, err)
	}
	w := call(s, http.MethodPost, "/api/transcripts", "admin", transcriptRequest(origin, 0, 2*time.Second, "auto", "cloud"))
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.processTranscript(ctx) }()
	<-cloud.block
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if status, _, message := jobStatus(t, s, created.ID); status != "interrupted" || !strings.Contains(message, "provider") {
		t.Fatalf("after shutdown: %s %q", status, message)
	}
	if cloud.formats[0] != "mp3,16000,1" {
		t.Fatalf("cloud engine received %q", cloud.formats[0])
	}
	// A crash leaves jobs running; startup resumes only local ones.
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='running';
		INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-localjoblocaljoblocaljob',1,'2026-01-01T12:00:00Z','2026-01-01T12:00:01Z','auto','local','running',0,1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.resetInterruptedTranscripts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := jobStatus(t, s, created.ID); status != "interrupted" {
		t.Fatalf("external job after restart: %s", status)
	}
	if status, _, _ := jobStatus(t, s, "tr-localjoblocaljoblocaljob"); status != "pending" {
		t.Fatalf("local job after restart: %s", status)
	}
}

func TestTelegramTranscriptCommands(t *testing.T) {
	s, origin := transcriptServer(t)
	h := &TelegramCommands{}
	handle := func(command, argument string) string {
		t.Helper()
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		reply, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: command, Argument: argument})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	argument := "1 " + origin.Format(time.RFC3339) + " " + origin.Add(2*time.Second).Format(time.RFC3339)
	if reply := handle("transcribe", argument); !strings.Contains(reply, "not configured") {
		t.Fatalf("without engine: %q", reply)
	}
	// Only a cloud engine: the bot still refuses to send audio externally.
	h.Transcribers = map[string]transcribe.Engine{"cloud": &fakeEngine{name: "cloud", external: true}}
	if reply := handle("transcribe", argument); !strings.Contains(reply, "not configured") {
		t.Fatalf("cloud only: %q", reply)
	}
	h.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
	reply := handle("transcribe", argument)
	id := strings.TrimSpace(strings.TrimPrefix(strings.Split(reply, "\n")[0], "The transcript has been queued:"))
	if !transcriptID.MatchString(id) {
		t.Fatalf("reply=%q", reply)
	}
	if reply := handle("transcript", id); !strings.Contains(reply, "pending (0/1") {
		t.Fatalf("pending: %q", reply)
	}
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='completed';
		INSERT INTO go_transcript_lines VALUES(?,0,?,?,'Szia')`, id, float64(origin.Unix()), float64(origin.Unix()+1)); err != nil {
		t.Fatal(err)
	}
	if reply := handle("transcript", id); reply != "[2026-01-01 12:00:00 UTC] Szia\n" {
		t.Fatalf("completed: %q", reply)
	}
}

// The bot shows the error of a transcript in its language, also when the
// message holds the HTTP status and code of the provider.
func TestTranscriptErrorIsTranslatedByTheBot(t *testing.T) {
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,error,created_at,updated_at)
		VALUES('tr-AAAAAAAAAAAAAAAAAAAAAAAA',1,'2026-03-01T00:00:00Z','2026-03-01T00:10:00Z','hu','workers-ai','failed',1,
			'Workers AI refused the token (HTTP 401, code 10000); check that it has the Workers AI permission','x','x')`); err != nil {
		t.Fatal(err)
	}
	reply := dispatchTelegram(t, s.DB, &TelegramCommands{App: s, Language: "hu"}, "/transcript tr-AAAAAAAAAAAAAAAAAAAAAAAA")
	if !strings.Contains(reply, "A Workers AI visszautasította a tokent (HTTP 401, kód: 10000)") || strings.Contains(reply, "refused") {
		t.Errorf("reply: %q", reply)
	}
}

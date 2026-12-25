package server

import (
	"context"
	"database/sql"
	"io"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// getHook runs after once an object was downloaded.
type getHook struct {
	destination.Store
	after func()
}

func (h getHook) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	n, err := h.Store.Get(ctx, key, w)
	h.after()
	return n, err
}

// lockAfterDownload lets another writer hold the database for longer than the
// busy timeout just when the first remote segment was downloaded, so that the
// write that records the download fails. The returned channel is closed when
// the lock is gone.
func lockAfterDownload(t *testing.T, s *Server) <-chan struct{} {
	t.Helper()
	open := func(timeout string) *sql.DB {
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(filepath.Dir(s.Recordings), "data.db")+
			"?_foreign_keys=on&_txlock=immediate&_busy_timeout="+timeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	other := open("5000")
	s.DB = open("100")
	unlocked := make(chan struct{})
	var once sync.Once
	s.Offload.Store = getHook{s.Offload.Store, func() {
		once.Do(func() {
			tx, err := other.Begin()
			if err != nil {
				t.Error(err)
				close(unlocked)
				return
			}
			go func() {
				defer close(unlocked)
				time.Sleep(time.Second)
				_ = tx.Rollback()
			}()
		})
	}}
	return unlocked
}

func rowStatus(t *testing.T, s *Server, query string, args ...any) string {
	t.Helper()
	var status string
	if err := s.DB.QueryRow(query, args...).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestBusyDatabaseDoesNotFailAnExport(t *testing.T) {
	ctx := context.Background()
	s, day, _ := offloadedDay(t)
	out, _ := filepath.Abs(filepath.Join(s.Exports, "go-remote.mp3"))
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,bitrate,output_path,status,created_at)
		VALUES('go-remote',1,'Remote',?,?,'mp3','128k',?,'pending','x')`, day.Add(500*time.Millisecond).Format(time.RFC3339Nano),
		day.Add(5*time.Second).Format(time.RFC3339Nano), out); err != nil {
		t.Fatal(err)
	}
	unlocked := lockAfterDownload(t, s)
	if err := s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	<-unlocked
	const status = `SELECT status FROM export_jobs WHERE id='go-remote'`
	if got := rowStatus(t, s, status); got != "pending" {
		t.Fatalf("export after a locked database: %s", got)
	}
	if err := s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowStatus(t, s, status); got != "completed" {
		t.Fatalf("export on the next attempt: %s", got)
	}
}

func TestBusyDatabaseDoesNotFailADay(t *testing.T) {
	ctx := context.Background()
	s, _, _ := offloadedDay(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.scheduleDays(ctx); err != nil {
		t.Fatal(err)
	}
	unlocked := lockAfterDownload(t, s)
	found, err := s.renderNextDay(ctx)
	<-unlocked
	if err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "pending" || found {
		t.Fatalf("day after a locked database: %s %q, goes on %v", status, message, found)
	}
	if _, err := s.renderNextDay(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "local" {
		t.Fatalf("day on the next attempt: %s %q", status, message)
	}
}

func TestBusyDatabaseDoesNotFailAnHour(t *testing.T) {
	ctx := context.Background()
	s, _, _ := offloadedDay(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,period)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x','hour')`); err != nil {
		t.Fatal(err)
	}
	if err := s.scheduleHours(ctx); err != nil {
		t.Fatal(err)
	}
	unlocked := lockAfterDownload(t, s)
	found, err := s.renderNextHour(ctx)
	<-unlocked
	if err != nil {
		t.Fatal(err)
	}
	const status = `SELECT status FROM go_daily_archive_parts WHERE station_id=1 AND day='2026-03-01' AND part='h00'`
	if got := rowStatus(t, s, status); got != "pending" || found {
		t.Fatalf("hour after a locked database: %s, goes on %v", got, found)
	}
	if _, err := s.renderNextHour(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowStatus(t, s, status); got != "rendered" {
		t.Fatalf("hour on the next attempt: %s", got)
	}
}

func TestBusyDatabaseDoesNotFailATranscript(t *testing.T) {
	ctx := context.Background()
	s, day, _ := offloadedDay(t)
	s.FFmpeg, s.FFprobe = "ffmpeg", "ffprobe"
	s.transcriptChunk = 2 * time.Second
	s.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-busy',1,?,?,'en','local','pending',0,1,'x','x')`, day.Format(time.RFC3339Nano),
		day.Add(2*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	unlocked := lockAfterDownload(t, s)
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	<-unlocked
	if got, _, message := jobStatus(t, s, "tr-busy"); got != "pending" {
		t.Fatalf("transcript after a locked database: %s %q", got, message)
	}
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _, message := jobStatus(t, s, "tr-busy"); got != "completed" {
		t.Fatalf("transcript on the next attempt: %s %q", got, message)
	}
}

// busyLLM fails its first call as a language model does whose daily budget
// could not be booked because the database was locked.
type busyLLM struct {
	*fakeLLM
	once sync.Once
}

func (b *busyLLM) Complete(ctx context.Context, system, prompt string, options llm.Options) (text string, usage llm.Usage, err error) {
	b.once.Do(func() { err = sqlite3.Error{Code: sqlite3.ErrBusy} })
	if err != nil {
		return "", llm.Usage{}, err
	}
	return b.fakeLLM.Complete(ctx, system, prompt, options)
}

func TestBusyDatabaseDoesNotFailALanguageModelJob(t *testing.T) {
	ctx := context.Background()
	s, fake, _ := llmServer(t)
	s.LLM.Providers[llm.Local] = &busyLLM{fakeLLM: fake}
	w := call(s, "POST", "/api/llm/summarize", "admin", `{"job_id":"`+llmTestJob+`","lang":"hu"}`)
	if w.Code != 202 {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	const status = `SELECT status FROM go_llm_jobs`
	if _, err := s.processLLM(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rowStatus(t, s, status); got != "pending" {
		t.Fatalf("job after a locked database: %s", got)
	}
	runLLMJobs(t, s)
	if got := rowStatus(t, s, status); got != "completed" {
		t.Fatalf("job on the next attempt: %s", got)
	}
}

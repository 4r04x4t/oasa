package server

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

const finalWriteLock = 2 * time.Second

// finalWritePool replaces the server's database handle with one whose busy
// timeout is 100 ms instead of 5 s, and returns a function that takes the
// write lock on a connection of its own and holds it for finalWriteLock:
// many times the busy timeout, as a long write transaction of another worker
// does. Only the first call takes the lock.
func finalWritePool(t *testing.T, s *Server) (lock func()) {
	t.Helper()
	dsn := "file:" + filepath.Join(filepath.Dir(s.Recordings), "data.db") + "?_foreign_keys=on&_journal_mode=WAL&_txlock=immediate&_busy_timeout="
	db, err := sql.Open("sqlite3", dsn+"100")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { db.Close() })
	s.DB = db
	other, err := sql.Open("sqlite3", dsn+"5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	return sync.OnceFunc(func() {
		tx, err := other.Begin()
		if err != nil {
			t.Error(err)
			return
		}
		time.AfterFunc(finalWriteLock, func() { tx.Rollback() })
	})
}

// ffmpegBeforeLock returns an FFmpeg whose first run ends only when lock was
// called: the audio is made, and storing it meets the locked database.
func ffmpegBeforeLock(t *testing.T, lock func()) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nffmpeg \"$@\"\nstatus=$?\n: > '"+dir+"/made'\nwhile [ ! -e '"+dir+"/locked' ]; do sleep 0.05; done\nexit $status\n"), 0700); err != nil {
		t.Fatal(err)
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for !exists(filepath.Join(dir, "made")) {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		lock()
		if err := os.WriteFile(filepath.Join(dir, "locked"), nil, 0600); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { close(stop); <-stopped })
	return path
}

// endsAs runs a worker until query returns want.
func endsAs(t *testing.T, s *Server, worker func(context.Context) error, query, want string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker(ctx) }()
	defer func() { cancel(); <-done }()
	var status string
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err := s.DB.QueryRow(query).Scan(&status); err == nil && status == want {
			return
		}
	}
	t.Errorf("long after the write lock was released the job is still %q, not %q", status, want)
}

// The workers look at a claimed job again only when they start. A job that
// ends while another worker holds the write lock for longer than the busy
// timeout must therefore keep trying to say so; it does not stay "running",
// and the work is not lost either.
func TestJobsEndAfterALongWriteLock(t *testing.T) {
	t.Run("clip", func(t *testing.T) {
		env := newClipTestEnv(t)
		for i, path := range recordFixture(t, env.rec, "a", "libmp3lame", ".mp3", "mp3", nil, 2) {
			env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
		}
		w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 0, 3*time.Second, `"format":"mp3"`), "admin")
		if w.Code != http.StatusAccepted {
			t.Fatalf("queue: %d %s", w.Code, w.Body)
		}
		env.s.FFmpeg = ffmpegBeforeLock(t, finalWritePool(t, env.s))
		endsAs(t, env.s, env.s.RunExports, `SELECT status FROM export_jobs`, "completed")
	})
	t.Run("clip that fails", func(t *testing.T) {
		env := newClipTestEnv(t)
		for i, path := range recordFixture(t, env.rec, "a", "libmp3lame", ".mp3", "mp3", nil, 2) {
			env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
		}
		w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 0, 3*time.Second, `"format":"mp3"`), "admin")
		if w.Code != http.StatusAccepted {
			t.Fatalf("queue: %d %s", w.Code, w.Body)
		}
		env.s.FFmpeg = ffmpegBeforeLock(t, finalWritePool(t, env.s))
		env.s.FFprobe = "false"
		endsAs(t, env.s, env.s.RunExports, `SELECT status FROM export_jobs`, "failed")
	})
	t.Run("day of the daily archive", func(t *testing.T) {
		s, _ := dailyFixture(t)
		if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,updated_at)
			VALUES(1,1,0,'','original','2026-03-01','x')`); err != nil {
			t.Fatal(err)
		}
		s.FFmpeg = ffmpegBeforeLock(t, finalWritePool(t, s))
		endsAs(t, s, func(ctx context.Context) error { return s.RunDailyArchive(ctx, 100*time.Millisecond) },
			`SELECT status FROM go_daily_archive_days`, "local")
	})
	t.Run("hour of the daily archive", func(t *testing.T) {
		s, _, day := hourlyFixture(t)
		s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
		s.FFmpeg = ffmpegBeforeLock(t, finalWritePool(t, s))
		endsAs(t, s, func(ctx context.Context) error { return s.RunDailyArchive(ctx, 100*time.Millisecond) },
			`SELECT status FROM go_daily_archive_parts WHERE part='h00'`, "rendered")
	})
	t.Run("private copy", func(t *testing.T) {
		f := destServer(t)
		addClipCopy(t, f, "go-clip9")
		f.s.Now = nil
		f.s.Destinations["s3"] = &lockingStore{f.s.Destinations["s3"], finalWritePool(t, f.s)}
		endsAs(t, f.s, f.s.RunDestinationUploads, `SELECT status FROM go_destination_uploads`, "verified")
	})
	t.Run("transcript", func(t *testing.T) {
		s, origin := transcriptServer(t)
		engine := &lockingEngine{fakeEngine: &fakeEngine{name: "local"}}
		s.Transcribers = map[string]transcribe.Engine{"local": engine}
		createTranscript(t, s, transcriptRequest(origin, 0, 2*time.Second, "hu", "local"))
		engine.lock = finalWritePool(t, s)
		endsAs(t, s, s.RunTranscripts, `SELECT status FROM go_transcript_jobs`, "completed")
		if n := count(t, s, `SELECT count(*) FROM go_transcript_lines`); n != 1 || engine.calls != 1 {
			t.Errorf("%d lines after %d calls of the engine", n, engine.calls)
		}
	})
	t.Run("language model job", func(t *testing.T) {
		s, fake, _ := llmServer(t)
		w := call(s, http.MethodPost, "/api/llm/summarize", "admin", `{"job_id":"`+llmTestJob+`","lang":"hu"}`)
		if w.Code != http.StatusAccepted {
			t.Fatalf("queue: %d %s", w.Code, w.Body)
		}
		s.LLM.Providers[llm.Local] = &lockingLLM{fake, finalWritePool(t, s)}
		endsAs(t, s, s.RunLLM, `SELECT status FROM go_llm_jobs`, "completed")
		if n := count(t, s, `SELECT count(*) FROM go_llm_results`); n != 1 {
			t.Errorf("%d results", n)
		}
	})
}

// A worker that is stopped while the database stays locked gives up after
// a limited time, so that the service can still end.
func TestFinalWriteEndsWithTheWorker(t *testing.T) {
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','rendering','x','x')`); err != nil {
		t.Fatal(err)
	}
	old := finalWriteGrace
	finalWriteGrace = 300 * time.Millisecond
	defer func() { finalWriteGrace = old }()
	finalWritePool(t, s)
	tx, err := s.DB.Begin() // takes the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.setDayStatus(ctx, 1, "2026-03-01", "verified", ""); err == nil {
		t.Error("the write succeeded although the database is locked")
	}
	finalWriteGrace = old
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := s.setDayStatus(ctx, 1, "2026-03-01", "verified", ""); err != nil {
		t.Errorf("a stopped worker cannot store how its job ended: %v", err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Errorf("status %s", status)
	}
}

// lockingStore locks the database when an upload has ended.
type lockingStore struct {
	Destination
	lock func()
}

func (z *lockingStore) Put(ctx context.Context, key, path string, want destination.Fingerprint, state func(destination.MultipartState) error) (destination.Receipt, error) {
	receipt, err := z.Destination.Put(ctx, key, path, want, state)
	z.lock()
	return receipt, err
}

// lockingEngine locks the database when a chunk was transcribed.
type lockingEngine struct {
	*fakeEngine
	lock func()
}

func (z *lockingEngine) Transcribe(ctx context.Context, path, language string) ([]transcribe.Line, error) {
	lines, err := z.fakeEngine.Transcribe(ctx, path, language)
	z.lock()
	return lines, err
}

// lockingLLM locks the database when the language model has answered.
type lockingLLM struct {
	*fakeLLM
	lock func()
}

func (z *lockingLLM) Complete(ctx context.Context, system, prompt string, opts llm.Options) (string, llm.Usage, error) {
	text, usage, err := z.fakeLLM.Complete(ctx, system, prompt, opts)
	z.lock()
	return text, usage, err
}

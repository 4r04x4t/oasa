package server

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// startupLockPool replaces the server's database handle with one whose busy
// timeout is 100 ms instead of 5 s, so a test need not hold the write lock
// for longer than 5 s to see a write give up.
func startupLockPool(t *testing.T, s *Server) (dsn string) {
	t.Helper()
	dsn = "file:" + filepath.Join(filepath.Dir(s.Recordings), "data.db") + "?_foreign_keys=on&_journal_mode=WAL&_txlock=immediate&_busy_timeout="
	db, err := sql.Open("sqlite3", dsn+"100")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { db.Close() })
	s.DB = db
	return dsn
}

// A queue must not give up because another worker writes for a long time.
// The first statement of a worker resets interrupted jobs; when it
// meets a write transaction longer than the busy timeout (the search index
// worker clears the index at every start), the worker must wait, not return.
func TestWorkersOutliveALongWriteTransactionAtStartup(t *testing.T) {
	s, _ := transcriptServer(t)
	s.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
	s.Archive = &recordingArchive{}
	s.Limits = limits.New(limits.Defaults())
	s.LLM = &LLMConfig{}
	s.Backups = &BackupConfig{Destination: "s3", Interval: time.Hour, Err: errors.New("the destination s3 is not configured")}
	dsn := startupLockPool(t, s)
	inbox := &telegram.Inbox{DB: s.DB, Secret: "test-webhook-secret", AllowedUsers: map[int64]bool{10: true},
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	dispatcher := &telegram.Dispatcher{Inbox: inbox, Handler: &TelegramCommands{App: s}, Sender: localMessenger{messages: make(chan string, 2)}}

	other, err := sql.Open("sqlite3", dsn+"5000")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	lock, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type exit struct {
		name string
		err  error
	}
	workers := map[string]func(context.Context) error{
		"daily archive":       func(ctx context.Context) error { return s.RunDailyArchive(ctx, time.Second) },
		"backups":             func(ctx context.Context) error { return s.RunBackups(ctx, nil) },
		"exports":             s.RunExports,
		"management":          s.RunManagement,
		"archive uploads":     s.RunArchiveUploads,
		"transcripts":         s.RunTranscripts,
		"destination uploads": s.RunDestinationUploads,
		"llm":                 s.RunLLM,
		"telegram dispatcher": dispatcher.Run,
	}
	exits := make(chan exit, len(workers))
	for name, run := range workers {
		go func() { exits <- exit{name, run(ctx)} }()
	}
	running := len(workers)
	released := time.After(1500 * time.Millisecond)
	done := time.After(3 * time.Second)
wait:
	for {
		select {
		case e := <-exits:
			running--
			t.Errorf("worker %q returned during another worker's write transaction: %v", e.name, e.err)
		case <-released:
			lock.Rollback()
		case <-done:
			break wait
		}
	}
	cancel()
	for ; running > 0; running-- {
		select {
		case e := <-exits:
			if e.err != nil {
				t.Errorf("worker %q at shutdown: %v", e.name, e.err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("a worker did not stop")
		}
	}
}

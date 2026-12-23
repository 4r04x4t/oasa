package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/usage"
)

// TelegramCommands answers the slow, read-only commands before the
// dispatcher's write transaction.
var _ telegram.Preparer = (*TelegramCommands)(nil)

// dispatchTelegram runs a real dispatcher on db with handler, delivers one
// command through the webhook and returns the reply that was sent.
func dispatchTelegram(t *testing.T, db *sql.DB, handler telegram.CommandHandler, text string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	inbox := &telegram.Inbox{DB: db, Secret: "test-webhook-secret", AllowedUsers: map[int64]bool{10: true},
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	messenger := localMessenger{messages: make(chan string, 2)}
	dispatcher := &telegram.Dispatcher{Inbox: inbox, Handler: handler, Sender: messenger}
	done := make(chan error, 1)
	go func() { done <- dispatcher.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("dispatcher: %v", err)
		}
	}()
	payload := fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":10},"chat":{"id":20,"type":"private"},"text":%q}}`,
		time.Now().UnixNano()%1_000_000_000, text)
	r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(payload))
	r.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
	w := httptest.NewRecorder()
	inbox.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("webhook=%d", w.Code)
	}
	select {
	case message := <-messenger.messages:
		return message
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was not dispatched", text)
	}
	return ""
}

// readThenWrite reads, lets another connection commit, and then writes in
// the dispatcher's transaction: the pattern of /clip and similar commands.
type readThenWrite struct {
	db         *sql.DB
	concurrent chan error
	calls      int
}

func (h *readThenWrite) Handle(ctx context.Context, tx *sql.Tx, _ telegram.AcceptedUpdate) (string, error) {
	h.calls++
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM go_settings").Scan(&n); err != nil {
		return "", err
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := h.db.ExecContext(ctx, `INSERT OR REPLACE INTO go_settings(key,value,updated_at) VALUES('concurrent','v','now')`)
		h.concurrent <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_settings(key,value,updated_at) VALUES('command','v','now')`); err != nil {
		return "", err
	}
	return "done", nil
}

// A command that reads and then writes must not fail with "database is
// locked" when another connection commits in between (a deferred
// transaction cannot upgrade a stale read snapshot); it waits instead.
func TestTelegramCommandWriteSurvivesConcurrentCommit(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	handler := &readThenWrite{db: db, concurrent: make(chan error, 10)}
	if reply := dispatchTelegram(t, db, handler, "/help"); reply != "done" {
		t.Fatalf("reply: %q", reply)
	}
	if handler.calls != 1 {
		t.Fatalf("the command ran %d times: its write failed and it was retried", handler.calls)
	}
	if err := <-handler.concurrent; err != nil {
		t.Fatalf("the concurrent writer failed: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM go_settings WHERE key IN ('command','concurrent')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("writes: %d %v", n, err)
	}
}

// /plays reads for up to the Telegram budget; the dispatcher prepares it
// without a transaction, so a writer is not blocked while it runs, and the
// reply is stored even though that writer committed meanwhile.
func TestTelegramTrackStatsDoNotBlockWriters(t *testing.T) {
	s, call := trackStatsServer(t)
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now')`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var writeErr error
	calls := 0
	trackStatsNow = func() time.Time {
		calls++
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, writeErr = s.DB.ExecContext(ctx, `INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(2,'X','now',1,'now')`)
		return s.clock()
	}
	t.Cleanup(func() { trackStatsNow = time.Now })
	reply := dispatchTelegram(t, s.DB, &TelegramCommands{}, "/plays 1 artist - a")
	if !strings.Contains(reply, "plays of Artist - A (last 3)") {
		t.Fatalf("/plays: %q", reply)
	}
	if calls == 0 || writeErr != nil {
		t.Fatalf("a writer was blocked by /plays (%d calls): %v", calls, writeErr)
	}
	if n := cacheRows(t, s); n != 0 {
		t.Fatalf("Telegram wrote %d cache rows", n)
	}
}

// The dispatcher holds a connection and the write lock while a command is
// handled. /usage must not wait for a second connection then: when writers
// that wait for the lock hold the others, nothing moves until one of them
// gives up with "database is locked". One connection makes that certain.
func TestTelegramUsageNeedsNoSecondConnection(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	s := New(db, "", "", false)
	s.Usage = NewUsageMeter(db, usage.Defaults())
	s.Transcription = &TranscriptionConfig{Order: []string{"workers-ai"}, Budget: &aibudget.Budget{DB: db, Daily: 10000}}
	h := &TelegramCommands{App: s, Language: "en"}
	if reply := dispatchTelegram(t, db, h, "/stations"); reply == "" {
		t.Fatal("no reply to /stations")
	}
	if reply := dispatchTelegram(t, db, h, "/usage"); !strings.Contains(reply, "Workers AI Neurons today: 0 of 10000.") {
		t.Fatalf("reply to /usage: %q", reply)
	}
}

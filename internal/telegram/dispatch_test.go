package telegram

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

type fakeHandler struct{ calls int }

func (h *fakeHandler) Handle(ctx context.Context, tx *sql.Tx, u AcceptedUpdate) (string, error) {
	h.calls++
	_, err := tx.ExecContext(ctx, "INSERT INTO commands(update_id) VALUES(?)", u.ID)
	return "accepted", err
}

type fakeSender struct {
	calls int
	fail  bool
}

func (s *fakeSender) SendMessage(context.Context, int64, string) error {
	s.calls++
	if s.fail {
		return errors.New("unknown delivery")
	}
	return nil
}
func (s *fakeSender) AnswerCallback(context.Context, string) error { return nil }

func TestDispatchDurablyAppliesOnceAndDoesNotReplayUncertainDelivery(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{20: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE commands(update_id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := inbox.accept(ctx, 1, 10, 20, "help", "", ""); err != nil {
		t.Fatal(err)
	}
	handler := &fakeHandler{}
	sender := &fakeSender{fail: true}
	dispatch := &Dispatcher{Inbox: inbox, Handler: handler, Sender: sender}
	if err := dispatch.process(ctx); err == nil {
		t.Fatal("delivery failure was hidden")
	}
	if err := inbox.accept(ctx, 1, 10, 20, "help", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.process(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	var count int
	if err := db.QueryRow("SELECT status FROM go_telegram_inbox WHERE update_id=1").Scan(&status); err != nil || status != "delivery_uncertain" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM commands").Scan(&count); err != nil || count != 1 || handler.calls != 1 || sender.calls != 1 {
		t.Fatalf("effects=%d handler=%d sends=%d err=%v", count, handler.calls, sender.calls, err)
	}
	if _, err := db.Exec("UPDATE go_telegram_inbox SET status='sending' WHERE update_id=1"); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := dispatch.Run(runCtx); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT status FROM go_telegram_inbox WHERE update_id=1").Scan(&status); err != nil || status != "delivery_uncertain" || sender.calls != 1 {
		t.Fatalf("restart status=%s sends=%d err=%v", status, sender.calls, err)
	}
}

// replyByCommand answers each command with a fixed reply.
type replyByCommand map[string]Reply

func (h replyByCommand) Handle(context.Context, *sql.Tx, AcceptedUpdate) (string, error) {
	return "", errors.New("not used")
}

func (h replyByCommand) HandleReply(_ context.Context, _ *sql.Tx, u AcceptedUpdate) (Reply, error) {
	return h[u.Command], nil
}

type recordedSender struct{ sent []string }

func (s *recordedSender) SendMessage(_ context.Context, _ int64, text string) error {
	s.sent = append(s.sent, text)
	return nil
}
func (s *recordedSender) AnswerCallback(context.Context, string) error { return nil }

// A reply Telegram cannot take (an invalid button, a file without a sender
// for files) is answered with an error text. It must not stay at the head of
// the inbox, where it would keep every later command waiting for good.
func TestReplyThatCannotBeSentDoesNotBlockLaterCommands(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{20: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	for i, command := range []string{"jobs", "history", "stations"} {
		if err := inbox.accept(ctx, int64(i+1), 10, 20, command, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	sender := &recordedSender{}
	dispatch := &Dispatcher{Inbox: inbox, Sender: sender, Handler: replyByCommand{
		"jobs":     {Text: "jobs", Buttons: [][]InlineButton{{{Text: "x", Data: "sclip:1:1:99999999"}}}},
		"history":  {Text: "history", Documents: []Document{{Path: "/tmp/a.txt", Name: "a.txt", Size: 1}}},
		"stations": {Text: "stations"},
	}}
	for range 3 {
		if err := dispatch.process(ctx); err != nil {
			t.Error(err)
		}
	}
	var completed int
	if err := db.QueryRow(`SELECT count(*) FROM go_telegram_inbox WHERE status='completed'`).Scan(&completed); err != nil {
		t.Fatal(err)
	}
	if completed != 3 || len(sender.sent) != 3 || sender.sent[0] == "jobs" || sender.sent[1] == "history" || sender.sent[2] != "stations" {
		t.Fatalf("%d of 3 commands completed, sent %q", completed, sender.sent)
	}
}

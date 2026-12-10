package telegram

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

// Over OASA_TELEGRAM_RATE the bot answers once with the waiting time and
// then ignores the user silently.
func TestDispatcherCommandRateLimit(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{10: true, 11: true}}
	db := openInbox(t, inbox)
	sender := &fileSender{}
	d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "stations"}}, Sender: sender,
		RateLimit: limits.NewKeyed("telegram_commands", 2, 1), Language: "hu"}
	for id := int64(1); id <= 4; id++ {
		if err := inbox.accept(ctx, id, 10, 10, "stations", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := inbox.accept(ctx, 5, 11, 11, "stations", "", ""); err != nil {
		t.Fatal(err)
	}
	drain(t, d, 5)
	want := []string{"stations", "Túl sok kérés; várjon 30 másodpercet.", "stations"}
	if strings.Join(sender.texts, "|") != strings.Join(want, "|") {
		t.Fatalf("replies: %q", sender.texts)
	}
	var ignored int
	if err := db.QueryRow(`SELECT COUNT(*) FROM go_telegram_inbox WHERE status='failed' AND error='Ignored: too many requests'`).Scan(&ignored); err != nil || ignored != 2 {
		t.Fatalf("silently ignored: %d %v", ignored, err)
	}
}

type countingPacer struct {
	mu    sync.Mutex
	chats []int64
}

func (p *countingPacer) Wait(_ context.Context, chat int64) error {
	p.mu.Lock()
	p.chats = append(p.chats, chat)
	p.mu.Unlock()
	return nil
}

// Every send goes through the pacer, and a 429 answer from Telegram is
// still honoured: the client waits retry_after before the next attempt.
func TestClientPacesSendsAndHonoursRetryAfter(t *testing.T) {
	const token = "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	var calls atomic.Int32
	var first, second time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			first = time.Now()
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
			return
		}
		second = time.Now()
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	client, err := NewClient(token)
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	pacer := &countingPacer{}
	client.SetPacer(pacer)
	if err := client.SendMessage(context.Background(), -20, "hello"); err != nil || calls.Load() != 2 {
		t.Fatalf("send: calls=%d err=%v", calls.Load(), err)
	}
	if gap := second.Sub(first); gap < 950*time.Millisecond {
		t.Fatalf("retry after %s, Telegram asked for 1 s", gap)
	}
	if err := client.AnswerCallback(context.Background(), "cb"); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(pacer.chats) != "[-20 0]" {
		t.Fatalf("paced chats: %v", pacer.chats)
	}
	// The real pacer holds a second message to the same chat for about a
	// second.
	real := limits.NewTelegramPacer(30, 60)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := real.Wait(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if err := real.Wait(ctx, 5); err == nil {
		t.Fatal("second message to the same chat was not held")
	}
}

// preparingHandler answers every command in Prepare and counts the calls.
type preparingHandler struct {
	replyHandler
	prepared atomic.Int32
}

func (h *preparingHandler) Prepare(context.Context, *sql.DB, AcceptedUpdate) (Reply, bool, error) {
	h.prepared.Add(1)
	return h.reply, true, nil
}

// A command refused by OASA_TELEGRAM_RATE is not prepared: the limit is
// checked before any work, so a flood of /plays costs no statistics run.
func TestRateLimitedCommandIsNotPrepared(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	openInbox(t, inbox)
	sender := &fileSender{}
	handler := &preparingHandler{replyHandler: replyHandler{reply: Reply{Text: "plays"}}}
	d := &Dispatcher{Inbox: inbox, Handler: handler, Sender: sender,
		RateLimit: limits.NewKeyed("telegram_commands", 2, 1), Language: "en"}
	for id := int64(1); id <= 3; id++ {
		if err := inbox.accept(ctx, id, 10, 10, "plays", "1 x", ""); err != nil {
			t.Fatal(err)
		}
	}
	drain(t, d, 3)
	if n := handler.prepared.Load(); n != 1 {
		t.Fatalf("prepared %d commands, want 1", n)
	}
	if len(sender.texts) != 2 || sender.texts[0] != "plays" {
		t.Fatalf("replies: %q", sender.texts)
	}
}

// flakyHandler fails its first call and answers after that.
type flakyHandler struct{ calls int }

func (h *flakyHandler) Handle(context.Context, *sql.Tx, AcceptedUpdate) (string, error) {
	h.calls++
	if h.calls == 1 {
		return "", fmt.Errorf("temporary failure")
	}
	return "stations", nil
}

// A command whose dispatch fails stays pending and is dispatched again; it
// spends its OASA_TELEGRAM_RATE token only once, so it is answered rather
// than refused as too many requests.
func TestDispatcherRetryDoesNotSpendRateTokenAgain(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	openInbox(t, inbox)
	sender := &fileSender{}
	d := &Dispatcher{Inbox: inbox, Handler: &flakyHandler{}, Sender: sender,
		RateLimit: limits.NewKeyed("telegram_commands", 2, 1), Language: "en"}
	if err := inbox.accept(ctx, 1, 10, 10, "stations", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := d.process(ctx); err == nil {
		t.Fatal("the first dispatch should fail")
	}
	drain(t, d, 2)
	if strings.Join(sender.texts, "|") != "stations" {
		t.Fatalf("replies: %q", sender.texts)
	}
}

// A formatted reply (entities) is spaced by the same pacer as a plain one;
// before, it went out unpaced.
func TestSendMessageWithEntitiesIsPaced(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	client, err := NewClient("123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	pacer := &countingPacer{}
	client.SetPacer(pacer)
	entities := []MessageEntity{{Type: "code", Offset: 0, Length: 5}}
	if err := client.SendMessageWithEntities(context.Background(), -20, "hello", entities); err != nil || calls.Load() != 1 {
		t.Fatalf("send: calls=%d err=%v", calls.Load(), err)
	}
	if fmt.Sprint(pacer.chats) != "[-20]" {
		t.Fatalf("paced chats: %v", pacer.chats)
	}
	// A pacer that refuses (context over) stops the send before any request.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client.SetPacer(limits.NewTelegramPacer(30, 60))
	if err := client.SendMessageWithEntities(ctx, -20, "hello", entities); err == nil || calls.Load() != 1 {
		t.Fatalf("cancelled send: calls=%d err=%v", calls.Load(), err)
	}
}

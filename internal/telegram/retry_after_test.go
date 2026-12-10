package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

// Taps on inline buttons never count toward OASA_TELEGRAM_RATE, so every
// tap is answered and no Telegram client waits on a spinner.
func TestCallbacksAreNotRateLimited(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	openInbox(t, inbox)
	sender := &fileSender{}
	d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "programmes"}}, Sender: sender,
		RateLimit: limits.NewKeyed("telegram_commands", 2, 1), Language: "en"}
	if err := inbox.accept(ctx, 1, 10, 10, "programmes", "", ""); err != nil {
		t.Fatal(err)
	}
	for id := int64(2); id <= 7; id++ {
		if err := inbox.accept(ctx, id, 10, 10, "programmes", "", fmt.Sprintf("cb%d", id)); err != nil {
			t.Fatal(err)
		}
	}
	drain(t, d, 7)
	callbacks := 0
	for _, call := range sender.calls {
		if call == "callback" {
			callbacks++
		}
	}
	if len(sender.texts) != 7 || callbacks != 6 {
		t.Fatalf("texts %q, %d callbacks answered", sender.texts, callbacks)
	}
	for _, text := range sender.texts {
		if text != "programmes" {
			t.Fatalf("a tap was limited: %q", sender.texts)
		}
	}
}

// A retry_after over 60 s is no longer dropped without waiting: the pacer
// holds every send for that long, and the refused send fails at once only
// because its own deadline is shorter.
func TestLongRetryAfterHoldsThePacer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":120}}`)
	}))
	defer server.Close()
	client, err := NewClient("123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	pacer := limits.NewTelegramPacer(30, 60)
	client.SetPacer(pacer)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := client.SendMessage(ctx, 5, "alert"); err == nil {
		t.Fatal("send succeeded")
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("waited %s although the deadline was shorter than retry_after", elapsed)
	}
	if held := pacer.HeldFor(); held < 110*time.Second {
		t.Fatalf("pacer held for %s, Telegram asked for 120 s", held)
	}
	other, cancelOther := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelOther()
	if err := client.SendMessage(other, 6, "another alert"); err == nil {
		t.Fatal("a send to another chat went out during the flood wait")
	}
}

// A retry_after answered to one send delays the sends of other goroutines
// to other chats too.
func TestRetryAfterDelaysConcurrentSenders(t *testing.T) {
	var mu sync.Mutex
	var first time.Time
	arrivals := map[int64]time.Time{}
	refused := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ChatID int64 `json:"chat_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		defer mu.Unlock()
		if first.IsZero() {
			first = time.Now()
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
			close(refused)
			return
		}
		if _, ok := arrivals[payload.ChatID]; !ok {
			arrivals[payload.ChatID] = time.Now()
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{}}`)
	}))
	defer server.Close()
	client, err := NewClient("123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	pacer := limits.NewTelegramPacer(30, 60)
	client.SetPacer(pacer)
	done := make(chan error, 1)
	go func() { done <- client.SendMessage(context.Background(), 1, "first") }()
	<-refused
	for deadline := time.Now().Add(time.Second); pacer.HeldFor() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if err := client.SendMessage(context.Background(), 2, "second"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gap := arrivals[2].Sub(first); gap < 900*time.Millisecond {
		t.Fatalf("the other chat was sent to %s after the 429, Telegram asked for 1 s", gap)
	}
}

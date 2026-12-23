package telegram

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Telegram sends a chat's messages to a webhook one at a time and repeats one
// until it gets a 2xx answer or the message is a day old. An update that is
// refused for good must therefore be acknowledged, directly and through the
// frontend, or it holds back every later message of its chat.
func TestWebhookAcknowledgesUpdatesRefusedForGood(t *testing.T) {
	const hookSecret, workerSecret = "test-secret-123456", "test-worker-secret-123456789012345"
	inbox := &Inbox{Secret: hookSecret, AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{10: true, 11: true, -20: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	worker, err := WorkerHandler(inbox, workerSecret)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(worker)
	defer backend.Close()
	frontend, err := NewProxy(hookSecret, workerSecret, backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	post := func(h http.Handler, secret, body string) int {
		r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(body))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	queued := func(id int64) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM go_telegram_inbox WHERE update_id=?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	id := int64(0)
	message := func(user, chat int64, kind, text string) string {
		id++
		return fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":%d},"chat":{"id":%d,"type":%q},"text":%q}}`, id, user, chat, kind, text)
	}
	routes := map[string]http.Handler{"direct": inbox, "frontend": frontend}
	for route, handler := range routes {
		for what, body := range map[string]func() string{
			"plain text":                     func() string { return message(10, 10, "private", "thanks") },
			"an admin command from a viewer": func() string { return message(11, 11, "private", "/start_recording 1") },
			"a stranger in an allowed group": func() string { return message(99, -20, "group", "/stations") },
			"an update over 64 KiB":          func() string { return message(10, 10, "private", strings.Repeat("a", 70_000)) },
			"an unknown button": func() string {
				id++
				return fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"cb","from":{"id":10},"message":{"chat":{"id":10,"type":"private"}},"data":"old:1"}}`, id)
			},
		} {
			if code := post(handler, hookSecret, body()); code != http.StatusOK {
				t.Errorf("%s: %s is answered %d; Telegram repeats it and holds back the chat's next messages", route, what, code)
			}
			if queued(id) != 0 {
				t.Errorf("%s: %s was queued", route, what)
			}
		}
		if code := post(handler, hookSecret, message(10, 10, "private", "/stations")); code != http.StatusOK || queued(id) != 1 {
			t.Errorf("%s: a valid command is answered %d", route, code)
		}
		// A wrong secret is a configuration error, not a refused update.
		if code := post(handler, "wrong-secret-123456", message(10, 10, "private", "/stations")); code != http.StatusForbidden {
			t.Errorf("%s: a wrong webhook secret is answered %d", route, code)
		}
	}
	misconfigured, err := NewProxy(hookSecret, strings.Repeat("x", 40), backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	if code := post(misconfigured, hookSecret, message(10, 10, "private", "/stations")); code >= 200 && code <= 299 {
		t.Errorf("a frontend with a wrong worker secret acknowledged an update that was not queued: %d", code)
	}
	// An inbox that cannot take the update now must still make Telegram retry.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for route, handler := range routes {
		if code := post(handler, hookSecret, message(10, 10, "private", "/stations")); code != http.StatusServiceUnavailable {
			t.Errorf("%s: an unavailable inbox is answered %d", route, code)
		}
	}
}

package telegram

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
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

// The sender of a refused update gets no answer and Telegram reports no error,
// so the server log is the only place that shows a wrong ID in the settings.
func TestRefusedSenderIsNamedInTheLog(t *testing.T) {
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{10: true, 11: true, -20: true},
		Admins: map[int64]bool{10: true}}
	openInbox(t, inbox)
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	id := 0
	logged := func(user, chat int64, kind, text string) string {
		t.Helper()
		id++
		out.Reset()
		r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(fmt.Sprintf(
			`{"update_id":%d,"message":{"from":{"id":%d},"chat":{"id":%d,"type":%q},"text":%q}}`, id, user, chat, kind, text)))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("%q from user %d is answered %d", text, user, w.Code)
		}
		return out.String()
	}
	for _, test := range []struct {
		what       string
		user, chat int64
		kind, text string
		want       []string
	}{
		{"an unlisted user", 77, 77, "private", "/ask private words", []string{"user 77 ", "chat 77:", "OASA_TELEGRAM_USERS", "OASA_TELEGRAM_CHATS"}},
		{"an unlisted chat", 10, -30, "group", "/ask private words", []string{"user 10 ", "chat -30:", "OASA_TELEGRAM_CHATS"}},
		{"an admin command", 11, 11, "private", "/start_recording 1", []string{"user 11 ", "chat 11:", "OASA_TELEGRAM_ADMINS"}},
		{"an update over 64 KiB", 10, 10, "private", strings.Repeat("a", 70_000), []string{"64 KiB"}},
	} {
		line := logged(test.user, test.chat, test.kind, test.text)
		for _, want := range test.want {
			if !strings.Contains(line, want) {
				t.Errorf("%s: %q is not in the log line %q", test.what, want, line)
			}
		}
		if strings.Count(line, "\n") != 1 || strings.Contains(line, "private words") {
			t.Errorf("%s: want one line without the message, got %q", test.what, line)
		}
		// A busy group must not fill the log.
		if again := logged(test.user, test.chat, test.kind, test.text); again != "" {
			t.Errorf("%s: logged again at once: %q", test.what, again)
		}
	}
	for what := range inbox.refusals {
		inbox.refusals[what] = time.Now().Add(-refusalLogInterval)
	}
	if line := logged(77, 77, "private", "/stations"); !strings.Contains(line, "user 77 ") {
		t.Errorf("a refusal that continues is not logged later: %q", line)
	}
	if line := logged(10, 10, "private", "thanks"); line != "" {
		t.Errorf("plain text from an allowed user is logged: %q", line)
	}
}

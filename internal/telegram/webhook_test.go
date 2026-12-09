package telegram

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestWebhookAuthorizationAndDurability(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", BotName: "testbot",
		AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{20: true},
		Admins: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := func(secret, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w.Code
	}
	good := `{"update_id":100,"message":{"from":{"id":10},"chat":{"id":20,"type":"group"},"text":"/start_recording@testbot 42"}}`
	if code := call("", good); code != http.StatusForbidden {
		t.Fatalf("missing secret=%d", code)
	}
	if code := call("incorrect-secret", good); code != http.StatusForbidden {
		t.Fatalf("bad secret=%d", code)
	}
	for _, invalid := range []string{
		strings.Replace(good, `"id":10`, `"id":99`, 1),
		strings.Replace(good, `"id":20`, `"id":21`, 1),
		strings.Replace(good, `"from":{"id":10}`, `"sender_chat":{"id":20},"from":{"id":10}`, 1),
		strings.Replace(good, `"id":10`, `"id":11`, 1),
	} {
		if code := call(inbox.Secret, invalid); code != http.StatusForbidden {
			t.Fatalf("unauthorized actor=%d", code)
		}
	}
	for j := 0; j < 2; j++ {
		if code := call(inbox.Secret, good); code != http.StatusOK {
			t.Fatalf("accepted webhook=%d", code)
		}
	}
	var count int
	var command, argument, status string
	if err := db.QueryRow("SELECT count(*),command,argument,status FROM go_telegram_inbox WHERE update_id=100").Scan(&count, &command, &argument, &status); err != nil ||
		count != 1 || command != "start" || argument != "42" || status != "pending" {
		t.Fatalf("stored count=%d command=%s argument=%s status=%s error=%v", count, command, argument, status, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code := call(inbox.Secret, strings.Replace(good, `"update_id":100`, `"update_id":101`, 1)); code != http.StatusServiceUnavailable {
		t.Fatalf("database failure acknowledged=%d", code)
	}
}

func TestCallbackRequiresAuthorizedRealSender(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true},
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := `{"update_id":101,"callback_query":{"id":"callback","from":{"id":10},"message":{"chat":{"id":20,"type":"private"}},"data":"now:2"}}`
	call := func(payload string) int {
		r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(payload))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, r)
		return w.Code
	}
	if code := call(body); code != http.StatusOK {
		t.Fatalf("callback=%d", code)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"from":{"id":10}`, `"from":{"id":99}`, 1),
		strings.Replace(body, `"from":{"id":10}`, `"from":{"id":10,"is_bot":true}`, 1),
		strings.Replace(body, `"id":20`, `"id":21`, 1),
	} {
		if code := call(invalid); code != http.StatusForbidden {
			t.Fatalf("unauthorized callback=%d", code)
		}
	}
	for _, invalid := range []string{"now:-1", "now:01", "start:1:2", "unknown:1"} {
		if code := call(strings.Replace(body, "now:2", invalid, 1)); code != http.StatusBadRequest {
			t.Fatalf("callback data %q=%d", invalid, code)
		}
	}
}

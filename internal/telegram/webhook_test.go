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

func TestParseClipVariants(t *testing.T) {
	const start, end = "2026-01-01T00:00:01Z", "2026-01-01T00:00:03Z"
	for text, want := range map[string]string{
		"/clip 1 " + start + " " + end:                   "1 " + start + " " + end,
		"/clip_copy 1 " + start + " " + end:              "1 " + start + " " + end + " copy",
		"/clip_mp3 1 " + start + " " + end:               "1 " + start + " " + end + " mp3",
		"/clip_flac 2 2026-03-01T14:00 2026-03-01T15:00": "2 2026-03-01T14:00 2026-03-01T15:00 flac",
		"/clip_opus@bot 1 " + start + " " + end:          "1 " + start + " " + end + " opus",
	} {
		command, argument, ok := parseCommand(text, "bot")
		if !ok || command != "clip" || argument != want {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{
		"/clip_wav 1 " + start + " " + end,
		"/clip_copy 1 " + start,
		"/clip_copy 1 " + start + " " + end + " extra",
		"/clip_opus@other 1 " + start + " " + end,
		"/clip_copy 0 " + start + " " + end,
		"/clip_copy 1 " + end + " " + start,
	} {
		if command, _, ok := parseCommand(text, "bot"); ok {
			t.Errorf("%q accepted as %q", text, command)
		}
	}
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := func(user string) int {
		body := `{"update_id":` + user + `0,"message":{"from":{"id":` + user + `},"chat":{"id":20,"type":"private"},"text":"/clip_copy 1 ` + start + ` ` + end + `"}}`
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("11"); code != http.StatusForbidden {
		t.Fatalf("non-admin clip_copy=%d", code)
	}
	if code := call("10"); code != http.StatusOK {
		t.Fatalf("admin clip_copy=%d", code)
	}
	var command, argument string
	if err := db.QueryRow("SELECT command,argument FROM go_telegram_inbox WHERE update_id=100").Scan(&command, &argument); err != nil ||
		command != "clip" || argument != "1 "+start+" "+end+" copy" {
		t.Fatalf("stored %q %q %v", command, argument, err)
	}
}

func TestParseTimelineCommand(t *testing.T) {
	for text, want := range map[string]string{
		"/timeline 3":                 "3",
		"/timeline 3 2026-12-09":      "3:2026-12-09",
		"/timeline@Bot 3":             "3",
		"/timeline@bot 12 2024-02-29": "12:2024-02-29",
	} {
		command, argument, ok := parseCommand(text, "Bot")
		if !ok || command != "timeline" || argument != want {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/timeline", "/timeline 03", "/timeline 0", "/timeline -1", "/timeline 3 2026-12-9",
		"/timeline 3 2026-13-01", "/timeline 3 2026-12-09 x", "/timeline 3 today", "/timeline 3 2026-02-30",
		"/timeline@Other 3", "/timeline 3:2026-12-09 x"} {
		if command, argument, ok := parseCommand(text, "Bot"); ok {
			t.Errorf("%q accepted as %q %q", text, command, argument)
		}
	}
	if (&Inbox{}).adminOnly("timeline") {
		t.Fatal("/timeline is read-only and open to every allowed user")
	}
	if id, day, ok := ParseStationDay("7:2026-01-02"); !ok || id != 7 || day != "2026-01-02" {
		t.Fatalf("ParseStationDay: %d %q %v", id, day, ok)
	}
	if id, day, ok := ParseStationDay("7"); !ok || id != 7 || day != "" {
		t.Fatalf("ParseStationDay without a day: %d %q %v", id, day, ok)
	}
	for _, value := range []string{"", ":2026-01-02", "7:", "7:2026-1-02", "07:2026-01-02", "7:2026-01-02:1"} {
		if _, _, ok := ParseStationDay(value); ok {
			t.Errorf("ParseStationDay accepted %q", value)
		}
	}
}

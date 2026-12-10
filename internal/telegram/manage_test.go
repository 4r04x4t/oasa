package telegram

import (
	"context"
	"database/sql"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestParseManagementCommands(t *testing.T) {
	for text, want := range map[string]string{
		"/delete_clip go-x":                                         "delete_clip go-x",
		"/delete_day 3 2026-12-01":                                  "delete_day 3:2026-12-01",
		"/delete_day 3 2026-12-01 remote":                           "delete_day 3:2026-12-01:remote",
		"/delete_range 3 2026-12-01T06:00:00Z 2026-12-02T06:00:00Z": "delete_range 3 2026-12-01T06:00:00Z 2026-12-02T06:00:00Z",
		"/delete_range 3 2026-12-01T06:00 2026-12-03T06:00":         "delete_range 3 2026-12-01T06:00 2026-12-03T06:00",
		"/confirm op-tg123":                                         "confirm op-tg123",
		"/cancel_op op-abcdefghijklmnopqrstuvwx":                    "cancel_op op-abcdefghijklmnopqrstuvwx",
		"/ops":                                                      "ops ",
	} {
		command, argument, ok := parseCommand(text, "")
		if !ok || command+" "+argument != want {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{
		"/delete_day 3 2026-12-01 remote2", "/delete_day 03 2026-12-01", "/delete_day 3 2026-13-01",
		"/delete_range 3 2026-12-01T00:00:00Z 2026-12-09T00:00:00Z", "/delete_range 3 2026-12-01T00:00:00Z 2026-12-02T00:00:00Z x",
		"/confirm op-xyz", "/confirm op-tg", "/delete_clip ../x", "/ops now",
	} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("%q was accepted", text)
		}
	}
	for _, command := range []string{"delete_clip", "delete_day", "delete_range", "confirm", "cancel_op", "ops"} {
		if !(&Inbox{}).adminOnly(command) {
			t.Errorf("%s is not admin-only", command)
		}
	}
	for data, want := range map[string]bool{"confirm:op-tg1234567890123456789": true, "cancel_op:op-tg1": true, "confirm:op-x": false,
		"confirm:op-tg" + strings.Repeat("1", 60): false} {
		if _, _, ok := parseCallback(data); ok != want {
			t.Errorf("callback %q: %v", data, ok)
		}
	}
	buttons := navigationButtons("en", AcceptedUpdate{ID: 77, Command: "delete_range"})
	if len(buttons) != 1 || buttons[0][0].Data != "confirm:op-tg77" || buttons[0][1].Data != "cancel_op:op-tg77" {
		t.Fatalf("buttons: %v", buttons)
	}
}

func TestManagementCommandsNeedAnAdmin(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := `{"update_id":5,"message":{"from":{"id":11},"chat":{"id":20,"type":"private"},"text":"/delete_clip go-x"}}`
	if code, _ := inbox.Accept(context.Background(), []byte(body)); code != http.StatusForbidden {
		t.Fatalf("non-admin: %d", code)
	}
	body = strings.Replace(body, `"id":11`, `"id":10`, 1)
	if code, _ := inbox.Accept(context.Background(), []byte(body)); code != http.StatusOK {
		t.Fatalf("admin: %d", code)
	}
}

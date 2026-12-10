package telegram

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBackupCommands(t *testing.T) {
	for text, want := range map[string]string{"/backup": "backup", "/backups": "backups", "/config": "config", "/backup@bot": "backup"} {
		command, argument, ok := parseCommand(text, "bot")
		if !ok || command != want || argument != "" {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/backup now", "/backups 1", "/config secrets", "/backup@other"} {
		if _, _, ok := parseCommand(text, "bot"); ok {
			t.Errorf("accepted %q", text)
		}
	}
	inbox := &Inbox{}
	// /backups shows backup times, sizes and failure texts, which the API
	// (GET /api/backups) also keeps to admins.
	if !inbox.adminOnly("backup") || !inbox.adminOnly("config") || !inbox.adminOnly("backups") {
		t.Fatal("/backup, /backups and /config are admin-only")
	}
}

func TestNonAdminBackupIsRejected(t *testing.T) {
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
	call := func(user, text string) int {
		body := `{"update_id":` + user + `0,"message":{"from":{"id":` + user + `},"chat":{"id":20,"type":"private"},"text":"` + text + `"}}`
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("11", "/backup"); code != http.StatusForbidden {
		t.Fatalf("non-admin /backup=%d", code)
	}
	if code := call("10", "/backup"); code != http.StatusOK {
		t.Fatalf("admin /backup=%d", code)
	}
	if code := call("11", "/backups"); code != http.StatusForbidden {
		t.Fatalf("non-admin /backups=%d", code)
	}
	if code := call("10", "/backups"); code != http.StatusOK {
		t.Fatalf("admin /backups=%d", code)
	}
}

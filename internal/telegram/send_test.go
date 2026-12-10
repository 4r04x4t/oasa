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

func TestParseSendCommand(t *testing.T) {
	command, argument, ok := parseCommand("/send go-abc s3", "")
	if !ok || command != "send" || argument != "go-abc s3" {
		t.Fatalf("send: %q %q %v", command, argument, ok)
	}
	if _, argument, ok := parseCommand("/send go-abc_1 ftp", ""); !ok || argument != "go-abc_1 ftp" {
		t.Fatalf("ftp: %q %v", argument, ok)
	}
	for _, text := range []string{"/send go-abc S3", "/send go-abc s4", "/send abc s3", "/send go-abc", "/send go-abc s3 x"} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("accepted %q", text)
		}
	}
	if !(&Inbox{}).adminOnly("send") {
		t.Fatal("/send must be admin-only")
	}
}

func TestNonAdminSendIsForbidden(t *testing.T) {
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
		body := `{"update_id":` + user + `1,"message":{"from":{"id":` + user + `},"chat":{"id":20,"type":"private"},"text":"` + text + `"}}`
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("11", "/send go-abc s3"); code != http.StatusForbidden {
		t.Fatalf("non-admin send=%d", code)
	}
	if code := call("10", "/send go-abc s3"); code != http.StatusOK {
		t.Fatalf("admin send=%d", code)
	}
}

package telegram

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseProgrammeCommands(t *testing.T) {
	for text, want := range map[string][2]string{
		"/programmes 3":                {"programmes", "3"},
		"/programmes 3 2026-12-10":     {"programmes", "3:2026-12-10"},
		"/programmes 3 2026-12-10 2":   {"programmes", "3:2026-12-10:2"},
		"/programmes@Bot 3 2026-12-10": {"programmes", "3:2026-12-10"},
		"/programme_clip 12":           {"programme_clip", "12"},
	} {
		command, argument, ok := parseCommand(text, "Bot")
		if !ok || command != want[0] || argument != want[1] {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/programmes", "/programmes 03", "/programmes 3 10-12-2026", "/programmes 3 2026-12-10 0",
		"/programmes 3 2026-12-10 101", "/programmes 3 2026-12-10 1 x", "/programmes 3 2", "/programme_clip x",
		"/programme_clip 1 2", "/programme_clip", "/programme_clip 012"} {
		if command, argument, ok := parseCommand(text, "Bot"); ok {
			t.Errorf("%q accepted as %q %q", text, command, argument)
		}
	}
	if command, argument, ok := parseCallback("programmes:3:2026-12-10:2"); !ok || command != "programmes" || argument != "3:2026-12-10:2" {
		t.Errorf("callback: %q %q %v", command, argument, ok)
	}
	for _, invalid := range []string{"programmes:3:2026-12-10:101", "programmes:x", "programmes:3:2026-12-10:1:2"} {
		if _, _, ok := parseCallback(invalid); ok {
			t.Errorf("accepted %q", invalid)
		}
	}
	if !(&Inbox{}).adminOnly("programme_clip") || (&Inbox{}).adminOnly("programmes") {
		t.Fatal("/programme_clip is admin-only and /programmes is open")
	}
}

func TestProgrammeNavigationFitsCallbackLimit(t *testing.T) {
	const maxID = "9223372036854775807"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	buttons := programmeButtons("en", maxID+":2026-12-31:50", now)
	if len(buttons) != 2 || buttons[0][0].Data != "programmes:"+maxID+":2026-12-30" || buttons[0][1].Data != "programmes:"+maxID+":2027-01-01" ||
		buttons[1][0].Data != "programmes:"+maxID+":2026-12-31:49" || buttons[1][1].Data != "programmes:"+maxID+":2026-12-31:51" {
		t.Fatalf("buttons: %+v", buttons)
	}
	if err := validateButtons(buttons); err != nil {
		t.Fatal(err)
	}
	for _, row := range buttons {
		for _, b := range row {
			if len(b.Data) > 64 {
				t.Errorf("%q is longer than 64 bytes", b.Data)
			}
			if _, _, ok := parseCallback(b.Data); !ok {
				t.Errorf("%q is not accepted back", b.Data)
			}
		}
	}
	if today := programmeButtons("en", "5", now); today[0][0].Data != "programmes:5:2026-12-09" || len(today[1]) != 1 {
		t.Fatalf("default day: %+v", today)
	}
	navigation := navigationButtons("en", AcceptedUpdate{Command: "now", Argument: maxID})
	if err := validateButtons(navigation); err != nil || navigation[1][1].Data != "programmes:"+maxID {
		t.Fatalf("now navigation: %+v %v", navigation, err)
	}
}

func TestNonAdminProgrammeClipIsForbidden(t *testing.T) {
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
	if code := call("11", "/programme_clip 12"); code != http.StatusForbidden {
		t.Fatalf("non-admin programme_clip=%d", code)
	}
	if code := call("10", "/programme_clip 12"); code != http.StatusOK {
		t.Fatalf("admin programme_clip=%d", code)
	}
	if code := call("11", "/programmes 3"); code != http.StatusOK {
		t.Fatalf("user programmes=%d", code)
	}
}

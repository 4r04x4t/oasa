package telegram

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestStartCommandProvidesHelpWithoutStartingRecording(t *testing.T) {
	command, argument, ok := parseCommand("/start", "")
	if !ok || command != "help" || argument != "" {
		t.Fatalf("got %q %q %v", command, argument, ok)
	}
	if _, _, ok := parseCommand("/start 1", ""); ok {
		t.Fatal("start with an argument was accepted")
	}
}

func TestParseMetalogCommand(t *testing.T) {
	for text, want := range map[string]string{
		"/metalog 3 2026-12-09":            "3:2026-12-09",
		"/metalog 3 2026-12-09 tracklist":  "3:2026-12-09:tracklist",
		"/metalog 3 2026-12-09 TIMESTAMPS": "3:2026-12-09:TIMESTAMPS",
	} {
		command, argument, ok := parseCommand(text, "")
		if !ok || command != "metalog" || argument != want {
			t.Errorf("%s: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/metalog", "/metalog 3", "/metalog 3 2026-13-01", "/metalog 3 2026-12-09 csv", "/metalog x 2026-12-09"} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("%s accepted", text)
		}
	}
	if id, day, format, ok := ParseMetalog("3:2026-12-09:Tracklist"); !ok || id != 3 || day != "2026-12-09" || format != "tracklist" {
		t.Errorf("ParseMetalog: %d %s %s %v", id, day, format, ok)
	}
	inbox := &Inbox{Downloads: "admins"}
	if inbox.adminOnly("metalog") {
		t.Error("/metalog is open to allowed users; files follow the downloads policy")
	}
}

// A command an allowed user got wrong is queued for a usage answer, so the
// bot does not look dead. Its words are not stored: they can hold a secret
// that was meant for /ia_keys.
func TestMistypedCommandIsQueuedForAUsageAnswer(t *testing.T) {
	inbox := &Inbox{BotName: "oasabot", AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{10: true, 11: true, -20: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	id := 0
	for _, test := range []struct {
		user, chat     int64
		text           string
		command, words string
	}{
		{10, 10, "/clip 1 2026-03-01 14:00 15:00", "mistyped", "clip"},
		{11, 11, "/clip 1", "mistyped", "clip"},
		{10, 10, "/search", "mistyped", "search"},
		{10, 10, "/ask 1", "mistyped", "ask"},
		{10, 10, "/now", "mistyped", "now"},
		{10, 10, "/Stations", "mistyped", "stations"},
		{10, 10, "/stationz@OasaBot", "mistyped", "stationz"},
		{10, 10, "/ia_key ACCESSKEY1 SECRETKEY1", "mistyped", "ia_key"},
		{10, -20, "/now@oasabot", "mistyped", "now"},
		{10, 10, "/timeline 1 2026-12-9", "timeline", "1:2026-12-9"},
		{10, 10, "/timeline", "mistyped", "timeline"},
		{10, 10, "/timeline 1 " + strings.Repeat("9", 200), "mistyped", "timeline"},
		// Not for this bot, not a command, or not allowed.
		{10, 10, "thanks", "", ""},
		{10, 10, "", "", ""},
		{10, 10, "/", "", ""},
		{10, 10, "/home/oasa/recordings", "", ""},
		{10, 10, "/stationz@otherbot", "", ""},
		{10, -20, "/stationz", "", ""},
		{11, 11, "/start_recording 1", "", ""},
		{99, -20, "/stationz@oasabot", "", ""},
	} {
		id++
		kind := "private"
		if test.chat < 0 {
			kind = "group"
		}
		status, _ := inbox.Accept(context.Background(), []byte(fmt.Sprintf(
			`{"update_id":%d,"message":{"message_id":5,"from":{"id":%d},"chat":{"id":%d,"type":%q},"text":%q}}`, id, test.user, test.chat, kind, test.text)))
		var command, words string
		if err := db.QueryRow(`SELECT command,argument FROM go_telegram_inbox WHERE update_id=?`, id).Scan(&command, &words); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if command != test.command || words != test.words || (status == http.StatusOK) != (test.command != "") {
			t.Errorf("%.60q from %d: %d, queued %q %q", test.text, test.user, status, command, words)
		}
	}
}

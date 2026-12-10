package telegram

import "testing"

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

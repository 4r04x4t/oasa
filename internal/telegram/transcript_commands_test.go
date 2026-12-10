package telegram

import "testing"

func TestTranscriptCommandParsing(t *testing.T) {
	for text, want := range map[string]string{
		"/transcribe 1 2026-01-01T12:00:00Z 2026-01-01T13:00:00Z": "transcribe",
		"/transcript tr-abcdefghijklmnopqrstuvwx":                 "transcript",
	} {
		command, _, ok := parseCommand(text, "")
		if !ok || command != want {
			t.Errorf("%q => %q %v", text, command, ok)
		}
	}
	for _, text := range []string{
		"/transcribe 1 2026-01-01T12:00:00Z 2026-01-01T16:00:01Z",
		"/transcribe 1 2026-01-01T13:00:00Z 2026-01-01T12:00:00Z",
		"/transcribe 01 2026-01-01T12:00:00Z 2026-01-01T13:00:00Z",
		"/transcribe 1 2026-01-01T12:00:00Z",
		"/transcript go-abc",
		"/transcript tr-short",
	} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("accepted %q", text)
		}
	}
	if inbox := (&Inbox{}); !inbox.adminOnly("transcribe") || inbox.adminOnly("transcript") {
		t.Fatal("transcribe must be admin-only and transcript readable")
	}
}

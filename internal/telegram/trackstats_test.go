package telegram

import (
	"strings"
	"testing"
)

func TestTrackStatsCommandParsing(t *testing.T) {
	for text, want := range map[string]string{
		"/top 1":              "1",
		"/top 12 30d":         "12 30d",
		"/top@oasa_bot 3 24h": "3 24h",
		"/plays 1 Queen":      "1 Queen",
		"/plays 2 Kovács Kati – Add már, uramisten (Radio Edit)": "2 Kovács Kati – Add már, uramisten (Radio Edit)",
	} {
		command, argument, ok := parseCommand(text, "oasa_bot")
		if !ok || argument != want || command != strings.Fields(strings.Split(text, "@")[0])[0][1:] {
			t.Errorf("%q => %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/top", "/top 0", "/top 01", "/top 1 1y", "/top 1 7d extra", "/plays 1", "/plays x Queen",
		"/plays 1 " + strings.Repeat("a", maxPlaysText+1), "/plays 1" + strings.Repeat(" a", 41), "/history 1 2 3 4 5"} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("accepted %q", text)
		}
	}
	if (&Inbox{}).adminOnly("top") || (&Inbox{}).adminOnly("plays") {
		t.Fatal("statistics commands are read-only")
	}
}

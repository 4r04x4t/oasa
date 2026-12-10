package telegram

import "testing"

func TestParseRefreshCommand(t *testing.T) {
	command, argument, ok := parseCommand("/refresh 3 2026-03-01", "")
	if !ok || command != "refresh" || argument != "3:2026-03-01" {
		t.Fatalf("refresh: %q %q %v", command, argument, ok)
	}
	for _, text := range []string{"/refresh 3", "/refresh 03 2026-03-01", "/refresh 3 2026-3-1", "/refresh 3 2026-03-01 x"} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("accepted %q", text)
		}
	}
	if !(&Inbox{}).adminOnly("refresh") {
		t.Fatal("/refresh must be admin-only")
	}
}

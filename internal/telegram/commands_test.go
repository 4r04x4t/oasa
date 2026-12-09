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

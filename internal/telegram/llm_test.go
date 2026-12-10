package telegram

import "testing"

func TestParseLLMCommands(t *testing.T) {
	job := "tr-abcdefghijklmnopqrstuvwx"
	cases := []struct{ text, name, argument string }{
		{"/summary 3", "summary", "3"},
		{"/summary@oasabot 3 2026-01-01", "summary", "3:2026-01-01"},
		{"/translate " + job + " en", "translate", job + ":en"},
		{"/ask 3 2026-01-01 Who was the guest in the morning show?", "ask", "3:2026-01-01 Who was the guest in the morning show?"},
	}
	for _, c := range cases {
		name, argument, ok := parseCommand(c.text, "oasabot")
		if !ok || name != c.name || argument != c.argument {
			t.Errorf("%q: %q %q %v", c.text, name, argument, ok)
		}
	}
	for _, bad := range []string{"/summary", "/summary x", "/summary 3 2026-02-30", "/translate tr-x en", "/translate " + job + " english",
		"/ask 3 2026-01-01", "/ask 3 2026-01-01 hi", "/ask 3 yesterday what happened", "/summary@otherbot 3"} {
		if _, _, ok := parseCommand(bad, "oasabot"); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	first, second, question, ok := ParseLLMArgument("ask", "3:2026-01-01 Who was there?")
	if !ok || first != "3" || second != "2026-01-01" || question != "Who was there?" {
		t.Fatalf("%q %q %q %v", first, second, question, ok)
	}
	if _, _, _, ok := ParseLLMArgument("summary", "3:2026-01-01 extra"); ok {
		t.Fatal("extra text accepted")
	}
}

func TestLLMCommandsAreAdminOnlyUnlessAllowed(t *testing.T) {
	inbox := &Inbox{}
	for _, command := range []string{"summary", "translate", "ask"} {
		if !inbox.adminOnly(command) {
			t.Errorf("%s open to users by default", command)
		}
	}
	inbox.LLMUsers = true
	for _, command := range []string{"summary", "translate", "ask"} {
		if inbox.adminOnly(command) {
			t.Errorf("%s admin-only with OASA_LLM_USERS", command)
		}
	}
}

package telegram

import "testing"

func TestObserverCommandSyntax(t *testing.T) {
	for text, want := range map[string]string{
		"/servers":                       "servers|",
		"/server 3":                      "server|3",
		"/server 3 2":                    "server|3:2",
		"/mount 12":                      "mount|12",
		"/observe https://radio.example": "observe|https://radio.example",
		"/unobserve 4":                   "unobserve|4",
	} {
		name, argument, ok := parseCommand(text, "")
		if !ok || name+"|"+argument != want {
			t.Errorf("%q: %q %q %v", text, name, argument, ok)
		}
	}
	for _, bad := range []string{"/servers 1", "/server", "/server 0", "/server 1 0", "/server x", "/mount", "/mount 01",
		"/observe", "/observe ftp://x", "/observe a b", "/unobserve -1"} {
		if _, _, ok := parseCommand(bad, ""); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if !(&Inbox{}).adminOnly("observe") || !(&Inbox{}).adminOnly("unobserve") || (&Inbox{}).adminOnly("servers") || (&Inbox{}).adminOnly("server") || (&Inbox{}).adminOnly("mount") {
		t.Fatal("admin commands")
	}
}

func TestObserverPagingButtons(t *testing.T) {
	buttons := navigationButtons("en", AcceptedUpdate{Command: "server", Argument: "3:2"})
	if len(buttons) != 1 || len(buttons[0]) != 2 || buttons[0][0].Data != "server:3:1" || buttons[0][1].Data != "server:3:3" {
		t.Fatalf("%+v", buttons)
	}
	if buttons := navigationButtons("en", AcceptedUpdate{Command: "server", Argument: "3"}); len(buttons[0]) != 1 || buttons[0][0].Text != "Next" {
		t.Fatalf("%+v", buttons)
	}
	if name, argument, ok := parseCallback("server:3:2"); !ok || name != "server" || argument != "3:2" {
		t.Fatalf("%q %q %v", name, argument, ok)
	}
	for _, bad := range []string{"server:x", "server:3:0", "observe:http://x", "unobserve:1"} {
		if _, _, ok := parseCallback(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

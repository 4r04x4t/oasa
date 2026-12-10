package telegram

import (
	"strings"
	"testing"
)

func TestSearchCommandParsing(t *testing.T) {
	for text, want := range map[string]string{
		"/search hírek":                "0 hírek",
		"/search reggeli hírek ma 3":   "3 reggeli hírek ma",
		"/search@bot   időjárás  ":     "0 időjárás",
		"/search 2026":                 "0 2026",
		"/search one two three four 5": "5 one two three four",
		"/search \"Apollo 11\"":        "0 Apollo 11",
		"/search \"Apollo 11\" 3":      "3 Apollo 11",
		"/search „hírek 2024”":         "0 hírek 2024",
	} {
		command, argument, ok := parseCommand(text, "bot")
		if !ok || command != "search" || argument != want {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
		station, query, valid := ParseSearchArgument(argument)
		if !valid || station < 0 || query == "" {
			t.Errorf("%q: stored argument %q invalid", text, argument)
		}
	}
	for _, text := range []string{"/search", "/search@other hírek", "/search " + strings.Repeat("a", 201), `/search "Apollo 11" x`, `/search ""`} {
		if _, _, ok := parseCommand(text, "bot"); ok {
			t.Errorf("accepted %q", text)
		}
	}
	if _, _, ok := ParseSearchArgument("x hírek"); ok {
		t.Error("invalid stored argument accepted")
	}
	for data, ok := range map[string]bool{
		"splay:1:1767268800":            true,
		"sclip:1:1767268800:1767268810": true,
		"sclip:1:1767268810:1767268800": false,
		"sclip:1:1767268800:1767318800": false,
		"splay:0:1767268800":            false,
		"splay:1:-5":                    false,
		"sclip:1:1767268800":            false,
	} {
		if _, _, got := parseCallback(data); got != ok {
			t.Errorf("%s: %v", data, got)
		}
	}
	inbox := &Inbox{}
	if !inbox.adminOnly("sclip") || inbox.adminOnly("splay") || inbox.adminOnly("search") {
		t.Fatal("only clips from search results need an admin")
	}
	if err := validateButtons([][]InlineButton{{{Text: "Clip 1", Data: "sclip:12:1767268800:1767268810"}, {Text: "Open 1", Data: "splay:12:1767268800"}}}); err != nil {
		t.Fatal(err)
	}
}

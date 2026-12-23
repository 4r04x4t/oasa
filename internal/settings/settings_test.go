package settings

import (
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
)

func TestDefinitions(t *testing.T) {
	seen := map[string]bool{}
	hungarian := i18n.Dictionary(i18n.Hungarian)
	for _, d := range Definitions {
		if seen[d.Key] {
			t.Errorf("%s defined twice", d.Key)
		}
		seen[d.Key] = true
		if d.Kind == Secret && !d.Sensitive {
			t.Errorf("%s: secrets must be sensitive", d.Key)
		}
		for _, text := range []string{d.Group, d.Label, d.Help} {
			if text != "" && hungarian[text] == "" {
				t.Errorf("%s: no Hungarian translation for %q", d.Key, text)
			}
		}
		if d.Kind == Choice && len(d.Choices) == 0 {
			t.Errorf("%s: choice without choices", d.Key)
		}
	}
}

func TestLookupPrecedence(t *testing.T) {
	env := map[string]string{"OASA_LANGUAGE": "hu", "OASA_STORAGE": "/env", "OASA_LISTEN": "127.0.0.1:9000"}
	get := Lookup(map[string]string{"OASA_LANGUAGE": "en", "OASA_STORAGE": "/saved", "OASA_TELEGRAM_TOKEN": ""},
		func(key string) string { return env[key] })
	if get("OASA_LANGUAGE") != "en" || get("OASA_STORAGE") != "/env" || get("OASA_LISTEN") != "127.0.0.1:9000" ||
		get("OASA_MAX_RECORDER_CPU") != "80" || get("OASA_TELEGRAM_TOKEN") != "" {
		t.Fatal("precedence: saved > environment > default, bootstrap from the environment only")
	}
	if _, ok := Clean("a\nb"); ok {
		t.Fatal("line breaks accepted")
	}
}

func TestBoolTextCoversTheSpellingsStartupAccepts(t *testing.T) {
	for value, want := range map[string]string{"1": "true", "t": "true", "TRUE": "true", "True": "true", "yes": "true", "true": "true",
		"0": "false", "F": "false", "False": "false", "no": "false", "false": "false", "": "", "sometimes": "sometimes"} {
		if got := BoolText(value); got != want {
			t.Errorf("BoolText(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestLockedSettings(t *testing.T) {
	env := map[string]string{"OASA_LOCKED_SETTINGS": "OASA_LISTEN, OASA_BACKEND_SECRET", "OASA_LISTEN": "127.0.0.1:8000"}
	get := Lookup(map[string]string{"OASA_LISTEN": "127.0.0.1:9999", "OASA_LANGUAGE": "hu"}, func(key string) string { return env[key] })
	if get("OASA_LISTEN") != "127.0.0.1:8000" || get("OASA_LANGUAGE") != "hu" {
		t.Fatal("locked settings must come from the environment only")
	}
	if !Locked(func(key string) string { return env[key] }, "OASA_BACKEND_SECRET") || Locked(func(key string) string { return env[key] }, "OASA_LANGUAGE") {
		t.Fatal("lock list")
	}
}

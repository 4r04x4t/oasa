package i18n

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

var (
	placeholder = regexp.MustCompile(`\{[A-Za-z0-9_]+\}`)
	verb        = regexp.MustCompile(`%(\[\d+\])?[-+# 0]*\d*(\.\d*)?(\[\d+\])?[a-zA-Z]`)
)

func names(pattern *regexp.Regexp, text string) []string {
	found := pattern.FindAllString(strings.ReplaceAll(text, "%%", ""), -1)
	sort.Strings(found)
	return found
}

// Every translation must keep the placeholders and fmt verbs of its English
// key, or formatting would mix up or drop values.
func TestTranslationsKeepPlaceholders(t *testing.T) {
	for key, value := range hungarian {
		if strings.TrimSpace(value) == "" {
			t.Errorf("empty translation for %q", key)
		}
		if a, b := names(placeholder, key), names(placeholder, value); strings.Join(a, ",") != strings.Join(b, ",") {
			t.Errorf("%q: placeholders %v vs %v", key, a, b)
		}
		// "{cpu}%" in interface templates is a percent sign, not a verb.
		plain := strings.NewReplacer("%%", "", "}%", "}")
		if a, b := len(verb.FindAllString(plain.Replace(key), -1)), len(verb.FindAllString(plain.Replace(value), -1)); a != b {
			t.Errorf("%q: %d fmt verbs vs %d", key, a, b)
		}
	}
}

func TestLookupAndFallback(t *testing.T) {
	if T(Hungarian, "Stations") != "Állomások" || T(English, "Stations") != "Stations" || T(Hungarian, "untranslated text") != "untranslated text" {
		t.Fatal("lookup")
	}
	if got := Tf(Hungarian, "Storage OK: %s free.", "3.0 GiB"); got != "Tárhely rendben: 3.0 GiB szabad." {
		t.Fatalf("Tf: %q", got)
	}
	for _, value := range []string{"", "en", "EN", " hu "} {
		if _, err := Parse(value); err != nil {
			t.Errorf("Parse(%q): %v", value, err)
		}
	}
	if _, err := Parse("de"); err == nil {
		t.Error("unsupported language accepted")
	}
}

// Stored messages embed values; their entries have {0}, {1}… in that place.
func TestMessageFillsTheValuesIn(t *testing.T) {
	for text, want := range map[string]string{
		"Workers AI refused the token (HTTP 401, code 10000); check that it has the Workers AI permission": "A Workers AI visszautasította a tokent (HTTP 401, kód: 10000); ellenőrizze, hogy megvan-e a Workers AI jogosultsága",
		"Stations":           "Állomások",
		"untranslated text":  "untranslated text",
		"HTTP error: 100% x": "HTTP-hiba: 100% x",
	} {
		if got := Message(Hungarian, text); got != want {
			t.Errorf("%q: %q", text, got)
		}
		if got := Message(English, text); got != text {
			t.Errorf("English %q: %q", text, got)
		}
	}
}

package i18n

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	placeholder = regexp.MustCompile(`\{[A-Za-z0-9_]+\}`)
	verb        = regexp.MustCompile(`%(\[\d+\])?([-+#0]*\d*(?:\.\d*)?)(\[\d+\])?([sdvqfgxt])`)
)

func names(text string) []string {
	found := placeholder.FindAllString(text, -1)
	slices.Sort(found)
	return found
}

// verbs lists the fmt verbs with the argument each one prints, so "%d … %s"
// for a "%s … %d" text is found while "%[2]d … %[1]s" is right.
func verbs(text string) []string {
	var out []string
	next := 1
	// "{cpu}%" in interface templates is a percent sign, not a verb.
	for _, m := range verb.FindAllStringSubmatch(strings.NewReplacer("%%", "", "}%", "}").Replace(text), -1) {
		if index := m[1] + m[3]; index != "" {
			fmt.Sscanf(index, "[%d]", &next)
		}
		out = append(out, fmt.Sprintf("%d:%s%s", next, m[2], m[4]))
		next++
	}
	slices.Sort(out)
	return out
}

// Every translation must keep the placeholders and fmt verbs of its English
// key, or formatting would mix up or drop values.
func TestTranslationsKeepPlaceholders(t *testing.T) {
	for _, language := range Languages[1:] {
		for key, value := range Dictionary(language.Code) {
			if strings.TrimSpace(value) == "" {
				t.Errorf("%s: empty translation for %q", language.Code, key)
			}
			if a, b := names(key), names(value); !slices.Equal(a, b) {
				t.Errorf("%s: %q: placeholders %v vs %v", language.Code, key, a, b)
			}
			if a, b := verbs(key), verbs(value); !slices.Equal(a, b) {
				t.Errorf("%s: %q: fmt verbs %v vs %v", language.Code, key, a, b)
			}
		}
	}
}

// Every language has exactly the texts of Hungarian, which other tests
// compare with the program and its web interface.
func TestEveryLanguageIsComplete(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if code, isJSON := strings.CutSuffix(entry.Name(), ".json"); isJSON && !slices.Contains(Codes(), code) {
			t.Errorf("%s is not in Languages", entry.Name())
		}
	}
	for _, language := range Languages[2:] {
		content, err := files.ReadFile(language.Code + ".json")
		if err != nil {
			t.Error(err)
			continue
		}
		dictionary := map[string]string{}
		if err := json.Unmarshal(content, &dictionary); err != nil {
			t.Errorf("%s: %v", language.Code, err)
			continue
		}
		if lines := bytes.Count(content, []byte("\n")) - 2; lines != len(dictionary) {
			t.Errorf("%s: %d lines but %d texts: a text is there twice, or one line has two", language.Code, lines, len(dictionary))
		}
		for key := range hungarian {
			if _, ok := dictionary[key]; !ok {
				t.Errorf("%s: no translation for %q", language.Code, key)
			}
		}
		for key := range dictionary {
			if _, ok := hungarian[key]; !ok {
				t.Errorf("%s: %q is not a text of the program", language.Code, key)
			}
		}
	}
}

func TestLookupAndFallback(t *testing.T) {
	if T(Hungarian, "Stations") != "Állomások" || T(English, "Stations") != "Stations" || T(Hungarian, "untranslated text") != "untranslated text" ||
		T("ru", "Stations") != "Станции" || T("xx", "Stations") != "Stations" {
		t.Fatal("lookup")
	}
	if got := Tf(Hungarian, "Storage OK: %s free.", "3.0 GiB"); got != "Tárhely rendben: 3.0 GiB szabad." {
		t.Fatalf("Tf: %q", got)
	}
	if got := Tf(Hungarian, "Delete the local files of day %s of station %d?", "2026-12-24", 5); got != "Törli a(z) 5. állomás 2026-12-24 napjának helyi fájljait?" {
		t.Fatalf("Tf with another order: %q", got)
	}
	for value, want := range map[string]string{"": "en", "en": "en", "EN": "en", " hu ": "hu", "De": "de", "uk": "uk"} {
		if got, err := Parse(value); err != nil || got != want {
			t.Errorf("Parse(%q): %q %v", value, got, err)
		}
	}
	if _, err := Parse("xx"); err == nil || !strings.Contains(err.Error(), "en, hu, cs") {
		t.Errorf("unsupported language: %v", err)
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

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

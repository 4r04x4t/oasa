package epg

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDecodePageCharsets(t *testing.T) {
	for name, table := range pageCharsets {
		if n := utf8.RuneCountInString(table); n != 128 && n != 96 {
			t.Errorf("%s has %d characters", name, n)
		}
	}
	for _, c := range []struct{ name, charset, body, want string }{
		{"header", "ISO-8859-2", "D\xe9li h\xedrek \xf5", "Déli hírek ő"},
		{"header, windows-1250", "windows-1250", "\x84\x8aipka\x93 \xfb", "„Šipka“ ű"},
		{"header, latin 1", "iso-8859-1", "Caf\xe9 \x80", "Café €"},
		{"meta charset", "", `<meta charset="windows-1251">` + "\xcd\xee\xe2\xee\xf1\xf2\xe8", `<meta charset="windows-1251">Новости`},
		{"meta http-equiv", "", `<META http-equiv="Content-Type" content="text/html; charset=iso-8859-2">` + "\xf5",
			`<META http-equiv="Content-Type" content="text/html; charset=iso-8859-2">ő`},
		{"the header wins", "iso-8859-2", `<meta charset="windows-1251">` + "\xf5", `<meta charset="windows-1251">ő`},
		// Servers announce a default charset for pages that are UTF-8.
		{"UTF-8 declared as Latin 1", "iso-8859-1", "Déli hírek ő", "Déli hírek ő"},
		// Nothing is guessed; CleanText drops the invalid byte as before.
		{"undeclared", "", "D\xe9li", "D\xe9li"},
		{"damaged UTF-8", "utf-8", "Déli h\xc3", "Déli h\xc3"},
		{"damaged UTF-8 declared as Latin 1", "iso-8859-1", `<meta charset="utf-8">Déli hírek` + "\xc5...", `<meta charset="utf-8">Déli hírek` + "\xc5..."},
		// These bytes of a windows-1251 page happen to be valid UTF-8.
		{"some valid pairs", "windows-1251", "\xcc\xb2\xd1\xd2\xce \xea\xe8\xbf\xe2", "МІСТО київ"},
	} {
		if got, err := DecodePage([]byte(c.body), c.charset); err != nil || string(got) != c.want {
			t.Errorf("%s: %q %v, want %q", c.name, got, err, c.want)
		}
	}
	body := "\xc1\xe8 A"
	if got, err := DecodePage([]byte(body), "ISO-8859-7"); err == nil || !strings.Contains(err.Error(), "iso-8859-7") || string(got) != body {
		t.Errorf("unsupported charset: %q %v", got, err)
	}
}

package useragent

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	mozilla := "Mozilla/5.0 (X11; Linux x86_64; rv:128.0) Gecko/20100101 Firefox/128.0"
	accepted := map[string]string{
		"":                          "",
		"  ":                        "",
		"VLC/3.0.20 LibVLC/3.0.20":  "VLC/3.0.20 LibVLC/3.0.20",
		"  VLC/3.0.20 LibVLC/3.0  ": "VLC/3.0.20 LibVLC/3.0",
		mozilla:                     mozilla,
		"-leading-dash":             "-leading-dash",
		strings.Repeat("a", 256):    strings.Repeat("a", 256),
		" a  b ":                    "a  b",
	}
	for in, want := range accepted {
		got, err := Normalize(in)
		if err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, err, want)
		}
		if !Valid(got) {
			t.Errorf("Valid(%q) = false", got)
		}
	}
	rejected := []string{
		strings.Repeat("a", 257),
		"a\r\nX-Injected: 1",
		"a\nb",
		"a\tb",
		"\x00",
		"\x7f",
		"Böngésző/1.0",
		"a\xffb",
		" " + strings.Repeat("a", 257) + " ",
	}
	for _, in := range rejected {
		got, err := Normalize(in)
		if !errors.Is(err, ErrInvalid) || got != "" {
			t.Errorf("Normalize(%q) = %q, %v; want ErrInvalid", in, got, err)
		}
		if err != nil && strings.Contains(err.Error(), in) && in != "" {
			t.Errorf("error echoes the value: %v", err)
		}
	}
	// Surrounding spaces do not count towards the limit.
	if got, err := Normalize("  " + strings.Repeat("b", 256) + "  "); err != nil || len(got) != 256 {
		t.Errorf("trimmed 256 bytes: %d %v", len(got), err)
	}
	if Valid("a\rb") || !Valid("") {
		t.Error("Valid disagrees with Normalize")
	}
}

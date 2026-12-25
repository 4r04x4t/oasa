package metadata

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxTitleBytes caps a stored title, in bytes of UTF-8.
const MaxTitleBytes = 1000

// cp1252 maps the bytes 0x80–0x9F of Windows-1252; zero marks the five
// bytes Windows-1252 leaves undefined, which fall back to Latin-1 (where
// they are C1 control characters and are removed).
var cp1252 = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021, 0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014, 0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

// DecodeText turns title bytes into clean text: DecodeBytes, then CleanText,
// which removes NULs and other control characters.
func DecodeText(b []byte) string { return CleanText(DecodeBytes(b)) }

// DecodeBytes returns title bytes as UTF-8 without cleaning them. Valid UTF-8
// is kept as it is, and UTF-8 that a server cut inside its last character
// loses only that character; anything else is read as Windows-1252, with
// Latin-1 for the bytes Windows-1252 does not define. An accented letter
// never becomes U+FFFD this way.
func DecodeBytes(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	for n := 1; n <= 3 && n < len(b); n++ {
		head, tail := b[:len(b)-n], b[len(b)-n:]
		if !utf8.RuneStart(tail[0]) {
			continue
		}
		// Only text with another UTF-8 character counts as cut: a lone byte
		// at the end is a Windows-1252 letter ("Beyoncé").
		if !utf8.FullRune(tail) && utf8.Valid(head) && utf8.RuneCount(head) < len(head) {
			return string(head)
		}
		break
	}
	var sb strings.Builder
	sb.Grow(len(b) + len(b)/2)
	for _, c := range b {
		switch {
		case c < 0x80:
			sb.WriteByte(c)
		case c < 0xA0 && cp1252[c-0x80] != 0:
			sb.WriteRune(cp1252[c-0x80])
		default:
			sb.WriteRune(rune(c)) // Latin-1
		}
	}
	return sb.String()
}

// CleanText makes a title safe for a one-line-per-entry text file: tabs,
// carriage returns and line breaks become spaces, other control characters
// (NUL padding included) are removed, invalid UTF-8 is dropped, surrounding
// space is trimmed and the result is cut to MaxTitleBytes on a character
// boundary.
func CleanText(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\r' || r == '\n' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029:
			return ' '
		case unicode.IsControl(r) || r == 0xFEFF:
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	return capBytes(s, MaxTitleBytes)
}

// capBytes cuts s to at most n bytes without splitting a character.
func capBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.TrimSpace(s)
}

// isBlank reports whether a title carries no information: empty, or only
// punctuation and spaces (" - ", "-", "..."), as stations send during ads
// and station IDs. Such a title is stored as an explicit "no title" entry.
func isBlank(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// Title orders of a station.
const (
	OrderArtistTitle = "artist-title"
	OrderTitleArtist = "title-artist"
	OrderAuto        = "auto"
)

// ValidOrder reports whether order is a known title order ("" is the
// default, artist-title).
func ValidOrder(order string) bool {
	switch order {
	case "", OrderArtistTitle, OrderTitleArtist, OrderAuto:
		return true
	}
	return false
}

// splitParts splits raw on its " - " separator when that is unambiguous:
// exactly one separator with text on both sides.
func splitParts(raw string) (string, string, bool) {
	first, second, found := strings.Cut(raw, " - ")
	if !found || strings.Contains(second, " - ") {
		return "", "", false
	}
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	if first == "" || second == "" {
		return "", "", false
	}
	return first, second, true
}

// SplitTitle returns the artist and title of raw in the given order. When
// the split is ambiguous the whole text is the title. "auto" reads the
// text as artist-title; the change rules correct it when the source sends
// the same song in the other order too.
func SplitTitle(raw, order string) (artist, title string) {
	first, second, ok := splitParts(raw)
	if !ok {
		return "", raw
	}
	if order == OrderTitleArtist {
		return second, first
	}
	return first, second
}

// upperCase reports whether s has letters and none of them is lower case.
func upperCase(s string) bool {
	letters := false
	for _, r := range s {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsLetter(r) {
			letters = true
		}
	}
	return letters
}

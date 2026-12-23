// Package trackstats computes how often the same track is played on a
// station, from the stored metadata changes (titles). Normalisation is used
// for counting only; the raw text is never changed.
package trackstats

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits of the per-station options.
const (
	MaxIgnorePatterns   = 20
	MaxIgnorePatternLen = 200
	DefaultMinLength    = 60 * time.Second
	MaxMinLength        = time.Hour
	// version changes when normalisation changes (including SplitHook and
	// NoTitleHook), so cached days are rebuilt. 2: NFC for every plane.
	// 3: metadata-dynamics columns (artist/title split, no_title, ignored,
	// durations) and the title order. 4: plays end at gaps in the title
	// connection.
	version = "4"
)

// ErrInvalidIgnore is returned for an ignore list that is too long or has a
// pattern that does not compile.
var ErrInvalidIgnore = errors.New("invalid ignore list")

// Options are a station's counting rules.
type Options struct {
	// StripQualifiers removes trailing "(Radio Edit)", "[Clean]",
	// "- Remastered 2011" and similar from titles.
	StripQualifiers bool
	// MinLength excludes shorter plays; it also filters flapping.
	MinLength time.Duration
	// Ignore are case-insensitive regular expressions matched against the
	// raw text (after NFC); a match excludes the entry.
	// This is the statistics' own list (track_stats_ignore).
	Ignore []string
	ignore []*regexp.Regexp
	// TitleIgnore is the station's title ignore list (title_ignore), read
	// only: the recorder marks matching rows as ignored when they are
	// stored, and the statistics also leave out older rows that match it.
	// Patterns that do not compile are skipped, never an error.
	TitleIgnore []string
	// Order is the station's title order (title_order), used to split rows
	// stored without an artist/title split.
	Order string
}

// DefaultOptions are the options of a station that has none saved.
func DefaultOptions() Options {
	return Options{StripQualifiers: true, MinLength: DefaultMinLength}
}

// CleanIgnore trims the patterns, drops empty ones and validates the rest.
func CleanIgnore(patterns []string) ([]string, error) {
	var out []string
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(p) > MaxIgnorePatternLen || !utf8.ValidString(p) || strings.ContainsAny(p, "\r\n\x00") {
			return nil, ErrInvalidIgnore
		}
		if _, err := regexp.Compile("(?i)" + p); err != nil {
			return nil, ErrInvalidIgnore
		}
		out = append(out, p)
	}
	if len(out) > MaxIgnorePatterns {
		return nil, ErrInvalidIgnore
	}
	return out, nil
}

// Prepare validates and compiles the options. RE2 regular expressions run
// in linear time, so user patterns cannot stall the server.
func (o *Options) Prepare() error {
	if o.MinLength < 0 || o.MinLength > MaxMinLength {
		return errors.New("invalid minimum length")
	}
	patterns, err := CleanIgnore(o.Ignore)
	if err != nil {
		return err
	}
	o.Ignore = patterns
	o.ignore = o.ignore[:0]
	for _, p := range patterns {
		o.ignore = append(o.ignore, regexp.MustCompile("(?i)"+p))
	}
	var titles []string
	for _, p := range o.TitleIgnore {
		if p = strings.TrimSpace(p); p == "" || len(titles) == MaxIgnorePatterns {
			continue
		}
		if re, err := regexp.Compile("(?i)" + p); err == nil {
			titles = append(titles, p)
			o.ignore = append(o.ignore, re)
		}
	}
	o.TitleIgnore = titles
	return nil
}

// hash identifies the options in cached days.
func (o Options) hash() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("v%s|%s|%t|%d|%q|%q|%s", version, unicodeVersion, o.StripQualifiers, o.MinLength/time.Second, o.Ignore, o.TitleIgnore, o.Order)))
	return hex.EncodeToString(sum[:8])
}

// ignored reports whether the raw text matches the ignore list.
func (o Options) ignored(raw string) bool {
	for _, re := range o.ignore {
		if re.MatchString(raw) {
			return true
		}
	}
	return false
}

var dashes = strings.NewReplacer(
	"‐", "-", "‑", "-", "‒", "-", "–", "-", "—", "-", "―", "-", "−", "-", "﹘", "-", "﹣", "-", "－", "-",
	"‘", "'", "’", "'", "ʼ", "'", "′", "'",
)

// Normalize prepares text for counting: NFC, unified dashes and
// apostrophes, collapsed whitespace and case folding.
func Normalize(text string) string {
	text = dashes.Replace(nfc(strings.ToValidUTF8(text, "�")))
	var b strings.Builder
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		writeFolded(&b, r)
	}
	return b.String()
}

// writeFolded writes the case-folded form of r: the lower case of its upper
// case, so final sigma and similar letters fold together; ß folds to ss.
func writeFolded(b *strings.Builder, r rune) {
	switch r {
	case 'ß', 'ẞ':
		b.WriteString("ss")
		return
	}
	b.WriteRune(unicode.ToLower(unicode.ToUpper(r)))
}

// split returns artist and title split on the first " - " when both sides
// are non-empty; otherwise the whole text is the title.
func split(text string) (string, string) {
	if artist, title, ok := strings.Cut(text, " - "); ok {
		artist, title = strings.TrimSpace(artist), strings.TrimSpace(title)
		if artist != "" && title != "" {
			return artist, title
		}
	}
	return "", strings.TrimSpace(text)
}

// SplitHook splits a change into display artist and title. The artist and
// title columns stored by metadata-dynamics win whenever the title is set:
// they already follow the station's title order, and an ambiguous text
// (no or more than one " - ") is stored as a title without artist. Rows
// without them (from before metadata-dynamics) split the raw text on the
// first " - " after unifying dashes, in the station's title order.
var SplitHook = func(raw, artist, title, order string) (string, string) {
	if strings.TrimSpace(title) != "" {
		return strings.TrimSpace(artist), strings.TrimSpace(title)
	}
	a, t := split(collapse(dashes.Replace(raw)))
	if order == OrderTitleArtist && a != "" {
		a, t = t, a
	}
	return a, t
}

// OrderTitleArtist is the title order of stations that send "Title -
// Artist" (go_station_options.title_order).
const OrderTitleArtist = "title-artist"

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// NoTitleHook reports whether a change is a "no title" entry, which ends the
// previous track and is never counted. metadata-dynamics marks blanks with
// no_title (Change.NoTitle); this also catches older rows and placeholder
// texts such as "n/a".
var NoTitleHook = func(normalized string) bool {
	switch normalized {
	case "", "-", "no title", "notitle", "n/a", "untitled":
		return true
	}
	for _, r := range normalized {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return false
		}
	}
	return true
}

const qualifierWords = `(?:(?:\d{4} )?(?:digital(?:ly)? )?remaster(?:ed)?(?: \d{4})?(?: (?:version|edition|mix))?|` +
	`(?:radio|single|album|short) (?:edit|version|mix)|edit|clean(?: version| edit)?|explicit(?: version)?|dirty|` +
	`original (?:version|mix)|(?:mono|stereo)(?: version| mix)?)`

var qualifier = regexp.MustCompile(`\s*(?:\(` + qualifierWords + `\)|\[` + qualifierWords + `\]| - ` + qualifierWords + `)$`)

// stripQualifiers removes trailing qualifiers from normalised text, so
// "song (radio edit) [clean]" counts as "song".
func stripQualifiers(text string) string {
	for {
		stripped := qualifier.ReplaceAllString(text, "")
		if stripped == text || stripped == "" {
			return text
		}
		text = stripped
	}
}

// Track is a change prepared for counting.
type Track struct {
	// Key identifies the track: "artist - title" or the title alone, both
	// normalised.
	Key       string
	ArtistKey string
	// Artist and Title are the display text, from the raw text.
	Artist string
	Title  string
}

// Identify returns the counting identity of a change, or ok=false when the
// change is not counted (blank, "no title" or ignored).
func (o Options) Identify(raw, artist, title string) (Track, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || o.ignored(nfc(strings.ToValidUTF8(raw, "�"))) {
		return Track{}, false
	}
	if NoTitleHook(Normalize(raw)) {
		return Track{}, false
	}
	displayArtist, displayTitle := SplitHook(raw, artist, title, o.Order)
	artistKey, titleKey := Normalize(displayArtist), Normalize(displayTitle)
	if o.StripQualifiers {
		titleKey = stripQualifiers(titleKey)
	}
	if NoTitleHook(titleKey) {
		return Track{}, false
	}
	key := titleKey
	if artistKey != "" {
		key = artistKey + " - " + titleKey
	}
	return Track{Key: key, ArtistKey: artistKey, Artist: displayArtist, Title: displayTitle}, true
}

// KeyFor normalises a search text as Identify would.
func (o Options) KeyFor(text string) string {
	artist, title := split(collapse(dashes.Replace(text)))
	titleKey := Normalize(title)
	if o.StripQualifiers {
		titleKey = stripQualifiers(titleKey)
	}
	if artist == "" {
		return titleKey
	}
	return Normalize(artist) + " - " + titleKey
}

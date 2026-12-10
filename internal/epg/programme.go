// Package epg parses programme guides (EPG) from station web pages
// (schema.org JSON-LD and simple extraction rules), iCalendar feeds, XMLTV
// files and observed stream titles. It contains only pure parsers and
// normalisation: no network and no database access, so every format can be
// tested with fixtures.
package epg

import (
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits applied by Normalize.
const (
	MaxProgrammes  = 5000
	MaxDuration    = 24 * time.Hour
	maxTitle       = 300
	maxSubtitle    = 300
	maxDescription = 2000
	maxCategory    = 100
	maxURL         = 2048
	// missingEndCap bounds an end taken from the next start; the last
	// programme without an end gets lastEndGuess.
	missingEndCap = 4 * time.Hour
	lastEndGuess  = time.Hour
)

// Programme is one broadcast (an "adás" in the Hungarian interface).
type Programme struct {
	ID, SourceID                                            int64
	ExternalID, Title, Subtitle, Description, Category, URL string
	Start, End                                              time.Time
	// EndEstimated is set when the end was not announced or observed.
	EndEstimated bool
	// Observed programmes are derived from stream titles or ID3 tags;
	// others are announced by the broadcaster.
	Observed                bool
	Priority                int
	SourceKind, SourceLabel string
}

// Window is the time range a refresh keeps programmes for.
type Window struct{ From, To time.Time }

func (w Window) zero() bool { return w.From.IsZero() && w.To.IsZero() }

// overlaps reports whether [start, end) meets the window.
func (w Window) overlaps(start, end time.Time) bool {
	if w.zero() {
		return true
	}
	return end.After(w.From) && start.Before(w.To)
}

var tagPattern = regexp.MustCompile(`<[^>]*>`)

// CleanText makes text safe to store: valid UTF-8, control characters
// turned into spaces, whitespace collapsed, at most limit runes.
func CleanText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "")
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	if utf8.RuneCountInString(value) > limit {
		value = strings.TrimSpace(string([]rune(value)[:limit]))
	}
	return value
}

// htmlText strips tags, decodes entities and collapses whitespace.
func htmlText(value string, limit int) string {
	return CleanText(html.UnescapeString(tagPattern.ReplaceAllString(value, " ")), limit)
}

// cleanURL keeps only http(s) URLs of at most 2048 bytes without
// credentials.
func cleanURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxURL {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return u.String()
}

// Normalize sanitises and limits the text fields, drops programmes without
// a title, with end <= start or longer than 24 hours, keeps only those
// overlapping w (a zero window keeps all), sorts by start, fills a missing
// end from the next start (estimated, at most 4 hours; the last one gets one
// hour), removes duplicate external IDs and keeps at most 5000.
func Normalize(list []Programme, w Window) []Programme {
	clean := make([]Programme, 0, len(list))
	for _, p := range list {
		p.Title = CleanText(p.Title, maxTitle)
		p.Subtitle = CleanText(p.Subtitle, maxSubtitle)
		p.Description = CleanText(p.Description, maxDescription)
		p.Category = CleanText(p.Category, maxCategory)
		p.URL = cleanURL(p.URL)
		p.ExternalID = CleanText(p.ExternalID, 512)
		if p.Title == "" || p.Start.IsZero() {
			continue
		}
		p.Start = p.Start.UTC()
		if !p.End.IsZero() {
			p.End = p.End.UTC()
		}
		clean = append(clean, p)
	}
	sort.SliceStable(clean, func(i, j int) bool { return clean[i].Start.Before(clean[j].Start) })
	for i := range clean {
		if !clean[i].End.IsZero() {
			continue
		}
		end := clean[i].Start.Add(lastEndGuess)
		for j := i + 1; j < len(clean); j++ {
			if clean[j].Start.After(clean[i].Start) {
				end = clean[j].Start
				if end.Sub(clean[i].Start) > missingEndCap {
					end = clean[i].Start.Add(missingEndCap)
				}
				break
			}
		}
		clean[i].End, clean[i].EndEstimated = end, true
	}
	seen := make(map[string]bool, len(clean))
	out := make([]Programme, 0, len(clean))
	for _, p := range clean {
		if !p.End.After(p.Start) || p.End.Sub(p.Start) > MaxDuration || !w.overlaps(p.Start, p.End) {
			continue
		}
		if p.ExternalID == "" {
			p.ExternalID = "s:" + strconv.FormatInt(p.Start.Unix(), 10)
		}
		if seen[p.ExternalID] {
			continue
		}
		seen[p.ExternalID] = true
		out = append(out, p)
		if len(out) == MaxProgrammes {
			break
		}
	}
	return out
}

// Merge combines programmes of several sources: candidates are taken in
// (priority, start) order, lower priority numbers first, and a candidate is
// dropped when more than half of its duration overlaps programmes already
// accepted. The result is sorted by start.
func Merge(list []Programme) []Programme {
	candidates := append([]Programme(nil), list...)
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		return candidates[i].Start.Before(candidates[j].Start)
	})
	var accepted []Programme
	for _, c := range candidates {
		length := c.End.Sub(c.Start)
		if length <= 0 {
			continue
		}
		if overlapLength(accepted, c.Start, c.End)*2 > length {
			continue
		}
		accepted = append(accepted, c)
	}
	sort.SliceStable(accepted, func(i, j int) bool {
		if !accepted[i].Start.Equal(accepted[j].Start) {
			return accepted[i].Start.Before(accepted[j].Start)
		}
		return accepted[i].Priority < accepted[j].Priority
	})
	return accepted
}

// overlapLength is the length of the union of the parts of list that fall
// inside [start, end).
func overlapLength(list []Programme, start, end time.Time) time.Duration {
	type interval struct{ a, b time.Time }
	var parts []interval
	for _, p := range list {
		a, b := p.Start, p.End
		if a.Before(start) {
			a = start
		}
		if b.After(end) {
			b = end
		}
		if b.After(a) {
			parts = append(parts, interval{a, b})
		}
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].a.Before(parts[j].a) })
	var total time.Duration
	var cursor time.Time
	for _, part := range parts {
		if part.a.Before(cursor) {
			part.a = cursor
		}
		if part.b.After(part.a) {
			total += part.b.Sub(part.a)
			cursor = part.b
		}
	}
	return total
}

var datePlaceholder = regexp.MustCompile(`\{date(?::([0-9./_-]{1,32}))?\}`)

// HasDatePlaceholder reports whether raw contains {date} or {date:LAYOUT}.
func HasDatePlaceholder(raw string) bool { return datePlaceholder.MatchString(raw) }

// ExpandURL replaces {date} (2006-01-02) and {date:LAYOUT} with the day's
// date. LAYOUT is a Go layout made of digits and . / _ - only. ok is false
// when raw has no placeholder.
func ExpandURL(raw string, day time.Time) (string, bool) {
	if !datePlaceholder.MatchString(raw) {
		return raw, false
	}
	return datePlaceholder.ReplaceAllStringFunc(raw, func(match string) string {
		layout := "2006-01-02"
		if sub := datePlaceholder.FindStringSubmatch(match); sub[1] != "" {
			layout = sub[1]
		}
		return url.PathEscape(day.Format(layout))
	}), true
}

// ErrNoProgrammes is returned by parsers that found nothing usable.
var ErrNoProgrammes = errors.New("no programmes were found")

// ParseLocalTime reads value with a Go layout. A clock-only layout (no
// year) is placed on day's calendar date; times without an offset are in
// loc. A wall time that does not exist because of a clock change is
// normalised by time.Date.
func ParseLocalTime(value, layout string, day time.Time, loc *time.Location) (time.Time, error) {
	t, _, err := parseLocal(value, layout, day, loc)
	return t, err
}

// parseLocal is ParseLocalTime that also reports whether the layout had no
// date, so callers can roll clock times over midnight.
func parseLocal(value, layout string, day time.Time, loc *time.Location) (time.Time, bool, error) {
	if loc == nil {
		loc = time.UTC
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false, errors.New("empty time")
	}
	parsed, err := time.ParseInLocation(layout, value, loc)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("time %q does not match the layout", CleanText(value, 40))
	}
	if parsed.Year() != 0 {
		return parsed, false, nil
	}
	return time.Date(day.Year(), day.Month(), day.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), parsed.Nanosecond(), loc), true, nil
}

var isoDuration = regexp.MustCompile(`^P(?:(\d{1,4})W)?(?:(\d{1,4})D)?(?:T(?:(\d{1,4})H)?(?:(\d{1,5})M)?(?:(\d{1,6}(?:\.\d{1,9})?)S)?)?$`)

// parseDuration reads an ISO 8601 duration such as PT1H30M, P1D or P1W.
func parseDuration(value string) (time.Duration, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	m := isoDuration.FindStringSubmatch(value)
	if m == nil || value == "P" || strings.HasSuffix(value, "T") {
		return 0, false
	}
	var total time.Duration
	units := []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour, time.Minute}
	for i, unit := range units {
		if m[i+1] != "" {
			n, _ := strconv.Atoi(m[i+1])
			total += time.Duration(n) * unit
		}
	}
	if m[5] != "" {
		seconds, err := strconv.ParseFloat(m[5], 64)
		if err != nil {
			return 0, false
		}
		total += time.Duration(seconds * float64(time.Second))
	}
	return total, total > 0
}

package epg

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	maxICSBytes       = 4 << 20
	maxOccurrences    = 1000
	maxRecurrenceIter = 100000
)

// ErrTooLarge is returned for input over a parser's size limit.
var ErrTooLarge = errors.New("the data is too large")

type icsProp struct {
	name   string
	params map[string]string
	value  string
}

type icsEvent struct {
	props []icsProp
}

func (e icsEvent) get(name string) (icsProp, bool) {
	for _, p := range e.props {
		if p.name == name {
			return p, true
		}
	}
	return icsProp{}, false
}

func (e icsEvent) all(name string) []icsProp {
	var out []icsProp
	for _, p := range e.props {
		if p.name == name {
			out = append(out, p)
		}
	}
	return out
}

// unfoldICS joins folded lines (a line break followed by a space or tab).
func unfoldICS(data string) []string {
	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(data, "\r", "\n")
	data = strings.ReplaceAll(data, "\n ", "")
	data = strings.ReplaceAll(data, "\n\t", "")
	return strings.Split(data, "\n")
}

// parseICSLine splits NAME;PARAM=VALUE:VALUE, respecting quoted parameter
// values.
func parseICSLine(line string) (icsProp, bool) {
	inQuote := false
	colon := -1
	for i, r := range line {
		if r == '"' {
			inQuote = !inQuote
		}
		if r == ':' && !inQuote {
			colon = i
			break
		}
	}
	if colon <= 0 {
		return icsProp{}, false
	}
	head, value := line[:colon], line[colon+1:]
	parts := splitOutsideQuotes(head, ';')
	prop := icsProp{name: strings.ToUpper(strings.TrimSpace(parts[0])), params: map[string]string{}, value: value}
	for _, part := range parts[1:] {
		key, val, ok := strings.Cut(part, "=")
		if ok {
			prop.params[strings.ToUpper(strings.TrimSpace(key))] = strings.Trim(strings.TrimSpace(val), `"`)
		}
	}
	return prop, true
}

func splitOutsideQuotes(s string, sep rune) []string {
	var parts []string
	inQuote := false
	start := 0
	for i, r := range s {
		if r == '"' {
			inQuote = !inQuote
		}
		if r == sep && !inQuote {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	return append(parts, s[start:])
}

// unescapeICS undoes RFC 5545 text escaping.
func unescapeICS(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\\' && i+1 < len(value) {
			i++
			switch value[i] {
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte(value[i])
			}
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// icsTime reads a DATE-TIME value: UTC with Z, else in the TZID zone, else
// floating in loc. allDay is true for DATE values.
func icsTime(prop icsProp, loc *time.Location) (t time.Time, allDay bool, err error) {
	value := strings.TrimSpace(prop.value)
	if strings.EqualFold(prop.params["VALUE"], "DATE") || len(value) == 8 {
		return time.Time{}, true, nil
	}
	zone := loc
	if name := prop.params["TZID"]; name != "" {
		if l := LoadZone(strings.TrimPrefix(name, "/")); l != nil {
			zone = l
		}
	}
	return parseICSValue(value, zone)
}

func parseICSValue(value string, zone *time.Location) (time.Time, bool, error) {
	if len(value) == 8 {
		return time.Time{}, true, nil
	}
	if strings.HasSuffix(value, "Z") {
		t, err := time.Parse("20060102T150405Z", value)
		return t, false, err
	}
	t, err := time.ParseInLocation("20060102T150405", value, zone)
	return t, false, err
}

type recurrence struct {
	freq     string
	interval int
	byDay    []time.Weekday
	count    int
	until    time.Time
}

var weekdayCodes = map[string]time.Weekday{"SU": time.Sunday, "MO": time.Monday, "TU": time.Tuesday, "WE": time.Wednesday,
	"TH": time.Thursday, "FR": time.Friday, "SA": time.Saturday}

// parseRRule accepts FREQ=DAILY|WEEKLY with INTERVAL, BYDAY (plain days),
// COUNT, UNTIL and WKST; anything else is unsupported.
func parseRRule(value string, zone *time.Location) (recurrence, bool) {
	r := recurrence{interval: 1}
	for _, part := range strings.Split(value, ";") {
		key, val, ok := strings.Cut(part, "=")
		if !ok {
			return r, false
		}
		val = strings.ToUpper(strings.TrimSpace(val))
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "FREQ":
			if val != "DAILY" && val != "WEEKLY" {
				return r, false
			}
			r.freq = val
		case "INTERVAL":
			n, err := strconv.Atoi(val)
			if err != nil || n < 1 || n > 1000 {
				return r, false
			}
			r.interval = n
		case "COUNT":
			n, err := strconv.Atoi(val)
			if err != nil || n < 1 {
				return r, false
			}
			r.count = n
		case "UNTIL":
			t, _, err := parseICSValue(val, zone)
			if len(val) == 8 {
				d, derr := time.ParseInLocation("20060102", val, zone)
				t, err = d.Add(24*time.Hour-time.Second), derr
			}
			if err != nil {
				return r, false
			}
			r.until = t
		case "BYDAY":
			for _, code := range strings.Split(val, ",") {
				day, ok := weekdayCodes[strings.TrimSpace(code)]
				if !ok {
					return r, false
				}
				r.byDay = append(r.byDay, day)
			}
		case "WKST":
			if _, ok := weekdayCodes[val]; !ok {
				return r, false
			}
		default:
			return r, false
		}
	}
	return r, r.freq != ""
}

// ParseICS reads VEVENTs of an iCalendar feed: DTSTART, DTEND or DURATION,
// SUMMARY, DESCRIPTION, UID, URL and CATEGORIES. TZID names are loaded with
// the time zone database (VTIMEZONE blocks are ignored); floating times are
// in loc; all-day events are skipped. DAILY and WEEKLY RRULEs with
// INTERVAL, BYDAY, COUNT, UNTIL and EXDATE are expanded inside w, at most
// 1000 occurrences; other rules keep only the first occurrence and are
// reported in the warnings.
func ParseICS(data []byte, loc *time.Location, w Window) ([]Programme, []string, error) {
	if len(data) > maxICSBytes {
		return nil, nil, ErrTooLarge
	}
	if loc == nil {
		loc = time.UTC
	}
	var events []icsEvent
	var current *icsEvent
	depth := 0
	for _, line := range unfoldICS(string(data)) {
		line = strings.TrimRight(line, " \t")
		if line == "" {
			continue
		}
		upper := strings.ToUpper(line)
		switch {
		case upper == "BEGIN:VEVENT":
			current, depth = &icsEvent{}, 1
			continue
		case current != nil && strings.HasPrefix(upper, "BEGIN:"):
			depth++
			continue
		case current != nil && upper == "END:VEVENT" && depth == 1:
			events = append(events, *current)
			current, depth = nil, 0
			continue
		case current != nil && strings.HasPrefix(upper, "END:"):
			depth--
			continue
		}
		if current == nil || depth != 1 {
			continue
		}
		if prop, ok := parseICSLine(line); ok && len(current.props) < 200 {
			current.props = append(current.props, prop)
		}
	}
	// Occurrences replaced by RECURRENCE-ID events are not expanded again.
	overridden := map[string]map[int64]bool{}
	for _, e := range events {
		rid, ok := e.get("RECURRENCE-ID")
		uid, hasUID := e.get("UID")
		if !ok || !hasUID {
			continue
		}
		if t, allDay, err := icsTime(rid, loc); err == nil && !allDay {
			if overridden[uid.value] == nil {
				overridden[uid.value] = map[int64]bool{}
			}
			overridden[uid.value][t.Unix()] = true
		}
	}
	var out []Programme
	unsupported, capped := 0, false
	for _, e := range events {
		startProp, ok := e.get("DTSTART")
		if !ok {
			continue
		}
		start, allDay, err := icsTime(startProp, loc)
		if err != nil || allDay {
			continue
		}
		zone := start.Location()
		var length time.Duration
		if endProp, ok := e.get("DTEND"); ok {
			end, endAllDay, err := icsTime(endProp, loc)
			if err != nil || endAllDay {
				continue
			}
			length = end.Sub(start)
		} else if durProp, ok := e.get("DURATION"); ok {
			d, ok := parseDuration(strings.TrimPrefix(strings.TrimSpace(durProp.value), "+"))
			if !ok {
				continue
			}
			length = d
		}
		base := Programme{}
		if p, ok := e.get("SUMMARY"); ok {
			base.Title = unescapeICS(p.value)
		}
		if p, ok := e.get("DESCRIPTION"); ok {
			base.Description = unescapeICS(p.value)
		}
		if p, ok := e.get("URL"); ok {
			base.URL = strings.TrimSpace(p.value)
		}
		if p, ok := e.get("CATEGORIES"); ok {
			base.Category = unescapeICS(p.value)
		}
		uid := ""
		if p, ok := e.get("UID"); ok {
			uid = strings.TrimSpace(p.value)
		}
		occurrence := func(at time.Time, recurring bool) {
			p := base
			p.Start = at
			if length > 0 {
				p.End = at.Add(length)
			}
			switch {
			case uid != "" && recurring:
				p.ExternalID = uid + "|" + strconv.FormatInt(at.Unix(), 10)
			case uid != "":
				p.ExternalID = uid
				if rid, ok := e.get("RECURRENCE-ID"); ok {
					if t, _, err := icsTime(rid, loc); err == nil {
						p.ExternalID = uid + "|" + strconv.FormatInt(t.Unix(), 10)
					}
				}
			}
			out = append(out, p)
		}
		ruleProp, hasRule := e.get("RRULE")
		if !hasRule {
			occurrence(start, false)
			continue
		}
		rule, ok := parseRRule(ruleProp.value, zone)
		if !ok {
			unsupported++
			occurrence(start, true)
			continue
		}
		excluded := map[int64]bool{}
		for _, ex := range e.all("EXDATE") {
			exZone := zone
			if name := ex.params["TZID"]; name != "" {
				if l := LoadZone(name); l != nil {
					exZone = l
				}
			}
			for _, value := range strings.Split(ex.value, ",") {
				if t, allDay, err := parseICSValue(strings.TrimSpace(value), exZone); err == nil && !allDay {
					excluded[t.Unix()] = true
				}
			}
		}
		for at := range overridden[uid] {
			excluded[at] = true
		}
		emitted := 0
		expand(start, rule, w, func(at time.Time) bool {
			if excluded[at.Unix()] {
				return true
			}
			if w.overlaps(at, at.Add(max(length, time.Second))) {
				if emitted == maxOccurrences {
					capped = true
					return false
				}
				emitted++
				occurrence(at, true)
			}
			return true
		})
	}
	var warnings []string
	if unsupported > 0 {
		warnings = append(warnings, fmt.Sprintf("%d recurring events could not be expanded", unsupported))
	}
	if capped {
		warnings = append(warnings, "a recurring event has more than 1000 occurrences; the rest were left out")
	}
	if len(out) == 0 {
		return nil, warnings, ErrNoProgrammes
	}
	return out, warnings, nil
}

// expand calls emit for each occurrence of rule from start, in start's
// zone and wall-clock time (so clock changes keep the local time), until
// COUNT, UNTIL or the end of w. emit returns false to stop.
func expand(start time.Time, rule recurrence, w Window, emit func(time.Time) bool) {
	zone := start.Location()
	h, m, s := start.Clock()
	at := func(day time.Time) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), h, m, s, start.Nanosecond(), zone)
	}
	count := 0
	done := func(t time.Time) bool {
		return rule.count > 0 && count >= rule.count || !rule.until.IsZero() && t.After(rule.until) ||
			!w.To.IsZero() && !t.Before(w.To)
	}
	day := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, zone)
	if rule.freq == "DAILY" || len(rule.byDay) == 0 {
		step := 1
		if rule.freq == "WEEKLY" {
			step = 7
		}
		allowed := map[time.Weekday]bool{}
		for _, wd := range rule.byDay {
			allowed[wd] = true
		}
		for i := 0; i < maxRecurrenceIter; i++ {
			t := at(day.AddDate(0, 0, i*step*rule.interval))
			if done(t) {
				return
			}
			if len(allowed) > 0 && !allowed[t.Weekday()] {
				continue
			}
			count++
			if !emit(t) {
				return
			}
		}
		return
	}
	// WEEKLY with BYDAY: weeks start on Monday.
	offset := (int(day.Weekday()) + 6) % 7
	week := day.AddDate(0, 0, -offset)
	days := make([]int, 0, len(rule.byDay))
	for _, wd := range rule.byDay {
		days = append(days, (int(wd)+6)%7)
	}
	for i := 1; i < len(days); i++ {
		for j := i; j > 0 && days[j] < days[j-1]; j-- {
			days[j], days[j-1] = days[j-1], days[j]
		}
	}
	for i := 0; i < maxRecurrenceIter; i++ {
		weekStart := week.AddDate(0, 0, 7*i*rule.interval)
		for _, d := range days {
			t := at(weekStart.AddDate(0, 0, d))
			if t.Before(start) {
				continue
			}
			if done(t) {
				return
			}
			count++
			if !emit(t) {
				return
			}
		}
	}
}

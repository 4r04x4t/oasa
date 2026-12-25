package epg

import (
	"errors"
	"regexp"
	"strconv"
	"time"
)

const maxHTMLItems = 2000

// capture returns group v, else group 1, else the whole match.
func capture(re *regexp.Regexp, match [][]byte) []byte {
	if i := re.SubexpIndex("v"); i > 0 && i < len(match) && match[i] != nil {
		return match[i]
	}
	if len(match) > 1 && match[1] != nil {
		return match[1]
	}
	return match[0]
}

func field(re *regexp.Regexp, block []byte, limit int) string {
	if re == nil {
		return ""
	}
	match := re.FindSubmatch(block)
	if match == nil {
		return ""
	}
	return htmlText(string(capture(re, match)), limit)
}

// Undated reports whether the page gives clock times only, which ParseHTML
// places on the day it is told.
func (c HTMLConfig) Undated() bool {
	parsed, err := time.Parse(c.TimeLayout, time.Unix(0, 0).UTC().Format(c.TimeLayout))
	return err == nil && parsed.Year() == 0
}

// asWritten is the date and clock time of t as if it were in UTC.
func asWritten(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// afterGap returns when the clocks go on if they skip the written time, so
// that time.Date moved it to t, shortly before or after the gap.
func afterGap(t, written time.Time) (time.Time, bool) {
	written = asWritten(written)
	from, until := t.ZoneBounds()
	for _, resume := range []time.Time{from, until} {
		if !resume.IsZero() && written.Before(asWritten(resume)) &&
			!written.Before(asWritten(resume.Add(-time.Second)).Add(time.Second)) {
			return resume, true
		}
	}
	return time.Time{}, false
}

// ParseHTML applies extraction rules to a schedule page for day (a calendar
// date in loc). Clock-only times are placed on that date; a start earlier
// than the previous one rolls over to the next day, and an end not after
// its start is on the following day. A missing end is taken from the next
// start and marked as estimated. A time in the hour that the clocks skip
// means the end of that hour.
func ParseHTML(page []byte, cfg HTMLConfig, day time.Time, loc *time.Location) ([]Programme, error) {
	if loc == nil {
		loc = time.UTC
	}
	layout := cfg.TimeLayout
	if layout == "" {
		layout = "15:04"
	}
	compile := func(pattern string) (*regexp.Regexp, error) {
		if pattern == "" {
			return nil, nil
		}
		return compileField(pattern)
	}
	item, err := compile(cfg.Item)
	if err != nil || item == nil {
		return nil, errors.New("invalid item rule")
	}
	var rules [5]*regexp.Regexp
	for i, pattern := range []string{cfg.Start, cfg.End, cfg.Title, cfg.Description, cfg.URL} {
		if rules[i], err = compile(pattern); err != nil {
			return nil, err
		}
	}
	if rules[0] == nil || rules[2] == nil {
		return nil, errors.New("the start and title rules are required")
	}
	// Calendar dates and clock times are compared as written, in UTC, which
	// has no clock changes: time.Date moves a time in the skipped spring hour,
	// so as an instant it could look later than the next one.
	date := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	var out []Programme
	rollover := 0
	var previous time.Time
	// skipped is set when the last programme has no end and starts in the hour
	// that the clocks skip: the end of that hour, as written. A programme that
	// ends by then is left out, as it would take the place of the one after it.
	var skipped time.Time
	for _, match := range item.FindAllSubmatch(page, maxHTMLItems) {
		block := capture(item, match)
		title := field(rules[2], block, maxTitle)
		startText := field(rules[0], block, 64)
		if title == "" || startText == "" {
			continue
		}
		start, clockOnly, err := parseLocal(startText, layout, date.AddDate(0, 0, rollover), loc)
		if err != nil {
			continue
		}
		written, _, _ := parseLocal(startText, layout, date.AddDate(0, 0, rollover), time.UTC)
		if clockOnly && !previous.IsZero() && written.Before(previous) {
			rollover++
			start, _, _ = parseLocal(startText, layout, date.AddDate(0, 0, rollover), loc)
			written = written.AddDate(0, 0, 1)
		}
		if !skipped.IsZero() && !written.Before(previous) && !written.After(skipped) {
			out = out[:len(out)-1]
		}
		previous = written
		skipped = time.Time{}
		resume, inGap := afterGap(start, written)
		if inGap {
			start, skipped = resume, asWritten(resume)
		}
		p := Programme{Title: title, Start: start, Description: field(rules[3], block, maxDescription),
			URL: field(rules[4], block, maxURL), ExternalID: "s:" + strconv.FormatInt(start.Unix(), 10)}
		if endText := field(rules[1], block, 64); endText != "" {
			if end, endClockOnly, err := parseLocal(endText, layout, written, loc); err == nil {
				endWritten, _, _ := parseLocal(endText, layout, written, time.UTC)
				if endClockOnly && !endWritten.After(written) {
					end, _, _ = parseLocal(endText, layout, written.AddDate(0, 0, 1), loc)
					endWritten = endWritten.AddDate(0, 0, 1)
				}
				lost := inGap && !endWritten.After(skipped)
				skipped = time.Time{}
				if lost {
					continue
				}
				if resume, inGap := afterGap(end, endWritten); inGap {
					end = resume
				}
				p.End = end
			}
		}
		out = append(out, p)
	}
	for i := range out {
		if out[i].End.IsZero() && i+1 < len(out) && out[i+1].Start.After(out[i].Start) {
			out[i].End, out[i].EndEstimated = out[i+1].Start, true
		}
	}
	if len(out) == 0 {
		return nil, ErrNoProgrammes
	}
	return out, nil
}

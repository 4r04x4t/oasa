package epg

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Observation is a value seen in the stream (an ICY title or an ID3 frame)
// at its arrival time.
type Observation struct {
	At    time.Time
	Value string
}

// Coverage is an interval in which the metadata connection was verified.
type Coverage struct{ Start, End time.Time }

type compiledRule struct {
	re       *regexp.Regexp
	template string
	marker   bool
	max      time.Duration
}

// CompileRules prepares stream rules; invalid ones are skipped (they were
// refused when the source was saved).
func compileRules(rules []StreamRule) []compiledRule {
	var out []compiledRule
	for _, r := range rules {
		re, err := regexp.Compile(r.Pattern)
		if err != nil {
			continue
		}
		minutes := r.MaxMinutes
		if minutes <= 0 {
			minutes = DefaultMaxMinutes
		}
		out = append(out, compiledRule{re: re, template: r.Title, marker: r.Mode == "marker", max: time.Duration(minutes) * time.Minute})
	}
	return out
}

// MaxRuleLength is the longest max_minutes among rules, so callers can read
// enough observations before a window to see programmes that started
// earlier.
func MaxRuleLength(rules []StreamRule) time.Duration {
	longest := time.Duration(DefaultMaxMinutes) * time.Minute
	for _, r := range rules {
		if d := time.Duration(r.MaxMinutes) * time.Minute; d > longest {
			longest = d
		}
	}
	return longest
}

// match returns the first matching rule and the programme title it derives.
func match(rules []compiledRule, value string) (int, string, bool) {
	for i, r := range rules {
		loc := r.re.FindStringSubmatchIndex(value)
		if loc == nil {
			continue
		}
		title := ""
		if r.template != "" {
			title = string(r.re.ExpandString(nil, r.template, value, loc))
		} else {
			title = value[loc[0]:loc[1]]
		}
		title = CleanText(title, maxTitle)
		if title == "" {
			continue
		}
		return i, title, true
	}
	return -1, "", false
}

// Derive turns observations into programmes with the rules' semantics:
//   - span: the programme lasts while consecutive values match the rule with
//     the same derived title, and ends at the first other observation;
//   - marker: the programme lasts until the next marker match with another
//     title; values that match no rule do not end it.
//
// Both end where metadata coverage ends (a gap or reconnect) and after the
// rule's max_minutes. A programme still open at the last observation ends at
// min(now, coverage end) and is marked as estimated; a later call extends it
// under the same external ID (obs:<start in Unix milliseconds>). Without
// coverage intervals every observation counts as covered up to now.
func Derive(obs []Observation, cover []Coverage, rules []StreamRule, now time.Time) []Programme {
	compiled := compileRules(rules)
	if len(compiled) == 0 || len(obs) == 0 {
		return nil
	}
	obs = append([]Observation(nil), obs...)
	sort.SliceStable(obs, func(i, j int) bool { return obs[i].At.Before(obs[j].At) })
	cover = append([]Coverage(nil), cover...)
	sort.Slice(cover, func(i, j int) bool { return cover[i].Start.Before(cover[j].Start) })
	// segmentOf returns the index of the coverage interval holding at, or -1;
	// with no coverage at all everything is one interval ending now.
	segmentOf := func(at time.Time) int {
		if len(cover) == 0 {
			return 0
		}
		found := -1
		for i, c := range cover {
			if !at.Before(c.Start) && !at.After(c.End) {
				found = i
			}
		}
		return found
	}
	segmentEnd := func(i int) time.Time {
		if len(cover) == 0 || i < 0 {
			return now
		}
		return cover[i].End
	}
	type open struct {
		rule    int
		title   string
		start   time.Time
		segment int
	}
	var out []Programme
	var current *open
	closeAt := func(end time.Time, estimated bool) {
		if current == nil {
			return
		}
		limit := current.start.Add(compiled[current.rule].max)
		if end.After(limit) {
			end, estimated = limit, true
		}
		if end.After(current.start) {
			out = append(out, Programme{Title: current.title, Start: current.start, End: end, EndEstimated: estimated,
				Observed: true, ExternalID: "obs:" + strconv.FormatInt(current.start.UnixMilli(), 10)})
		}
		current = nil
	}
	for _, o := range obs {
		if o.At.After(now) {
			break
		}
		segment := segmentOf(o.At)
		if segment < 0 {
			// Not covered: the observation cannot be placed reliably.
			continue
		}
		if current != nil && segment != current.segment {
			closeAt(segmentEnd(current.segment), true)
		}
		if current != nil && o.At.Sub(current.start) > compiled[current.rule].max {
			closeAt(current.start.Add(compiled[current.rule].max), true)
		}
		rule, title, ok := match(compiled, strings.TrimSpace(o.Value))
		if current != nil {
			sameProgramme := ok && rule == current.rule && title == current.title
			switch {
			case sameProgramme:
				continue
			case ok:
				closeAt(o.At, false)
			case !compiled[current.rule].marker:
				closeAt(o.At, false)
			default:
				continue
			}
		}
		if ok {
			current = &open{rule: rule, title: title, start: o.At, segment: segment}
		}
	}
	if current != nil {
		end := segmentEnd(current.segment)
		if end.After(now) {
			end = now
		}
		closeAt(end, true)
	}
	return out
}

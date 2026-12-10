package epg

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const (
	maxJSONLDBlocks = 64
	maxJSONLDBlock  = 1 << 20
	maxJSONLDDepth  = 8
)

var jsonldTypes = map[string]bool{"BroadcastEvent": true, "Event": true, "PublicationEvent": true,
	"Episode": true, "RadioEpisode": true, "TVEpisode": true}

var episodeTypes = map[string]bool{"Episode": true, "RadioEpisode": true, "TVEpisode": true}

// asciiLower lowercases ASCII letters only, so byte offsets stay valid.
func asciiLower(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return out
}

// jsonldBlocks returns the contents of <script type="application/ld+json">
// elements: at most 64 of at most 1 MiB each.
func jsonldBlocks(page []byte) [][]byte {
	lower := asciiLower(page)
	var blocks [][]byte
	for pos := 0; len(blocks) < maxJSONLDBlocks; {
		i := bytes.Index(lower[pos:], []byte("<script"))
		if i < 0 {
			break
		}
		start := pos + i
		tagEnd := bytes.IndexByte(lower[start:], '>')
		if tagEnd < 0 {
			break
		}
		tagEnd += start
		closing := bytes.Index(lower[tagEnd:], []byte("</script"))
		if closing < 0 {
			break
		}
		closing += tagEnd
		pos = closing + len("</script")
		if !bytes.Contains(lower[start:tagEnd], []byte("application/ld+json")) {
			continue
		}
		content := page[tagEnd+1 : closing]
		if len(content) > maxJSONLDBlock {
			continue
		}
		blocks = append(blocks, content)
	}
	return blocks
}

// ParseJSONLD finds schema.org BroadcastEvent, Event, PublicationEvent,
// Episode, RadioEpisode and TVEpisode objects (also inside @graph) in the
// JSON-LD blocks of a page. Times without an offset are in loc. Invalid
// blocks are skipped; an error is returned only if nothing was found.
func ParseJSONLD(page []byte, loc *time.Location) ([]Programme, error) {
	if loc == nil {
		loc = time.UTC
	}
	var out []Programme
	for _, block := range jsonldBlocks(page) {
		var value any
		d := json.NewDecoder(bytes.NewReader(block))
		d.UseNumber()
		if err := d.Decode(&value); err != nil {
			continue
		}
		walkJSONLD(value, 0, loc, &out)
		if len(out) >= MaxProgrammes {
			break
		}
	}
	if len(out) == 0 {
		return nil, ErrNoProgrammes
	}
	return out, nil
}

func walkJSONLD(value any, depth int, loc *time.Location, out *[]Programme) {
	if depth > maxJSONLDDepth || len(*out) >= MaxProgrammes {
		return
	}
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			walkJSONLD(item, depth+1, loc, out)
		}
	case map[string]any:
		if types := schemaTypes(v["@type"]); len(types) > 0 {
			accepted, episode := false, false
			for _, t := range types {
				accepted = accepted || jsonldTypes[t]
				episode = episode || episodeTypes[t]
			}
			if accepted {
				if found := jsonldProgrammes(v, episode, loc); len(found) > 0 {
					*out = append(*out, found...)
					return
				}
			}
		}
		for _, key := range sortedKeys(v) {
			walkJSONLD(v[key], depth+1, loc, out)
		}
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	// "@graph" first, then alphabetical, for a stable order.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keyLess(keys[j], keys[j-1]); j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func keyLess(a, b string) bool {
	if a == "@graph" || b == "@graph" {
		return a == "@graph" && b != "@graph"
	}
	return a < b
}

func schemaTypes(value any) []string {
	var raw []string
	switch v := value.(type) {
	case string:
		raw = []string{v}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				raw = append(raw, s)
			}
		}
	}
	for i, t := range raw {
		t = strings.TrimSpace(t)
		for _, prefix := range []string{"https://schema.org/", "http://schema.org/", "schema:"} {
			t = strings.TrimPrefix(t, prefix)
		}
		raw[i] = t
	}
	return raw
}

func jsonString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case []any:
		if len(v) > 0 {
			return jsonString(v[0])
		}
	case map[string]any:
		if s := jsonString(v["@value"]); s != "" {
			return s
		}
	}
	return ""
}

func nestedName(value any) string {
	switch v := value.(type) {
	case map[string]any:
		return jsonString(v["name"])
	case []any:
		for _, item := range v {
			if name := nestedName(item); name != "" {
				return name
			}
		}
	}
	return ""
}

// jsonldProgrammes extracts the programmes of one accepted object.
func jsonldProgrammes(v map[string]any, episode bool, loc *time.Location) []Programme {
	title := jsonString(v["name"])
	if title == "" {
		title = nestedName(v["workPerformed"])
	}
	if title == "" {
		title = nestedName(v["partOfSeries"])
	}
	subtitle := ""
	if series := nestedName(v["partOfSeries"]); series != "" && series != title {
		subtitle = series
	}
	base := Programme{
		Title:       htmlText(title, maxTitle),
		Subtitle:    htmlText(subtitle, maxSubtitle),
		Description: htmlText(jsonString(v["description"]), maxDescription),
		URL:         jsonString(v["url"]),
		Category:    htmlText(jsonString(v["genre"]), maxCategory),
	}
	id := jsonString(v["@id"])
	if id == "" {
		id = base.URL
	}
	type timing struct{ start, end, duration string }
	var timings []timing
	if s := jsonString(v["startDate"]); s != "" {
		timings = append(timings, timing{s, jsonString(v["endDate"]), jsonString(v["duration"])})
	} else if episode {
		var publications []any
		switch p := v["publication"].(type) {
		case map[string]any:
			publications = []any{p}
		case []any:
			publications = p
		}
		for _, item := range publications {
			if p, ok := item.(map[string]any); ok && jsonString(p["startDate"]) != "" {
				duration := jsonString(p["duration"])
				if duration == "" {
					duration = jsonString(v["duration"])
				}
				timings = append(timings, timing{jsonString(p["startDate"]), jsonString(p["endDate"]), duration})
			}
		}
	}
	var out []Programme
	for _, tm := range timings {
		start, ok := parseJSONLDTime(tm.start, loc)
		if !ok {
			continue
		}
		p := base
		p.Start = start
		if end, ok := parseJSONLDTime(tm.end, loc); ok {
			p.End = end
		} else if d, ok := parseDuration(tm.duration); ok {
			p.End = start.Add(d)
		}
		if id != "" {
			p.ExternalID = id + "|" + strconv.FormatInt(start.Unix(), 10)
		}
		out = append(out, p)
	}
	return out
}

var jsonldLayouts = []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00", "2006-01-02T15:04:05.999999999Z0700", "2006-01-02T15:04Z0700"}

var jsonldLocalLayouts = []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04"}

// parseJSONLDTime reads ISO 8601 date-times; without an offset they are in
// loc. Plain dates are not programme times and are refused.
func parseJSONLDTime(value string, loc *time.Location) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 64 {
		return time.Time{}, false
	}
	for _, layout := range jsonldLayouts {
		if t, err := time.Parse(layout, value); err == nil {
			return t, true
		}
	}
	for _, layout := range jsonldLocalLayouts {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

package epg

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func budapest(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func utc(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseJSONLDEvents(t *testing.T) {
	list, err := ParseJSONLD(fixture(t, "jsonld_events.html"), budapest(t))
	if err != nil {
		t.Fatal(err)
	}
	list = Normalize(list, Window{})
	if len(list) != 3 {
		t.Fatalf("got %d programmes: %+v", len(list), list)
	}
	want := []struct {
		title      string
		start, end string
	}{
		{"Morning show", "2026-12-10T05:00:00Z", "2026-12-10T08:00:00Z"},
		// No offset: Europe/Budapest (UTC+1 in December).
		{"Rock & Roll Hour", "2026-12-10T08:00:00Z", "2026-12-10T09:00:00Z"},
		// Title from workPerformed, end from the duration.
		{"News", "2026-12-10T10:00:00Z", "2026-12-10T10:15:00Z"},
	}
	for i, w := range want {
		if list[i].Title != w.title || !list[i].Start.Equal(utc(w.start)) || !list[i].End.Equal(utc(w.end)) {
			t.Errorf("programme %d: %+v, want %+v", i, list[i], w)
		}
	}
	if list[0].ExternalID != "https://radio.example/show/morning|"+fmt.Sprint(utc("2026-12-10T05:00:00Z").Unix()) ||
		list[0].Description != "Wake up" || list[1].URL != "https://radio.example/show/rock" {
		t.Errorf("fields: %+v", list[:2])
	}
}

func TestParseJSONLDEpisodeAndErrors(t *testing.T) {
	list, err := ParseJSONLD(fixture(t, "jsonld_episode.html"), time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Title != "Evening jazz" || list[0].Subtitle != "Jazz nights" ||
		!list[0].Start.Equal(utc("2026-12-10T19:00:00Z")) || !list[0].End.Equal(utc("2026-12-10T20:30:00Z")) {
		t.Fatalf("episode: %+v", list)
	}
	if _, err := ParseJSONLD([]byte("<html><script>var x = {};</script></html>"), time.UTC); !errors.Is(err, ErrNoProgrammes) {
		t.Fatalf("page without JSON-LD: %v", err)
	}
}

func icsWindow() Window {
	return Window{From: utc("2026-03-01T00:00:00Z"), To: utc("2026-04-01T00:00:00Z")}
}

func TestParseICS(t *testing.T) {
	list, warnings, err := ParseICS(fixture(t, "schedule.ics"), time.UTC, icsWindow())
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "1 recurring events could not be expanded") {
		t.Errorf("warnings: %q", warnings)
	}
	byStart := map[int64]Programme{}
	weekly := 0
	for _, p := range list {
		byStart[p.Start.Unix()] = p
		if strings.HasPrefix(p.ExternalID, "weekly-1|") {
			weekly++
		}
		if p.Title == "Holiday" || p.Title == "Alarm text" {
			t.Errorf("unexpected event %q", p.Title)
		}
	}
	// Mondays and Wednesdays of March from the 2nd, without the excluded 4th.
	if weekly != 8 {
		t.Errorf("weekly occurrences in March: %d", weekly)
	}
	first, ok := byStart[utc("2026-03-02T07:00:00Z").Unix()]
	if !ok || first.Title != "Morning talk, live" || first.Description != "Line one\nLine two; and a backslash \\" ||
		!first.End.Equal(utc("2026-03-02T08:00:00Z")) {
		t.Errorf("first occurrence: %+v", first)
	}
	if _, ok := byStart[utc("2026-03-04T07:00:00Z").Unix()]; ok {
		t.Error("EXDATE occurrence was kept")
	}
	// After the clock change on 29 March, 08:00 Budapest is 06:00 UTC.
	if _, ok := byStart[utc("2026-03-30T06:00:00Z").Unix()]; !ok {
		t.Error("occurrence after the clock change is missing or wrong")
	}
	noon, ok := byStart[utc("2026-03-10T12:00:00Z").Unix()]
	if !ok || !noon.End.Equal(utc("2026-03-10T12:45:00Z")) || noon.ExternalID != "single-z" {
		t.Errorf("Z event with DURATION: %+v", noon)
	}
	if monthly, ok := byStart[utc("2026-03-12T15:00:00Z").Unix()]; !ok || monthly.Title != "Monthly review" {
		t.Error("the first occurrence of an unsupported rule is kept")
	}
	// Only the window is expanded: April occurrences are left out.
	for start := range byStart {
		if start >= icsWindow().To.Unix() {
			t.Errorf("occurrence outside the window: %d", start)
		}
	}
}

func TestParseICSCapsOccurrences(t *testing.T) {
	ics := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:daily\nDTSTART:20200101T000000Z\nDURATION:PT1M\nRRULE:FREQ=DAILY\nSUMMARY:Daily\nEND:VEVENT\nEND:VCALENDAR\n"
	list, warnings, err := ParseICS([]byte(ics), time.UTC, Window{From: utc("2020-01-01T00:00:00Z"), To: utc("2026-01-01T00:00:00Z")})
	if err != nil || len(list) != maxOccurrences || len(warnings) != 1 {
		t.Fatalf("got %d occurrences, %q, %v", len(list), warnings, err)
	}
	if _, _, err := ParseICS(bytes.Repeat([]byte("x"), maxICSBytes+1), time.UTC, Window{}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized: %v", err)
	}
}

func xmltvWindow() Window {
	return Window{From: utc("2026-12-10T00:00:00Z"), To: utc("2026-12-11T00:00:00Z")}
}

func TestParseXMLTV(t *testing.T) {
	list, err := ParseXMLTV(bytes.NewReader(fixture(t, "guide.xml")), "radiox.hu", "hu", time.UTC, xmltvWindow())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("channel filter: %+v", list)
	}
	if list[0].Title != "Reggeli műsor" || list[0].Subtitle != "Hétköznap" || list[0].Description != "Hírek & zene" ||
		list[0].Category != "Talk" || !list[0].Start.Equal(utc("2026-12-10T05:00:00Z")) || !list[0].End.Equal(utc("2026-12-10T08:00:00Z")) {
		t.Errorf("first: %+v", list[0])
	}
	if list[1].Title != "Music" || !list[1].EndEstimated || !list[1].End.Equal(utc("2026-12-10T11:00:00Z")) {
		t.Errorf("missing stop: %+v", list[1])
	}
	english, err := ParseXMLTV(bytes.NewReader(fixture(t, "guide.xml")), "radiox.hu", "en", time.UTC, xmltvWindow())
	if err != nil || english[0].Title != "Morning show" || english[2].Title != "Déli hírek" {
		t.Errorf("language preference: %+v %v", english, err)
	}
	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	gz.Write(fixture(t, "guide.xml"))
	gz.Close()
	reader, err := gzip.NewReader(&zipped)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := ParseXMLTV(reader, "other.hu", "", time.UTC, xmltvWindow()); err != nil || len(list) != 1 || list[0].Title != "Other show" {
		t.Errorf("gzip: %+v %v", list, err)
	}
	channels, err := XMLTVChannels(bytes.NewReader(fixture(t, "guide.xml")), 200)
	if err != nil || len(channels) != 2 || channels[0] != (Channel{ID: "radiox.hu", Name: "Rádió X"}) {
		t.Errorf("channels: %+v %v", channels, err)
	}
}

func TestParseXMLTVTimesAndEntities(t *testing.T) {
	if got, ok := parseXMLTVTime("20261210060000 +0100", time.UTC); !ok || !got.Equal(utc("2026-12-10T05:00:00Z")) {
		t.Errorf("offset: %v %v", got, ok)
	}
	if got, ok := parseXMLTVTime("202612100600", budapest(t)); !ok || !got.Equal(utc("2026-12-10T05:00:00Z")) {
		t.Errorf("no offset, short: %v %v", got, ok)
	}
	list, err := ParseXMLTV(bytes.NewReader(fixture(t, "guide_entity.xml")), "", "", time.UTC, Window{})
	if err == nil {
		for _, p := range list {
			if strings.Contains(p.Title, "aaaa") {
				t.Fatalf("an internal entity was expanded: %q", p.Title)
			}
		}
	}
}

// A large guide is parsed as a stream: memory stays far below the data
// size times a large factor.
func TestParseXMLTVLargeStream(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><tv><channel id="c"><display-name>C</display-name></channel>`)
	start := utc("2026-12-01T00:00:00Z")
	for i := 0; i < 10000; i++ {
		at := start.Add(time.Duration(i) * 10 * time.Minute)
		fmt.Fprintf(&b, `<programme start="%s +0000" stop="%s +0000" channel="c"><title>Show %d</title><desc>%s</desc></programme>`,
			at.Format("20060102150405"), at.Add(10*time.Minute).Format("20060102150405"), i, strings.Repeat("d", 200))
	}
	b.WriteString("</tv>")
	data := []byte(b.String())
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	list, err := ParseXMLTV(bytes.NewReader(data), "c", "", time.UTC, Window{From: start, To: start.Add(24 * time.Hour)})
	runtime.ReadMemStats(&after)
	if err != nil || len(list) != 144 {
		t.Fatalf("got %d, %v", len(list), err)
	}
	if grown := after.HeapAlloc - min(after.HeapAlloc, before.HeapAlloc); grown > 64<<20 {
		t.Fatalf("heap grew by %d bytes", grown)
	}
}

func htmlConfig(t *testing.T) HTMLConfig {
	t.Helper()
	normalised, err := ValidateConfig("html", "https://radio.example/schedule/{date}", fixture(t, "schedule_rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg HTMLConfig
	if err := json.Unmarshal(normalised, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestParseHTML(t *testing.T) {
	loc := budapest(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, loc)
	list, err := ParseHTML(fixture(t, "schedule.html"), htmlConfig(t), day, loc)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 4 {
		t.Fatalf("got %+v", list)
	}
	want := []struct{ title, start, end string }{
		{"Evening & news", "2026-12-10T20:00:00Z", "2026-12-10T22:00:00Z"},
		// 23:00 → 01:00 ends on the next day.
		{"Night owls", "2026-12-10T22:00:00Z", "2026-12-11T00:00:00Z"},
		// 01:00 after 23:00 rolls over; its end comes from the next start.
		{"Early hours", "2026-12-11T00:00:00Z", "2026-12-11T04:00:00Z"},
		{"Dawn", "2026-12-11T04:00:00Z", "2026-12-11T05:00:00Z"},
	}
	for i, w := range want {
		if list[i].Title != w.title || !list[i].Start.Equal(utc(w.start)) || !list[i].End.Equal(utc(w.end)) {
			t.Errorf("%d: %+v, want %+v", i, list[i], w)
		}
	}
	if !list[2].EndEstimated || list[0].EndEstimated || list[0].Description != "Talk" || list[0].URL != "https://radio.example/evening" {
		t.Errorf("fields: %+v", list)
	}
	if got, ok := ExpandURL("https://radio.example/schedule/{date}?d={date:20060102}", day); !ok ||
		got != "https://radio.example/schedule/2026-12-10?d=20261210" {
		t.Errorf("expand: %q %v", got, ok)
	}
	if _, ok := ExpandURL("https://radio.example/schedule", day); ok {
		t.Error("no placeholder must report false")
	}
}

func TestValidateConfigRefusals(t *testing.T) {
	good := `{"item":"(.*)","start":"(\\d+:\\d+)","title":"<h3>(.*)</h3>"}`
	cases := []struct {
		name, kind, url, config, message string
	}{
		{"no group", "html", "https://x.example/", `{"item":"<li>.*</li>","start":"(\\d+)","title":"(.*)"}`, MsgNoGroup},
		{"too long", "html", "https://x.example/", `{"item":"(` + strings.Repeat("a", 1001) + `)","start":"(x)","title":"(y)"}`, MsgLongRegexp},
		{"bad regexp", "html", "https://x.example/", `{"item":"((","start":"(x)","title":"(y)"}`, MsgBadRegexp},
		{"bad layout", "html", "https://x.example/", strings.TrimSuffix(good, "}") + `,"time_layout":"yyyy"}`, MsgBadLayout},
		{"bad zone", "html", "https://x.example/", strings.TrimSuffix(good, "}") + `,"timezone":"Mars/Base"}`, MsgBadTimezone},
		{"dot dot file", "xmltv", "", `{"file":"../guide.xml"}`, MsgBadFile},
		{"slash file", "xmltv", "", `{"file":"dir/guide.xml"}`, MsgBadFile},
		{"url and file", "xmltv", "https://x.example/g.xml", `{"file":"guide.xml"}`, MsgXMLTVSource},
		{"non-http url", "jsonld", "ftp://x.example/", `{}`, MsgBadURL},
		{"credentials", "ics", "https://user:pw@x.example/", `{}`, MsgBadURL},
		{"unknown field", "jsonld", "https://x.example/", `{"zone":"UTC"}`, MsgInvalidSource},
		{"stream without rules", "stream", "", `{"rules":[]}`, MsgNeedRule},
		{"stream with url", "stream", "https://x.example/", `{"rules":[{"pattern":"x"}]}`, MsgURLNotAllowed},
		{"bad mode", "stream", "", `{"rules":[{"pattern":"x","mode":"both"}]}`, MsgBadRules},
		{"long rule", "stream", "", `{"rules":[{"pattern":"x","max_minutes":721}]}`, MsgBadRules},
		{"tit2 without rules", "hls_id3", "", `{"frame":"TIT2"}`, MsgNeedRule},
		{"bad frame", "hls_id3", "", `{"frame":"TALB"}`, MsgBadFrame},
		{"unknown kind", "rss", "https://x.example/", `{}`, MsgInvalidSource},
	}
	for _, c := range cases {
		_, err := ValidateConfig(c.kind, c.url, json.RawMessage(c.config))
		var ce *ConfigError
		if !errors.As(err, &ce) || ce.Message != c.message {
			t.Errorf("%s: %v, want %q", c.name, err, c.message)
		}
	}
	out, err := ValidateConfig("hls_id3", "", json.RawMessage(`{"frame":"txxx:programme"}`))
	if err != nil || string(out) != `{"frame":"TXXX:programme","track_titles":true}` {
		t.Errorf("hls defaults: %s %v", out, err)
	}
	out, err = ValidateConfig("stream", "", json.RawMessage(`{"rules":[{"pattern":"^News"}]}`))
	if err != nil || string(out) != `{"rules":[{"pattern":"^News","mode":"span","max_minutes":240}],"backfill_hours":48}` {
		t.Errorf("stream defaults: %s %v", out, err)
	}
}

// Clock times are compared as written: on the day the clocks go forward a
// show listed in the skipped hour must neither become a 24-hour programme
// that hides the rest of the day nor push the later shows to the next day.
func TestParseHTMLSpringForward(t *testing.T) {
	budapest := budapest(t)
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	withEnds := `<li>00:00-02:00 <b>Night</b></li><li>02:00-03:00 <b>Late jazz</b></li><li>03:00-06:00 <b>Dawn</b></li>` +
		`<li>06:00-12:00 <b>Morning</b></li><li>12:00-18:00 <b>Afternoon</b></li><li>18:00-23:00 <b>Evening</b></li><li>23:00-01:00 <b>Late</b></li>`
	startsOnly := `<li>00:00 <b>Night</b></li><li>02:30 <b>Late jazz</b></li><li>03:00 <b>Dawn</b></li><li>06:00 <b>Morning</b></li>` +
		`<li>23:00 <b>Evening</b></li><li>01:00 <b>After midnight</b></li>`
	for _, c := range []struct {
		name, page, end string
		day             time.Time
		want            map[string]string
	}{
		{"ends, Budapest", withEnds, `-(\d\d:\d\d)`, time.Date(2027, 3, 28, 0, 0, 0, 0, budapest),
			map[string]string{"Night": "28 00:00", "Dawn": "28 03:00", "Morning": "28 06:00", "Afternoon": "28 12:00", "Evening": "28 18:00", "Late": "28 23:00"}},
		{"ends, New York", withEnds, `-(\d\d:\d\d)`, time.Date(2027, 3, 14, 0, 0, 0, 0, newYork),
			map[string]string{"Night": "14 00:00", "Dawn": "14 03:00", "Morning": "14 06:00", "Afternoon": "14 12:00", "Evening": "14 18:00", "Late": "14 23:00"}},
		{"starts only, Budapest", startsOnly, "", time.Date(2027, 3, 28, 0, 0, 0, 0, budapest),
			map[string]string{"Night": "28 00:00", "Dawn": "28 03:00", "Morning": "28 06:00", "Evening": "28 23:00", "After midnight": "29 01:00"}},
		{"starts only, New York", startsOnly, "", time.Date(2027, 3, 14, 0, 0, 0, 0, newYork),
			map[string]string{"Night": "14 00:00", "Dawn": "14 03:00", "Morning": "14 06:00", "Evening": "14 23:00", "After midnight": "15 01:00"}},
	} {
		cfg := HTMLConfig{Item: `<li>(.*?)</li>`, Start: `^(\d\d:\d\d)`, End: c.end, Title: `<b>(.*?)</b>`}
		list, err := ParseHTML([]byte(c.page), cfg, c.day, c.day.Location())
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range Merge(Normalize(list, Window{})) {
			got[p.Title] = p.Start.In(c.day.Location()).Format("02 15:04")
			if length := p.End.Sub(p.Start); length > 20*time.Hour {
				t.Errorf("%s: %s lasts %s", c.name, p.Title, length)
			}
		}
		for title, start := range c.want {
			if got[title] != start {
				t.Errorf("%s: %s starts %q in the merged guide, want %s", c.name, title, got[title], start)
			}
		}
	}
}

// A show that the page lists wholly within the skipped hour was not on air:
// it must not take the place of the show at the end of that hour. One that
// lasts longer starts when the clocks go on.
func TestParseHTMLSkippedHour(t *testing.T) {
	zones := map[time.Time]*time.Location{time.Date(2027, 3, 28, 0, 0, 0, 0, time.UTC): budapest(t)}
	if newYork, err := time.LoadLocation("America/New_York"); err == nil {
		zones[time.Date(2027, 3, 14, 0, 0, 0, 0, time.UTC)] = newYork
	}
	for _, c := range []struct{ name, page, want string }{
		{"hourly starts", `<li>00:00 <b>Night</b></li><li>01:00 <b>One</b></li><li>02:00 <b>Late jazz</b></li><li>03:00 <b>Dawn</b></li><li>06:00 <b>Morning</b></li><li>07:00 <b>News</b></li>`,
			"00:00-01:00 Night, 01:00-03:00 One, 03:00-06:00 Dawn, 06:00-07:00 Morning, 07:00-08:00 News"},
		{"half-hour starts", `<li>00:00 <b>Night</b></li><li>02:00 <b>Late news</b></li><li>02:30 <b>Late jazz</b></li><li>03:00 <b>Dawn</b></li><li>06:00 <b>Morning</b></li>`,
			"00:00-03:00 Night, 03:00-06:00 Dawn, 06:00-07:00 Morning"},
		{"half-hour list with ends", `<li>00:00-01:00 <b>Night</b></li><li>01:00-02:00 <b>One</b></li><li>02:00-02:30 <b>Late news</b></li><li>02:30-03:00 <b>Late jazz</b></li><li>03:00-06:00 <b>Dawn</b></li>`,
			"00:00-01:00 Night, 01:00-03:00 One, 03:00-06:00 Dawn"},
		{"longer than the skipped hour", `<li>01:00 <b>One</b></li><li>02:00 <b>Late jazz</b></li><li>04:00 <b>Dawn</b></li><li>06:00 <b>Morning</b></li>`,
			"01:00-03:00 One, 03:00-04:00 Late jazz, 04:00-06:00 Dawn, 06:00-07:00 Morning"},
		{"longer, with ends", `<li>01:00-02:30 <b>One</b></li><li>02:30-04:00 <b>Late jazz</b></li><li>04:00-06:00 <b>Dawn</b></li>`,
			"01:00-03:00 One, 03:00-04:00 Late jazz, 04:00-06:00 Dawn"},
		{"last show of the page", `<li>01:00 <b>One</b></li><li>02:30 <b>Late jazz</b></li>`, "01:00-03:00 One, 03:00-04:00 Late jazz"},
	} {
		for day, loc := range zones {
			list, err := ParseHTML([]byte(c.page), HTMLConfig{Item: `<li>(.*?)</li>`, Start: `^(\d\d:\d\d)`, End: `-(\d\d:\d\d)`, Title: `<b>(.*?)</b>`}, day, loc)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range Merge(Normalize(list, Window{})) {
				got = append(got, p.Start.In(loc).Format("15:04")+"-"+p.End.In(loc).Format("15:04")+" "+p.Title)
			}
			if guide := strings.Join(got, ", "); guide != c.want {
				t.Errorf("%s, %s:\n got %s\nwant %s", c.name, loc, guide, c.want)
			}
		}
	}
	// Pages with dates, not sorted by time: the show after the one in the
	// skipped hour is a day earlier and says nothing about its end.
	dated := `<li>2027-03-28 02:00 <b>Late jazz</b></li><li>2027-03-28 03:00 <b>Dawn</b></li><li>2027-03-28 02:30 <b>Repeat</b></li><li>2027-03-27 10:00 <b>Talk</b></li>`
	list, err := ParseHTML([]byte(dated), HTMLConfig{Item: `<li>(.*?)</li>`, Start: `^(\S+ \d\d:\d\d)`, Title: `<b>(.*?)</b>`, TimeLayout: "2006-01-02 15:04"}, time.Now(), budapest(t))
	if err != nil || len(list) != 3 || list[0].Title != "Dawn" || list[1].Title != "Repeat" || list[2].Title != "Talk" {
		t.Errorf("dated page: %v %+v", err, list)
	}
}

// XMLTV allows a zone name ("BST") after the time and times without seconds.
// The result must not depend on the server's own zone; a name that neither
// the source's zone nor the fixed list knows drops the programme instead of
// storing it at a wrong time.
func TestParseXMLTVZoneNames(t *testing.T) {
	budapest := budapest(t)
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	local := time.Local
	defer func() { time.Local = local }()
	for _, server := range []*time.Location{time.UTC, budapest} {
		time.Local = server
		for _, c := range []struct {
			value string
			zone  *time.Location
			want  string
		}{
			{"20261210060000 CET", budapest, "2026-12-10T05:00:00Z"},
			{"20261210060000 CET", time.UTC, "2026-12-10T05:00:00Z"},
			{"20260710060000 CEST", budapest, "2026-07-10T04:00:00Z"},
			{"20260710060000 CEST", time.UTC, "2026-07-10T04:00:00Z"},
			{"20260710060000 BST", budapest, "2026-07-10T05:00:00Z"},
			{"202607100600 BST", budapest, "2026-07-10T05:00:00Z"},
			{"20261210060000 UTC", budapest, "2026-12-10T06:00:00Z"},
			{"20261210060000 GMT", budapest, "2026-12-10T06:00:00Z"},
			{"20261210060000Z", budapest, "2026-12-10T06:00:00Z"},
			{"20261210060000 +0100", newYork, "2026-12-10T05:00:00Z"},
			{"20261210060000 +01", newYork, "2026-12-10T05:00:00Z"},
			{"202612100600 +0100", newYork, "2026-12-10T05:00:00Z"},
			{"20261210060000 EST", newYork, "2026-12-10T11:00:00Z"},
			{"20261210060000 EST", budapest, ""},
		} {
			guide := `<tv><programme start="` + c.value + `" channel="r"><title>A</title></programme></tv>`
			list, _ := ParseXMLTV(strings.NewReader(guide), "r", "", c.zone, Window{})
			got := ""
			if len(list) == 1 {
				got = list[0].Start.UTC().Format(time.RFC3339)
			}
			if got != c.want {
				t.Errorf("server zone %s, source zone %s: %q was read as %q, want %q", server, c.zone, c.value, got, c.want)
			}
		}
	}
}

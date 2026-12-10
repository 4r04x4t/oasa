package epg

import (
	"strings"
	"testing"
	"time"
)

var streamBase = time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)

func at(minutes int) time.Time { return streamBase.Add(time.Duration(minutes) * time.Minute) }

func obsList(pairs ...any) []Observation {
	var out []Observation
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, Observation{At: at(pairs[i].(int)), Value: pairs[i+1].(string)})
	}
	return out
}

func TestDeriveSpan(t *testing.T) {
	obs := obsList(0, "Morning Show - Intro", 10, "Morning Show - Talk", 20, "Morning Show - Weather", 30, "Artist - Song")
	rules := []StreamRule{{Pattern: `^Morning Show`, Mode: "span", MaxMinutes: 240}}
	list := Derive(obs, []Coverage{{Start: at(-1), End: at(60)}}, rules, at(60))
	if len(list) != 1 || list[0].Title != "Morning Show" || !list[0].Start.Equal(at(0)) || !list[0].End.Equal(at(30)) ||
		list[0].EndEstimated || !list[0].Observed || !strings.HasPrefix(list[0].ExternalID, "obs:") {
		t.Fatalf("span: %+v", list)
	}
}

func TestDeriveMarker(t *testing.T) {
	obs := obsList(0, "NOW: Jazz Hour", 5, "Miles - So What", 30, "Coltrane - Naima", 60, "NOW: News", 70, "Song")
	rules := []StreamRule{{Pattern: `^NOW: (.+)$`, Title: "$1", Mode: "marker", MaxMinutes: 240}}
	list := Derive(obs, []Coverage{{Start: at(-1), End: at(80)}}, rules, at(80))
	if len(list) != 2 || list[0].Title != "Jazz Hour" || !list[0].End.Equal(at(60)) || list[1].Title != "News" ||
		!list[1].End.Equal(at(80)) || !list[1].EndEstimated {
		t.Fatalf("marker: %+v", list)
	}
}

func TestDeriveGapAndMaxMinutes(t *testing.T) {
	rules := []StreamRule{{Pattern: `^Show`, Mode: "marker", MaxMinutes: 30}}
	// A coverage gap closes the programme at the end of coverage.
	obs := obsList(0, "Show A", 50, "Show A")
	cover := []Coverage{{Start: at(-1), End: at(20)}, {Start: at(45), End: at(55)}}
	list := Derive(obs, cover, rules, at(55))
	if len(list) != 2 || !list[0].End.Equal(at(20)) || !list[0].EndEstimated || !list[1].Start.Equal(at(50)) {
		t.Fatalf("gap: %+v", list)
	}
	// max_minutes caps a programme.
	list = Derive(obsList(0, "Show B", 10, "song"), []Coverage{{Start: at(-1), End: at(120)}}, rules, at(120))
	if len(list) != 1 || !list[0].End.Equal(at(30)) || !list[0].EndEstimated {
		t.Fatalf("max minutes: %+v", list)
	}
}

func TestDeriveOpenProgrammeIsExtendedIdempotently(t *testing.T) {
	rules := []StreamRule{{Pattern: `^Live`, Mode: "span"}}
	obs := obsList(0, "Live set")
	first := Derive(obs, []Coverage{{Start: at(-1), End: at(10)}}, rules, at(10))
	second := Derive(obs, []Coverage{{Start: at(-1), End: at(20)}}, rules, at(20))
	if len(first) != 1 || len(second) != 1 || first[0].ExternalID != second[0].ExternalID ||
		!first[0].End.Equal(at(10)) || !second[0].End.Equal(at(20)) || !second[0].EndEstimated {
		t.Fatalf("open: %+v %+v", first, second)
	}
	again := Derive(obs, []Coverage{{Start: at(-1), End: at(20)}}, rules, at(20))
	if again[0] != second[0] {
		t.Fatal("derivation is not deterministic")
	}
	// A rule change changes the output deterministically.
	changed := Derive(obs, []Coverage{{Start: at(-1), End: at(20)}}, []StreamRule{{Pattern: `^(Live) set$`, Title: "$1 music", Mode: "span"}}, at(20))
	if len(changed) != 1 || changed[0].Title != "Live music" {
		t.Fatalf("changed rule: %+v", changed)
	}
}

func TestNormalizeAndMerge(t *testing.T) {
	long := strings.Repeat("é", 400)
	list := Normalize([]Programme{
		{Title: "Bad\x00 \xff title\n", Start: at(0), End: at(30), Description: long},
		{Title: "Too long", Start: at(0), End: at(0).Add(25 * time.Hour)},
		{Title: "Backwards", Start: at(30), End: at(20)},
		{Title: "No end", Start: at(60)},
		{Title: "Later", Start: at(400), End: at(420), URL: "javascript:alert(1)"},
		{Title: "", Start: at(500), End: at(510)},
	}, Window{})
	if len(list) != 3 || list[0].Title != "Bad title" || len([]rune(list[0].Description)) != 400 {
		t.Fatalf("normalize: %+v", list)
	}
	// The missing end comes from the next start, capped at 4 hours.
	if !list[1].EndEstimated || !list[1].End.Equal(at(60).Add(4*time.Hour)) || list[2].URL != "" {
		t.Fatalf("missing end: %+v", list[1:])
	}
	var many []Programme
	for i := 0; i < MaxProgrammes+10; i++ {
		many = append(many, Programme{Title: "x", Start: at(i), End: at(i + 1)})
	}
	if got := Normalize(many, Window{}); len(got) != MaxProgrammes {
		t.Fatalf("cap: %d", len(got))
	}
	// Window filtering.
	if got := Normalize([]Programme{{Title: "a", Start: at(0), End: at(10)}, {Title: "b", Start: at(100), End: at(110)}},
		Window{From: at(5), To: at(50)}); len(got) != 1 || got[0].Title != "a" {
		t.Fatalf("window: %+v", got)
	}

	merged := Merge([]Programme{
		{Title: "guide", Priority: 100, Start: at(0), End: at(60)},
		{Title: "observed", Priority: 50, Start: at(5), End: at(55)},
		{Title: "guide later", Priority: 100, Start: at(60), End: at(120)},
		{Title: "observed short overlap", Priority: 50, Start: at(110), End: at(150)},
	})
	titles := []string{}
	for _, p := range merged {
		titles = append(titles, p.Title)
	}
	if strings.Join(titles, ",") != "observed,guide later,observed short overlap" {
		t.Fatalf("merge: %v", titles)
	}
}

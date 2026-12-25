package trackstats

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func prepared(t *testing.T, o Options) Options {
	t.Helper()
	if err := o.Prepare(); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestNormalisation(t *testing.T) {
	o := prepared(t, DefaultOptions())
	same := [][]string{
		// Accents: precomposed and decomposed forms, and case.
		{"Beyoncé - Halo", "BEYONCÉ - HALO", "beyoncé  -  halo"},
		{"Kovács Kati – Add már, uramisten", "kova\u0301cs kati - add ma\u0301r, uramisten"},
		// Cyrillic, with й decomposed and a different dash.
		{"Кино — Группа крови", "КИНО - ГРУППА КРОВИ", "кино – группа крови"},
		{"Мой рок-н-ролл", "мой рок-н-ролл"},
		// Greek final sigma folds with sigma.
		{"ΟΔΟΣ", "οδος", "οδοσ"},
		// Separators, apostrophes and whitespace.
		{"Guns N’ Roses - Don’t Cry", "guns n' roses ‒ don't\tcry", " Guns  N' Roses -   Don't Cry "},
		{"Straße", "STRASSE"},
		// Qualifiers.
		{"Queen - Bohemian Rhapsody", "Queen - Bohemian Rhapsody (Remastered 2011)", "Queen - Bohemian Rhapsody - Remastered 2011",
			"Queen - Bohemian Rhapsody [Clean]", "Queen - Bohemian Rhapsody (Radio Edit) [Explicit]", "Queen – Bohemian Rhapsody (2011 Remaster)"},
	}
	for _, group := range same {
		first, ok := o.Identify(group[0], "", "")
		if !ok {
			t.Fatalf("%q not counted", group[0])
		}
		for _, other := range group[1:] {
			got, ok := o.Identify(other, "", "")
			if !ok || got.Key != first.Key {
				t.Errorf("%q → %q, want %q", other, got.Key, first.Key)
			}
		}
	}
	different := [][2]string{
		{"Queen - Bohemian Rhapsody", "Queen - Bohemian Rhapsody (Live)"},
		{"Song", "Song (Remix)"},
		{"Cser", "Csér"},
		{"A - B", "B - A"},
	}
	for _, pair := range different {
		a, _ := o.Identify(pair[0], "", "")
		b, _ := o.Identify(pair[1], "", "")
		if a.Key == b.Key {
			t.Errorf("%q and %q counted as one track (%q)", pair[0], pair[1], a.Key)
		}
	}
	track, _ := o.Identify("Kovács Kati – Add már (Radio Edit)", "", "")
	if track.Artist != "Kovács Kati" || track.Title != "Add már (Radio Edit)" || track.ArtistKey != "kovács kati" {
		t.Fatalf("display text must stay raw: %+v", track)
	}
	off := prepared(t, Options{StripQualifiers: false})
	a, _ := off.Identify("Song (Radio Edit)", "", "")
	b, _ := off.Identify("Song", "", "")
	if a.Key == b.Key {
		t.Fatal("qualifiers stripped although switched off")
	}
	for _, blank := range []string{"", "   ", "-", " – ", "No title", "...", "n/a"} {
		if _, ok := o.Identify(blank, "", ""); ok {
			t.Errorf("%q counted", blank)
		}
	}
	if nfc("ẹ́") != "ẹ́" || nfc("Å") != "Å" || nfc("각") != "각" {
		t.Fatal("canonical ordering, singletons or Hangul composition")
	}
}

func TestIgnoreListValidation(t *testing.T) {
	if _, err := CleanIgnore([]string{"(", "ok"}); err == nil {
		t.Fatal("broken pattern accepted")
	}
	if _, err := CleanIgnore([]string{strings.Repeat("a", MaxIgnorePatternLen+1)}); err == nil {
		t.Fatal("long pattern accepted")
	}
	many := make([]string, MaxIgnorePatterns+1)
	for i := range many {
		many[i] = fmt.Sprintf("p%d", i)
	}
	if _, err := CleanIgnore(many); err == nil {
		t.Fatal("too many patterns accepted")
	}
	got, err := CleanIgnore([]string{" jingle ", "", "^news"})
	if err != nil || len(got) != 2 || got[0] != "jingle" {
		t.Fatalf("clean: %v %v", got, err)
	}
	if err := (&Options{MinLength: 2 * time.Hour}).Prepare(); err == nil {
		t.Fatal("minimum length over an hour accepted")
	}
}

func change(at float64, raw string) Change { return Change{At: at, Raw: raw} }

func TestPlaysIgnoreMinimumLengthAndFlapping(t *testing.T) {
	o := prepared(t, Options{StripQualifiers: true, MinLength: time.Minute, Ignore: []string{"^radio x jingle", "hírek$"}})
	plays := o.BuildPlays([]Change{
		change(0, "A - One"),
		change(200, "Radio X Jingle 3"), // ignored, ends A
		change(210, "B - Two"),
		change(230, "C - Short"), // 20 s: too short
		change(250, "B - Two"),   // flapping B→C→B: one play of B
		change(500, "B - Two"),   // repeated announcement continues B
		change(700, "Esti hírek"),
		change(1000, ""),
		change(1100, "A - One"),
	}, 1300)
	var got []string
	for _, p := range plays {
		got = append(got, fmt.Sprintf("%s@%.0f-%.0f", p.Key, p.Start, p.End))
	}
	want := "a - one@0-200 b - two@210-700 a - one@1100-1300"
	if strings.Join(got, " ") != want {
		t.Fatalf("plays %q, want %q", strings.Join(got, " "), want)
	}
	zero := prepared(t, Options{MinLength: 0})
	if n := len(zero.BuildPlays([]Change{change(0, "A"), change(1, "B"), change(2, "A")}, 3)); n != 3 {
		t.Fatalf("without a minimum length every play counts: %d", n)
	}
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "t.db")+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE stations(id INTEGER PRIMARY KEY, name TEXT);
		CREATE TABLE metadata_logs(id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
		  artist TEXT DEFAULT '', title TEXT DEFAULT '', raw_text TEXT NOT NULL, timestamp TEXT NOT NULL, timestamp_epoch REAL NOT NULL,
		  duration_sec REAL DEFAULT 0, created_at TEXT NOT NULL, no_title INTEGER NOT NULL DEFAULT 0, ignored INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE go_metadata_coverage(id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL, start_epoch REAL NOT NULL,
		  end_epoch REAL NOT NULL, carried_id INTEGER NULL);
		INSERT INTO stations VALUES(1,'One'),(2,'Two');` + Schema); err != nil {
		t.Fatal(err)
	}
	return db
}

func insert(t *testing.T, db *sql.DB, station int64, at time.Time, raw string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(?,?,?,?,?)`,
		station, raw, at.UTC().Format(time.RFC3339Nano), float64(at.UnixNano())/1e9, at.UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRotationGapsAndDayCacheRebuild(t *testing.T) {
	db := openDB(t)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	// A at 10:00, 10:10 and 10:25; B in between; A again the next day at
	// 09:00; station 2 is separate.
	for _, c := range []struct {
		at  time.Duration
		raw string
	}{
		{10 * time.Hour, "Artist - A"}, {10*time.Hour + 4*time.Minute, "Artist - B"},
		{10*time.Hour + 10*time.Minute, "Artist - A"}, {10*time.Hour + 14*time.Minute, "Other - C"},
		{10*time.Hour + 25*time.Minute, "Artist - A (Radio Edit)"}, {10*time.Hour + 29*time.Minute, "Other - C"},
		{33 * time.Hour, "Artist - A"}, {33*time.Hour + 4*time.Minute, ""},
	} {
		insert(t, db, 1, day.Add(c.at), c.raw)
	}
	insert(t, db, 2, day.Add(10*time.Hour), "Artist - A")
	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Skip("no time zone database")
	}
	e := &Engine{DB: db, Station: 1, Options: prepared(t, DefaultOptions()), Location: loc, Now: day.Add(72 * time.Hour)}
	result, err := e.Compute(context.Background(), day, day.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if result.Plays != 7 || result.UniqueTracks != 3 || len(result.Tracks) != 3 {
		t.Fatalf("totals: %+v", result)
	}
	a := result.Tracks[0]
	if a.Key != "artist - a" || a.Plays != 4 || a.MinimumGap != 600 || a.AverageGap != (23*3600)/3.0 ||
		a.First != float64(day.Add(10*time.Hour).Unix()) || a.Title != "A" {
		t.Fatalf("rotation of A: %+v", a)
	}
	if len(result.Artists) != 2 || result.Artists[0].Artist != "Artist" || result.Artists[0].Plays != 5 || result.Artists[0].Tracks != 2 {
		t.Fatalf("artists: %+v", result.Artists)
	}
	if len(result.Days) != 2 || result.Days[0] != (DayCount{"2026-03-01", 6}) || result.Days[1].Plays != 1 {
		t.Fatalf("days: %+v", result.Days)
	}
	// 10:xx UTC is 11:xx in Budapest in March; 09:00 UTC is 10:00.
	if result.Hours[11] != 6 || result.Hours[10] != 1 || result.Top10Share != 1 {
		t.Fatalf("hours: %v share %v", result.Hours, result.Top10Share)
	}
	if n := count(t, db, `SELECT count(*) FROM go_track_stats_days WHERE station_id=1`); n != 2 {
		t.Fatalf("cached days: %d", n)
	}
	if n := count(t, db, `SELECT count(*) FROM go_track_stats_daily WHERE station_id=2`); n != 0 {
		t.Fatal("another station was computed")
	}
	// A cached day gives the same result.
	again, err := e.Compute(context.Background(), day, day.Add(48*time.Hour))
	if err != nil || fmt.Sprint(again) != fmt.Sprint(result) {
		t.Fatalf("cached result differs: %v\n%v\n%v", err, again, result)
	}
	// A late change inside the first day (stored after the fact) is seen:
	// the day is rebuilt.
	insert(t, db, 1, day.Add(20*time.Hour), "Late - Arrival")
	insert(t, db, 1, day.Add(20*time.Hour+5*time.Minute), "")
	late, err := e.Compute(context.Background(), day, day.Add(48*time.Hour))
	if err != nil || late.Plays != 8 || late.UniqueTracks != 4 {
		t.Fatalf("late data not seen: %v %+v", err, late)
	}
	// Changed options rebuild the cache too: without stripping, the radio
	// edit is its own track.
	e.Options = prepared(t, Options{MinLength: time.Minute})
	strict, err := e.Compute(context.Background(), day, day.Add(48*time.Hour))
	if err != nil || strict.UniqueTracks != 5 {
		t.Fatalf("options change not applied: %v %+v", err, strict.Tracks)
	}
	plays, err := e.PlaysOf(context.Background(), day, day.Add(48*time.Hour), "artist - a", 2)
	if err != nil || len(plays) != 2 || plays[0].Start != float64(day.Add(33*time.Hour).Unix()) || plays[1].Start != float64(day.Add(10*time.Hour+10*time.Minute).Unix()) {
		t.Fatalf("plays of A: %v %+v", err, plays)
	}
	if key, ok := strict.Find(e.Options, "artist – a"); !ok || key != "artist - a" {
		t.Fatalf("find: %q %v", key, ok)
	}
	if key, ok := strict.Find(e.Options, "late"); !ok || key != "late - arrival" {
		t.Fatalf("find by substring: %q %v", key, ok)
	}
	// A partial day (the current one) is computed but never cached.
	if _, err := db.Exec(`DELETE FROM go_track_stats_days; DELETE FROM go_track_stats_daily`); err != nil {
		t.Fatal(err)
	}
	e.Now = day.Add(34 * time.Hour)
	if partial, err := e.Compute(context.Background(), day.Add(24*time.Hour), e.Now); err != nil || partial.Plays != 1 {
		t.Fatalf("partial day: %v %+v", err, partial)
	}
	if n := count(t, db, `SELECT count(*) FROM go_track_stats_days WHERE station_id=1 AND day='2026-03-02'`); n != 0 {
		t.Fatal("an unfinished day was cached")
	}
	// Removed changes remove their cached days.
	if _, err := db.Exec(`DELETE FROM metadata_logs WHERE station_id=1 AND timestamp_epoch<?`, day.Add(24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	e.Now = day.Add(72 * time.Hour)
	if _, err := e.Compute(context.Background(), day.Add(24*time.Hour), day.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT count(*) FROM go_track_stats_daily WHERE station_id=1 AND day='2026-03-01'`); n != 0 {
		t.Fatal("cache kept a day whose changes are gone")
	}
	if _, err := e.Compute(context.Background(), day, day.Add(-time.Hour)); err != ErrRange {
		t.Fatal("reversed range accepted")
	}
}

func dayCounts(r Result) string { return fmt.Sprint(r.Days) }

// A late change just before midnight changes which plays start after it,
// so the next day is rebuilt although its own changes are the same.
func TestDayCacheRebuildsNeighbourOfLateChange(t *testing.T) {
	db := openDB(t)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		at  time.Duration
		raw string
	}{
		{23*time.Hour + 58*time.Minute, "X - A"}, {23*time.Hour + 59*time.Minute + 30*time.Second, "X - B"},
		{24*time.Hour + 10*time.Second, "X - A"}, {24*time.Hour + 10*time.Minute, "X - C"}, {24*time.Hour + 20*time.Minute, ""},
	} {
		insert(t, db, 1, day.Add(c.at), c.raw)
	}
	e := &Engine{DB: db, Station: 1, Options: prepared(t, DefaultOptions()), Now: day.Add(72 * time.Hour)}
	ctx := context.Background()
	first, err := e.Compute(ctx, day, day.Add(48*time.Hour))
	if err != nil || dayCounts(first) != "[{2026-03-01 1} {2026-03-02 1}]" {
		t.Fatalf("first: %v %s", err, dayCounts(first))
	}
	insert(t, db, 1, day.Add(23*time.Hour+59*time.Minute), "Late - Jingle")
	cached, err := e.Compute(ctx, day, day.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM go_track_stats_days; DELETE FROM go_track_stats_daily`); err != nil {
		t.Fatal(err)
	}
	fresh, err := e.Compute(ctx, day, day.Add(48*time.Hour))
	if err != nil || dayCounts(fresh) != "[{2026-03-01 1} {2026-03-02 2}]" || fmt.Sprint(cached) != fmt.Sprint(fresh) {
		t.Fatalf("stale neighbour day: cached %s, fresh %s (%v)", dayCounts(cached), dayCounts(fresh), err)
	}
}

// A read-only engine (Telegram) writes nothing, and a passed deadline stops
// it before a day missing from the cache is computed.
func TestReadOnlyEngineAndDeadline(t *testing.T) {
	db := openDB(t)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		insert(t, db, 1, day.Add(time.Duration(i)*24*time.Hour+10*time.Hour), "Artist - A")
		insert(t, db, 1, day.Add(time.Duration(i)*24*time.Hour+11*time.Hour), "")
	}
	ctx := context.Background()
	options := prepared(t, DefaultOptions())
	ro := &Engine{DB: db, Station: 1, Options: options, Now: day.Add(96 * time.Hour), ReadOnly: true}
	want, err := ro.Compute(ctx, day, day.Add(72*time.Hour))
	if err != nil || want.Plays != 3 {
		t.Fatalf("read-only: %v %+v", err, want)
	}
	if n := count(t, db, `SELECT (SELECT count(*) FROM go_track_stats_days)+(SELECT count(*) FROM go_track_stats_daily)`); n != 0 {
		t.Fatalf("a read-only engine wrote %d cache rows", n)
	}
	ro.Deadline = time.Now().Add(-time.Second)
	if _, err := ro.Compute(ctx, day, day.Add(72*time.Hour)); err != ErrTooSlow {
		t.Fatalf("deadline: %v", err)
	}
	// Once the days are cached (by a writing engine), the deadline does
	// not matter and the read-only result is the same.
	rw := &Engine{DB: db, Station: 1, Options: options, Now: day.Add(96 * time.Hour)}
	if _, err := rw.Compute(ctx, day, day.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := ro.Compute(ctx, day, day.Add(72*time.Hour))
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cached read-only: %v %+v", err, got)
	}
	plays, err := ro.PlaysOf(ctx, day, day.Add(72*time.Hour), "artist - a", 2)
	if err != nil || len(plays) != 2 || plays[0].Start != float64(day.Add(58*time.Hour).Unix()) {
		t.Fatalf("plays from the cache: %v %+v", err, plays)
	}
}

// TestNFCReference compares nfc with the output of x/text's NFC for every
// character with a canonical decomposition (composed and decomposed), and
// for sequences of combining marks in random order.
func TestNFCReference(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "nfc_reference.txt"))
	if err != nil {
		t.Fatal(err)
	}
	decode := func(field string) string {
		var b strings.Builder
		for _, part := range strings.Fields(field) {
			r, err := strconv.ParseUint(part, 16, 32)
			if err != nil {
				t.Fatalf("bad reference %q", field)
			}
			b.WriteRune(rune(r))
		}
		return b.String()
	}
	cases, failures := 0, 0
	for _, line := range strings.Split(string(data), "\n") {
		input, want, ok := strings.Cut(line, ";")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		cases++
		if got := nfc(decode(input)); got != decode(want) {
			if failures++; failures <= 10 {
				t.Errorf("nfc(%s) = %+q, want %s", input, got, want)
			}
		}
	}
	if cases < 4000 || failures > 0 {
		t.Fatalf("%d of %d reference cases failed", failures, cases)
	}
}

// TestMetadataDynamicsColumns: the stored artist/title split, no_title and
// ignored markers and durations of metadata-dynamics are used; rows without
// a split follow the title order.
func TestMetadataDynamicsColumns(t *testing.T) {
	o := prepared(t, Options{MinLength: 60 * time.Second})
	plays := o.BuildPlays([]Change{
		// Stored split of a title-artist station.
		{At: 0, Raw: "Song - Singer", Artist: "Singer", Title: "Song", Duration: 200},
		// Ignored when stored (the list may have changed since).
		{At: 200, Raw: "Promo", Title: "Promo", Ignored: true, Duration: 120},
		// A no-title marker ends the previous track.
		{At: 320, NoTitle: true},
		// An ambiguous text was stored as a title without artist.
		{At: 400, Raw: "A - B - C", Title: "A - B - C", Duration: 100},
		// The stored duration ends the play before a gap in coverage.
		{At: 1000, Raw: "Singer - Song", Artist: "Singer", Title: "Song", Duration: 90},
		{At: 5000, Raw: "X - Y", Artist: "X", Title: "Y"},
	}, 5100)
	if len(plays) != 4 {
		t.Fatalf("%+v", plays)
	}
	if plays[0].Key != "singer - song" || plays[0].End != 200 || plays[1].ArtistKey != "" || plays[1].Key != "a - b - c" ||
		plays[2].Key != "singer - song" || plays[2].End != 1090 || plays[3].Key != "x - y" {
		t.Fatalf("%+v", plays)
	}
	// Rows without a stored split use the station's title order.
	swapped := prepared(t, Options{Order: OrderTitleArtist})
	if track, ok := swapped.Identify("Song - Singer", "", ""); !ok || track.Key != "singer - song" || track.Artist != "Singer" {
		t.Fatalf("%+v", track)
	}
	if prepared(t, Options{Order: OrderTitleArtist}).hash() == prepared(t, Options{}).hash() {
		t.Fatal("the title order does not change the cache fingerprint")
	}
}

// Without a stored duration a play ends where the title connection last
// verified it: at a gap, but not at the short pause of a normal reconnect,
// and at the last connection that carried the title. Changes from before the
// coverage was recorded still last until the next change.
func TestPlaysEndWithTheVerifiedCoverage(t *testing.T) {
	db := openDB(t)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) float64 { return float64(day.Add(d).Unix()) }
	for i, raw := range []string{"Artist - Legacy", "Artist - Gap", "Artist - Carried", "Artist - Reconnect", "Artist - Last"} {
		insert(t, db, 1, day.Add(time.Duration(i+1)*time.Hour), raw) // ids 1 to 5 at 1:00 to 5:00
	}
	for _, c := range []struct {
		from, to time.Duration
		carried  any
	}{
		{2 * time.Hour, 2*time.Hour + 2*time.Minute, nil},
		{3 * time.Hour, 3*time.Hour + 5*time.Minute, nil},
		{3*time.Hour + 6*time.Minute, 3*time.Hour + 7*time.Minute, nil}, // dropped before it saw a title
		{3*time.Hour + 8*time.Minute, 3*time.Hour + 20*time.Minute, 3},
		{4 * time.Hour, 5*time.Hour - time.Second, nil},
		{5 * time.Hour, 5*time.Hour + 3*time.Minute, nil},
	} {
		if _, err := db.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch,carried_id) VALUES(1,?,?,?)`, at(c.from), at(c.to), c.carried); err != nil {
			t.Fatal(err)
		}
	}
	e := &Engine{DB: db, Station: 1, Options: prepared(t, Options{MinLength: DefaultMinLength}), Location: time.UTC, Now: day.Add(24 * time.Hour)}
	plays, err := e.window(context.Background(), at(0), at(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Duration{"Legacy": time.Hour, "Gap": 2 * time.Minute, "Carried": 20 * time.Minute, "Reconnect": time.Hour, "Last": 3 * time.Minute}
	if len(plays) != len(want) {
		t.Fatalf("%d plays, want %d: %+v", len(plays), len(want), plays)
	}
	for _, p := range plays {
		if got := time.Duration(p.End-p.Start) * time.Second; got != want[p.Title] {
			t.Errorf("%s lasts %s, want %s", p.Title, got, want[p.Title])
		}
	}
}

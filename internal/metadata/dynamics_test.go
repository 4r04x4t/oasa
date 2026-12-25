package metadata

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// Legacy defect 1: Latin-1 bytes must not become U+FFFD.
func TestDecodeTextKeepsLatin1Accents(t *testing.T) {
	for _, test := range []struct {
		in   []byte
		want string
	}{
		{[]byte("K\xe1rp\xe1tia - Sz\xe9p h\xf3napok \xfcnnepe"), "Kárpátia - Szép hónapok ünnepe"},
		{[]byte("Beyonc\xe9 \x96 D\xe9j\xe0 Vu"), "Beyoncé – Déjà Vu"}, // Windows-1252 en dash
		{[]byte("Valid UTF-8: Ő és ű"), "Valid UTF-8: Ő és ű"},
		{[]byte("pad\x00\x00\x00"), "pad"},
		{[]byte("line\r\nbreak\tand\x01control"), "line  break andcontrol"},
		{[]byte("undefined \x81 byte"), "undefined  byte"},
	} {
		got := DecodeText(test.in)
		if got != test.want || strings.ContainsRune(got, '�') {
			t.Errorf("DecodeText(%q) = %q, want %q", test.in, got, test.want)
		}
	}
	long := strings.Repeat("é", 800) // 1600 bytes
	if got := CleanText(long); len(got) > MaxTitleBytes || !strings.HasPrefix(long, got) {
		t.Fatalf("cap: %d bytes", len(got))
	}
}

// A UTF-8 title that the server cut inside its last character loses that
// character only; the rest is not read as Windows-1252.
func TestTitleCutInsideACharacterStaysUTF8(t *testing.T) {
	full := "Omega - Gyöngyhajú lány, Ő"
	if got := DecodeText([]byte(full[:len(full)-1])); got != "Omega - Gyöngyhajú lány," {
		t.Errorf("cut title: %q", got)
	}
	// Text that is Windows-1252 anyway keeps its last letter.
	if got := DecodeText([]byte("Beyonc\xe9")); got != "Beyoncé" {
		t.Errorf("Windows-1252 title: %q", got)
	}
}

// Legacy defects 2 and 3: the parser keeps only the title, and handles
// apostrophes, semicolons, a missing closing quote and an empty value.
func TestICYBlockParsing(t *testing.T) {
	for _, test := range []struct {
		block, title, url string
		ok                bool
	}{
		{"StreamTitle='Queen - Don't Stop Me Now';StreamUrl='';", "Queen - Don't Stop Me Now", "", true},
		{"StreamTitle='Artist - Part 1; Part 2';", "Artist - Part 1; Part 2", "", true},
		{"StreamTitle='Guns N' Roses - Sweet; Child';StreamUrl='http://x.example/a';", "Guns N' Roses - Sweet; Child", "http://x.example/a", true},
		{"StreamTitle='Missing quote;StreamUrl='http://x.example/b';", "Missing quote", "http://x.example/b", true},
		{"StreamTitle='Missing quote at end", "Missing quote at end", "", true},
		{"StreamTitle='';", "", "", true},
		{"StreamUrl='http://x.example/c';", "", "http://x.example/c", false},
		{"StreamTitle='Padded';\x00\x00\x00\x00", "Padded", "", true},
		// The closing quote is the one followed by the next Key= or the end.
		{"StreamTitle='Foo';Bar - Baz';StreamUrl='http://x.example/d';", "Foo';Bar - Baz", "http://x.example/d", true},
		// A backslash before the closing quote is literal, not an escape
		// that lets StreamUrl leak into the title.
		{"StreamTitle='C:\\';StreamUrl='';", "C:\\", "", true},
		{"StreamTitle='Don\\'t Stop';", "Don't Stop", "", true},
		// NUL and control characters inside a title are removed without
		// losing the text after them; line breaks and tabs become spaces.
		{"StreamTitle='A\x00B\x07C - D';\x00\x00", "ABC - D", "", true},
		{"StreamTitle='A\r\nB\tC - D';", "A  B C - D", "", true},
		// A reused buffer: stale bytes of an older, longer title after the
		// NUL that ends the block are not part of the title.
		{"StreamTitle='New';\x00\x00\x00stale tail of an older longer title';", "New", "", true},
		{"StreamTitle='New';\x00StreamTitle='Old long title';", "New", "", true},
		{"StreamTitle='New';\x00tle='Old Longer Title';\x00\x00\x00", "New", "", true},
		{"StreamTitle='New';StreamUrl='http://x.example/e'; \x00StreamUrl='http://old.example/';", "New", "http://x.example/e", true},
		// Windows-1252 bytes inside an ICY block.
		{"StreamTitle='Don\x92t \x96 Stop';", "Don’t – Stop", "", true},
	} {
		meta := parseICYBlock([]byte(test.block))
		if meta.title != test.title || meta.hasTitle != test.ok || meta.streamURL != test.url {
			t.Errorf("%q: got %+v", test.block, meta)
		}
		if strings.Contains(meta.title, "StreamUrl") || strings.ContainsRune(meta.title, 0) {
			t.Errorf("%q: raw block leaked into the title %q", test.block, meta.title)
		}
	}
}

func dynamicsDB(t *testing.T) *sql.DB {
	t.Helper()
	db := metadataDB(t)
	return db
}

func observer(t *testing.T, db *sql.DB, log *TextLog, order string, ignore ...string) *Observer {
	t.Helper()
	res, err := CompileIgnore(ignore)
	if err != nil {
		t.Fatal(err)
	}
	o := &Observer{DB: db, Station: 1, Rules: Rules{Order: order, Ignore: res}, Log: log}
	coverage, err := startCoverage(context.Background(), db, 1, time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Begin(context.Background(), coverage, time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	return o
}

type storedRow struct {
	raw, artist, title     string
	noTitle, flap, ignored bool
}

func storedRows(t *testing.T, db *sql.DB) []storedRow {
	t.Helper()
	rows, err := db.Query(`SELECT raw_text,artist,title,no_title,flap,ignored FROM metadata_logs ORDER BY timestamp_epoch,id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedRow
	for rows.Next() {
		var r storedRow
		if err := rows.Scan(&r.raw, &r.artist, &r.title, &r.noTitle, &r.flap, &r.ignored); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestObserverChangeRules(t *testing.T) {
	db := dynamicsDB(t)
	o := observer(t, db, nil, OrderArtistTitle, `^www\.`, `Hudba na maximum`)
	base := time.Date(2026, 12, 10, 8, 0, 1, 0, time.UTC)
	steps := []struct {
		offset time.Duration
		raw    string
	}{
		{0, "A - One"},
		{time.Second, "A - One"},             // identical: not stored
		{time.Minute, "B - Two"},             // a change
		{61 * time.Second, "A - One"},        // back within 3 s: flapping
		{5 * time.Minute, ""},                // blank: a "no title" entry
		{5*time.Minute + time.Second, " - "}, // still blank
		{6 * time.Minute, "A - One"},         // after a long blank: a new play
		{7 * time.Minute, "www.bauermedia.sk"},
		{8 * time.Minute, "Hudba na maximum"},
	}
	for _, step := range steps {
		if _, _, err := o.Observe(context.Background(), Observation{At: base.Add(step.offset), Raw: step.raw, Source: SourceICY}); err != nil {
			t.Fatal(err)
		}
	}
	got := storedRows(t, db)
	want := []storedRow{
		{raw: "A - One", artist: "A", title: "One"},
		{raw: "B - Two", artist: "B", title: "Two", flap: true},
		{raw: "A - One", artist: "A", title: "One", flap: true},
		{noTitle: true},
		{raw: "A - One", artist: "A", title: "One"},
		{raw: "www.bauermedia.sk", title: "www.bauermedia.sk", ignored: true},
		{raw: "Hudba na maximum", title: "Hudba na maximum", ignored: true},
	}
	if len(got) != len(want) {
		t.Fatalf("rows %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: got %+v want %+v", i, got[i], want[i])
		}
	}
	var duration float64
	if err := db.QueryRow(`SELECT duration_sec FROM metadata_logs ORDER BY id LIMIT 1`).Scan(&duration); err != nil || duration != 60 {
		t.Fatalf("duration of the first title %v %v", duration, err)
	}
}

// Europa 2 sends "ARTIST - TITLE" in capitals and then "Title - Artist".
func TestObserverMergesCaseAndOrderVariants(t *testing.T) {
	db := dynamicsDB(t)
	o := observer(t, db, nil, OrderAuto)
	at := time.Date(2026, 12, 10, 8, 0, 1, 0, time.UTC)
	for i, raw := range []string{"DUA LIPA - HOUDINI", "Houdini - Dua Lipa"} {
		if _, _, err := o.Observe(context.Background(), Observation{At: at.Add(time.Duration(i) * 2 * time.Second), Raw: raw}); err != nil {
			t.Fatal(err)
		}
	}
	got := storedRows(t, db)
	if len(got) != 1 || got[0].raw != "Houdini - Dua Lipa" || got[0].artist != "Dua Lipa" || got[0].title != "Houdini" {
		t.Fatalf("merged %+v", got)
	}
}

func TestObserverSeparateFieldsAndOrder(t *testing.T) {
	db := dynamicsDB(t)
	o := observer(t, db, nil, OrderTitleArtist)
	at := time.Date(2026, 12, 10, 8, 0, 1, 0, time.UTC)
	if _, _, err := o.Observe(context.Background(), Observation{At: at, Raw: "Song - Singer"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Observe(context.Background(), Observation{At: at.Add(time.Minute), Artist: "Ünnep", Title: "Dal"}); err != nil {
		t.Fatal(err)
	}
	got := storedRows(t, db)
	if len(got) != 2 || got[0].artist != "Singer" || got[0].title != "Song" || got[1].raw != "Ünnep - Dal" || got[1].artist != "Ünnep" {
		t.Fatalf("rows %+v", got)
	}
}

// Legacy defect 7: a database error never loses the text line, and the
// row is retried.
func TestObserverKeepsTextLineWhenTheDatabaseFails(t *testing.T) {
	db := dynamicsDB(t)
	dir := t.TempDir()
	log, err := OpenTextLog(dir, "Test", "http://user:secret@radio.example/live?token=x", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	o := observer(t, db, log, "")
	if _, err := db.Exec(`ALTER TABLE metadata_logs RENAME TO broken`); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 10, 8, 15, 3, 0, time.UTC)
	if _, stored, err := o.Observe(context.Background(), Observation{At: at, Raw: "Artist - Title"}); err != nil || !stored {
		t.Fatalf("observe: %v %v", stored, err)
	}
	if o.Pending() != 1 {
		t.Fatalf("pending %d", o.Pending())
	}
	if _, err := db.Exec(`ALTER TABLE broken RENAME TO metadata_logs`); err != nil {
		t.Fatal(err)
	}
	o.Flush(context.Background())
	if o.Pending() != 0 || len(storedRows(t, db)) != 1 {
		t.Fatalf("retry: pending %d rows %v", o.Pending(), storedRows(t, db))
	}
	content, err := os.ReadFile(filepath.Join(dir, "2026-12-10.txt"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	if !strings.HasSuffix(text, "2026-12-10T08:15:03Z\tArtist - Title\n") || strings.Contains(text, "secret") || strings.Contains(text, "token") ||
		!strings.Contains(text, "# Stream: http://radio.example/live?…\n") || !strings.Contains(text, "Times are UTC") {
		t.Fatalf("log:\n%s", text)
	}
}

func TestReconnectDoesNotDuplicateAndCarries(t *testing.T) {
	db := dynamicsDB(t)
	ctx := context.Background()
	o := &Observer{DB: db, Station: 1}
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	first, _ := startCoverage(ctx, db, 1, start)
	if err := o.Begin(ctx, first, start); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Observe(ctx, Observation{At: start.Add(time.Second), Raw: "Same"}); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?`, epochOf(start.Add(10*time.Second)), first)
	// A new tracker (a restart): the Observer is new too.
	o = &Observer{DB: db, Station: 1}
	second, _ := startCoverage(ctx, db, 1, start.Add(time.Minute))
	if err := o.Begin(ctx, second, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, stored, err := o.Observe(ctx, Observation{At: start.Add(time.Minute + time.Second), Raw: "Same"}); err != nil || stored {
		t.Fatalf("stored again: %v %v", stored, err)
	}
	_, _ = db.Exec(`UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?`, epochOf(start.Add(2*time.Minute)), second)
	if n := len(storedRows(t, db)); n != 1 {
		t.Fatalf("%d rows", n)
	}
	// The carried title is known in the second connection.
	track, err := AtCovered(ctx, db, 1, start.Add(90*time.Second), start.Add(time.Minute))
	if err != nil || track.Raw != "Same" {
		t.Fatalf("carried title: %+v %v", track, err)
	}
}

// Burst back-dating: with icy-br known, a title that arrives in the
// connect burst is stamped where its audio was, not at arrival.
func TestICYBurstTitlesAreBackDated(t *testing.T) {
	db := dynamicsDB(t)
	// One second of audio precedes the title, then nine more seconds arrive
	// in the burst. The title must be placed relative to the final anchor.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "16000")
		w.Header().Set("icy-br", "128")
		_, _ = w.Write(icyBlock(string(make([]byte, 16000)), "StreamTitle='Burst - Title';"))
		for i := 0; i < 9; i++ {
			_, _ = w.Write(append(make([]byte, 16000), 0))
		}
		w.(http.Flusher).Flush()
		time.Sleep(3200 * time.Millisecond)
		for i := 0; i < 3; i++ {
			_, _ = w.Write(append(make([]byte, 16000), 0))
		}
		_, _ = w.Write(icyBlock(string(make([]byte, 16000)), "StreamTitle='Live - Title';"))
	}))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	before := time.Now()
	_ = tracker.readOnce(context.Background())
	var epoch float64
	var late bool
	if err := db.QueryRow(`SELECT timestamp_epoch,late FROM metadata_logs`).Scan(&epoch, &late); err != nil {
		t.Fatal(err)
	}
	if ahead := before.Sub(epochTime(epoch)); ahead < 8*time.Second || ahead > 12*time.Second || late {
		t.Fatalf("stamped %v before arrival, late=%v", ahead, late)
	}
	if err := db.QueryRow(`SELECT timestamp_epoch,late FROM metadata_logs WHERE raw_text='Live - Title'`).Scan(&epoch, &late); err != nil {
		t.Fatal(err)
	}
	if offset := epochTime(epoch).Sub(before); offset < 3*time.Second || offset > 5*time.Second || late {
		t.Fatalf("paced title stamped %v after connect, late=%v", offset, late)
	}
	// Without icy-br the arrival time is kept and the title is marked late.
	db2 := dynamicsDB(t)
	server2 := icyServer(t, "", 1000, "StreamTitle='Burst - Title';")
	tracker2, _ := NewTracker(db2, 1, server2.URL)
	tracker2.AllowPrivate = true
	_ = tracker2.readOnce(context.Background())
	if err := db2.QueryRow(`SELECT late FROM metadata_logs`).Scan(&late); err != nil || !late {
		t.Fatalf("late flag %v %v", late, err)
	}
}

// Legacy defects 5, 6, 8 and 11: one file per UTC day with a header written
// once, a torn last line closed, no truncation, and concurrent appends that
// never interleave.
func TestTextLogFilesAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-12-10.txt")
	if err := os.WriteFile(path, []byte("# earlier header\n2026-12-10T00:00:01Z\tTorn"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := OpenTextLog(dir, "Station", "http://radio.example/", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenTextLog(dir, "Station", "http://radio.example/", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("two writers for one directory")
	}
	var wg sync.WaitGroup
	at := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	for w, log := range []*TextLog{a, b} {
		wg.Add(1)
		go func(w int, log *TextLog) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = log.Append(LogEntry{At: at.Add(time.Duration(i) * time.Second), Raw: strings.Repeat(string(rune('a'+w)), 50)})
			}
		}(w, log)
	}
	wg.Wait()
	// Past midnight: a new file whose header names the title still playing.
	if err := a.Append(LogEntry{At: time.Date(2026, 12, 11, 0, 0, 5, 0, time.UTC), Raw: "Next day"}); err != nil {
		t.Fatal(err)
	}
	if err := errorsJoin(a.Close(), b.Close()); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	if lines[0] != "# earlier header" || lines[1] != "2026-12-10T00:00:01Z\tTorn" || len(lines) != 402 {
		t.Fatalf("%d lines, start %q", len(lines), lines[:2])
	}
	line := regexp.MustCompile("^2026-12-10T01:0[0-9]:[0-9]{2}Z\t(a{50}|b{50})$")
	for _, l := range lines[2:] {
		if !line.MatchString(l) {
			t.Fatalf("interleaved or broken line %q", l)
		}
	}
	next, _ := os.ReadFile(filepath.Join(dir, "2026-12-11.txt"))
	if !strings.HasPrefix(string(next), "# OASA title log: Station\n") || strings.Count(string(next), "# OASA title log") != 1 ||
		!strings.Contains(string(next), "# Playing at 2026-12-11T00:00:00Z: ") || !strings.HasSuffix(string(next), "\tNext day\n") {
		t.Fatalf("next day:\n%s", next)
	}
}

func errorsJoin(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Legacy defect 9 and the track list rules.
func TestLogFilterFormats(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	entries := []LogEntry{
		{At: at, Raw: "A - One"},
		{At: at.Add(time.Minute), NoTitle: true},
		{At: at.Add(time.Minute + time.Second), Raw: "A - One"}, // blank < 3 s: same play
		{At: at.Add(2 * time.Minute), Raw: "Slogan", Ignored: true},
		{At: at.Add(3 * time.Minute), NoTitle: true},
		{At: at.Add(4 * time.Minute), Raw: "A - One"}, // blank 1 min: a new play
		{At: at.Add(5 * time.Minute), Raw: "B\tTwo"},
		{At: at.Add(5*time.Minute + time.Second), Raw: "C", Flap: true},
	}
	render := func(format string) string {
		f := LogFilter{Format: format}
		var out []string
		for _, e := range entries {
			if line, ok := f.Line(e); ok {
				out = append(out, line)
			}
		}
		return strings.Join(out, "\n")
	}
	if got := render(FormatTracklist); got != "A - One\nA - One\nB Two" {
		t.Fatalf("track list:\n%s", got)
	}
	want := "2026-12-10T08:00:00Z\tA - One\n2026-12-10T08:01:00Z\t-\n2026-12-10T08:01:01Z\tA - One\n2026-12-10T08:03:00Z\t-\n" +
		"2026-12-10T08:04:00Z\tA - One\n2026-12-10T08:05:00Z\tB Two\n2026-12-10T08:05:01Z\tC"
	if got := render(FormatTimestamps); got != want {
		t.Fatalf("timestamps:\n%s", got)
	}
}

func TestCompileIgnoreLimits(t *testing.T) {
	if _, err := CompileIgnore([]string{"("}); err == nil {
		t.Fatal("invalid expression accepted")
	}
	many := make([]string, 21)
	for i := range many {
		many[i] = "x"
	}
	if _, err := CompileIgnore(many); err == nil {
		t.Fatal("21 patterns accepted")
	}
	if _, err := CompileIgnore([]string{strings.Repeat("a", 201)}); err == nil {
		t.Fatal("long pattern accepted")
	}
}

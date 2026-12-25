package metadata

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fileBody is a title log file without its comment lines.
func fileBody(t *testing.T, dir, day string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, day+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, line := range strings.SplitAfter(string(data), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			out.WriteString(line)
		}
	}
	return out.String()
}

// renderedBody renders the stored rows of station 1 as a download does.
func renderedBody(t *testing.T, o *Observer, format string) string {
	t.Helper()
	rows, err := o.DB.Query(`SELECT timestamp_epoch,raw_text,artist,title,no_title,flap,ignored FROM metadata_logs ORDER BY timestamp_epoch,id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	filter := LogFilter{Format: format}
	var out strings.Builder
	for rows.Next() {
		var epoch float64
		var raw, artist, title string
		var noTitle, flap, ignored bool
		if err := rows.Scan(&epoch, &raw, &artist, &title, &noTitle, &flap, &ignored); err != nil {
			t.Fatal(err)
		}
		if line, ok := filter.Line(LogEntry{At: epochTime(epoch), Raw: DisplayText(raw, artist, title), NoTitle: noTitle, Flap: flap, Ignored: ignored}); ok {
			out.WriteString(line + "\n")
		}
	}
	return out.String()
}

// Europa 2 live test: the two versions of a song differ in punctuation and
// "&"/"and" too; they are one entry, the proper-case version wins, the
// artist and title are right, every line reads "Artist - Title", and the
// file equals the download rendered from the database.
func TestEuropa2VersionsMergeAndFileMatchesDownload(t *testing.T) {
	db := dynamicsDB(t)
	dir := t.TempDir()
	log, err := OpenTextLog(dir, "Europa 2", "https://radio.example/europa2", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	o := observer(t, db, log, OrderAuto)
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 8, 1, 0, 0, time.UTC)
	for _, step := range []struct {
		after time.Duration
		raw   string
	}{
		{0, "PANIC AT THE DISCO - HIGH HOPES"},
		{time.Second, "High Hopes - Panic! At The Disco"},
		{time.Minute, "KYGO & AVA MAX - BEFORE YOU KNOW IT"},
		{time.Minute + time.Second, "Before You Know It - Kygo and Ava Max"},
		// The proper-case version first: the learned order reads it right.
		{2 * time.Minute, "Perfect Man - Teddy Swims"},
		{2*time.Minute + time.Second, "TEDDY SWIMS - PERFECT MAN"},
		// A song without a version in capitals uses the learned order.
		{3 * time.Minute, "Nice To Meet You - Myles Smith"},
	} {
		if _, _, err := o.Observe(ctx, Observation{At: at.Add(step.after), Raw: step.raw}); err != nil {
			t.Fatal(err)
		}
	}
	o.Flush(ctx)
	got := storedRows(t, db)
	want := []storedRow{
		{raw: "High Hopes - Panic! At The Disco", artist: "Panic! At The Disco", title: "High Hopes"},
		{raw: "Before You Know It - Kygo and Ava Max", artist: "Kygo and Ava Max", title: "Before You Know It"},
		{raw: "Perfect Man - Teddy Swims", artist: "Teddy Swims", title: "Perfect Man"},
		{raw: "Nice To Meet You - Myles Smith", artist: "Myles Smith", title: "Nice To Meet You"},
	}
	if len(got) != len(want) {
		t.Fatalf("rows %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("row %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	file := fileBody(t, dir, "2026-12-10")
	wantFile := "2026-12-10T08:01:00Z\tPanic! At The Disco - High Hopes\n" +
		"2026-12-10T08:02:00Z\tKygo and Ava Max - Before You Know It\n" +
		"2026-12-10T08:03:00Z\tTeddy Swims - Perfect Man\n" +
		"2026-12-10T08:04:00Z\tMyles Smith - Nice To Meet You\n"
	if file != wantFile {
		t.Fatalf("file:\n%s", file)
	}
	if rendered := renderedBody(t, o, FormatTimestamps); rendered != file {
		t.Fatalf("download differs from the file:\n%s", rendered)
	}

	// After a restart the learned order is read back from the database, so
	// the first title (connected mid-song, no version in capitals) is
	// split right.
	restarted := observer(t, db, nil, OrderAuto)
	if _, _, err := restarted.Observe(ctx, Observation{At: at.Add(time.Hour), Raw: "Where Is My Husband - Raye"}); err != nil {
		t.Fatal(err)
	}
	if last := storedRows(t, db); last[len(last)-1].artist != "Raye" {
		t.Fatalf("after restart %+v", last[len(last)-1])
	}
}

// When the text line was already written, a later version that would
// change its text does not rewrite the database either.
func TestMergeAfterTheLineIsWrittenKeepsFileAndDatabaseEqual(t *testing.T) {
	db := dynamicsDB(t)
	dir := t.TempDir()
	log, err := OpenTextLog(dir, "Europa 2", "https://radio.example/europa2", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	o := observer(t, db, log, OrderAuto)
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 8, 1, 0, 0, time.UTC)
	if _, _, err := o.Observe(ctx, Observation{At: at, Raw: "RAYE - WHERE IS MY HUSBAND"}); err != nil {
		t.Fatal(err)
	}
	o.Flush(ctx) // the line is written
	if _, _, err := o.Observe(ctx, Observation{At: at.Add(time.Second), Raw: "Where Is My Husband - Raye"}); err != nil {
		t.Fatal(err)
	}
	o.Flush(ctx)
	if file, rendered := fileBody(t, dir, "2026-12-10"), renderedBody(t, o, FormatTimestamps); file != rendered || len(storedRows(t, db)) != 1 {
		t.Fatalf("file %q, download %q", file, rendered)
	}
}

// Ogg/ID3 TITLE "Artist - Title" without ARTIST is split like ICY.
func TestTitleOnlyCommentsAreSplit(t *testing.T) {
	db := dynamicsDB(t)
	o := observer(t, db, nil, "")
	if _, _, err := o.Observe(context.Background(), Observation{At: time.Date(2026, 12, 10, 8, 1, 0, 0, time.UTC), Title: "DJ Bobo - Freedom", Source: SourceOgg}); err != nil {
		t.Fatal(err)
	}
	if got := storedRows(t, db); len(got) != 1 || got[0].artist != "DJ Bobo" || got[0].title != "Freedom" || got[0].raw != "DJ Bobo - Freedom" {
		t.Fatalf("rows %+v", got)
	}
}

// A station that never sent a title gets no lone "-" entry; a blank after
// a title is still stored.
func TestNoLoneBlankWithoutAnEarlierTitle(t *testing.T) {
	db := dynamicsDB(t)
	o := observer(t, db, nil, "")
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 8, 1, 0, 0, time.UTC)
	for i, raw := range []string{"", " - ", "Song - Artist", ""} {
		if _, _, err := o.Observe(ctx, Observation{At: at.Add(time.Duration(i) * time.Minute), Raw: raw}); err != nil {
			t.Fatal(err)
		}
	}
	if got := storedRows(t, db); len(got) != 2 || got[0].raw != "Song - Artist" || !got[1].noTitle {
		t.Fatalf("rows %+v", got)
	}
}

// A coverage row created after Begin (the database was failing at connect
// time) still gets the carried title and the back-dated start.
func TestLateCoverageRowGetsCarryAndBackDatedStart(t *testing.T) {
	db := dynamicsDB(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	o := &Observer{DB: db, Station: 1}
	first, _ := startCoverage(ctx, db, 1, start)
	if err := o.Begin(ctx, first, start); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Observe(ctx, Observation{At: start.Add(time.Second), Raw: "Song A"}); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?`, epochOf(start.Add(10*time.Second)), first)
	// Reconnect without a coverage row.
	o = &Observer{DB: db, Station: 1}
	connected := start.Add(time.Minute)
	if err := o.Begin(ctx, 0, connected); err != nil {
		t.Fatal(err)
	}
	if _, stored, err := o.Observe(ctx, Observation{At: connected.Add(-5 * time.Second), Raw: "Song A"}); err != nil || stored {
		t.Fatalf("stored again: %v %v", stored, err)
	}
	if _, _, err := o.Observe(ctx, Observation{At: connected.Add(-3 * time.Second), Raw: "Song B"}); err != nil {
		t.Fatal(err)
	}
	second, err := startCoverage(ctx, db, 1, connected)
	if err != nil {
		t.Fatal(err)
	}
	o.SetCoverage(ctx, second)
	_, _ = db.Exec(`UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?`, epochOf(connected.Add(time.Minute)), second)
	var carried int64
	var startEpoch float64
	if err := db.QueryRow(`SELECT COALESCE(carried_id,0),start_epoch FROM go_metadata_coverage WHERE id=?`, second).Scan(&carried, &startEpoch); err != nil {
		t.Fatal(err)
	}
	if carried == 0 || epochTime(startEpoch) != connected.Add(-3*time.Second) {
		t.Fatalf("carried %d, start %v", carried, epochTime(startEpoch))
	}
}

// A cut comment block (a large picture before TITLE) is not a "no title";
// a complete block without TITLE/ARTIST still is.
func TestOggPartialCommentsAreNotBlank(t *testing.T) {
	full := vorbisComments("METADATA_BLOCK_PICTURE=xxxxxxxx", "TITLE=Song")
	cut := full[:len(full)-8]
	if _, ok, complete := parseVorbisComments(cut); !ok || complete {
		t.Fatalf("cut block: ok %v complete %v", ok, complete)
	}
	var stream []byte
	stream = append(stream, oggPage(1, 0x02, []byte("\x01vorbis....identification"))...)
	stream = append(stream, oggPage(1, 0, append([]byte("\x03vorbis"), cut...))...)
	stream = append(stream, oggPage(2, 0x02, []byte("\x01vorbis....identification"))...)
	stream = append(stream, oggPage(2, 0, append([]byte("\x03vorbis"), vorbisComments("ENCODER=x")...))...)
	var got []OggComments
	_ = ReadOgg(bytes.NewReader(stream), func(c OggComments) error { got = append(got, c); return nil })
	if len(got) != 1 || got[0] != (OggComments{}) {
		t.Fatalf("comments %+v", got)
	}
}

// Of the titles in the first HLS playlist only the one playing at connect
// is stored; the others had ended.
func TestCurrentDateRange(t *testing.T) {
	now := time.Date(2026, 12, 10, 11, 5, 18, 0, time.UTC)
	ranges := []DateRange{
		{ID: "a", Start: now.Add(-3 * time.Minute)},
		{ID: "b", Start: now.Add(-40 * time.Second)},
		{ID: "c", Start: now.Add(time.Minute)},
	}
	if got := currentDateRange(ranges, now); got != 1 {
		t.Fatalf("current %d", got)
	}
	if got := currentDateRange([]DateRange{{ID: "x"}, {ID: "y"}}, now); got != 1 {
		t.Fatalf("undated current %d", got)
	}
	if got := currentDateRange(nil, now); got != -1 {
		t.Fatalf("empty %d", got)
	}
}

func TestRedactCredentialsUpToTheLastAt(t *testing.T) {
	got := redactCredentials(`Get "http://user:p@ss@host.example/x?y=1": EOF`)
	if strings.Contains(got, "ss@") || strings.Contains(got, "user") || !strings.Contains(got, "http://host.example/x?y=1") {
		t.Fatalf("redacted %q", got)
	}
	if got := redactCredentials("see https://a.example/p@q and http://b.example"); got != "see https://a.example/p@q and http://b.example" {
		t.Fatalf("path changed: %q", got)
	}
}

// One response without metadata (a failover page) gets the normal
// backoff; only a stream that keeps answering so waits 10 minutes.
func TestNoMetadataWaitSteps(t *testing.T) {
	if noMetadataWait(1, 2*time.Second) != 2*time.Second || noMetadataWait(2, 4*time.Second) != 4*time.Second || noMetadataWait(3, time.Second) != 10*time.Minute {
		t.Fatal("wait steps")
	}
}

// The directory entry of a new day file is fsynced with its first line.
func TestTextLogSyncsNewDirectories(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "station", "metadata")
	log, err := OpenTextLog(dir, "S", "https://radio.example/s", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if err := log.Append(LogEntry{At: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC), Raw: "A - B"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Sync(true); err != nil {
		t.Fatal(err)
	}
	log.mu.Lock()
	pending := len(log.dirs)
	log.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d directories not fsynced", pending)
	}
}

// writeInterruptedTitle stores and logs A at 23:55, an interruption at
// 23:56:00, A again one second later and another title after midnight.
func writeInterruptedTitle(t *testing.T, format, interruption string) (*Observer, string) {
	t.Helper()
	dir := t.TempDir()
	log, err := OpenTextLog(dir, "Test", "https://radio.example/live", format)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	o := observer(t, dynamicsDB(t), log, OrderArtistTitle)
	for _, step := range []struct{ at, raw string }{
		{"2026-12-10T23:55:00Z", "Artist - Long Song"},
		{"2026-12-10T23:56:00Z", interruption},
		{"2026-12-10T23:56:01Z", "Artist - Long Song"},
		{"2026-12-11T00:03:00Z", "Other - Next"},
	} {
		at, err := time.Parse(time.RFC3339, step.at)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := o.Observe(context.Background(), Observation{At: at, Raw: step.raw, Source: SourceICY}); err != nil {
			t.Fatal(err)
		}
	}
	o.Flush(context.Background())
	return o, dir
}

// The title that came back after a short interruption is the one playing at
// midnight, not the interruption.
func TestTitleFileNamesTheReturnedTitleAtMidnight(t *testing.T) {
	for _, interruption := range []string{"Radio Jingle", ""} {
		_, dir := writeInterruptedTitle(t, FormatTimestamps, interruption)
		data, err := os.ReadFile(filepath.Join(dir, "2026-12-11.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "# Playing at 2026-12-11T00:00:00Z: Artist - Long Song (since ") {
			t.Errorf("interruption %q: the file of the next day is\n%s", interruption, data)
		}
	}
}

// A track list file leaves the interruption out, as the download rendered
// from the database does.
func TestTrackListFileLeavesFlappingTitlesOut(t *testing.T) {
	o, dir := writeInterruptedTitle(t, FormatTracklist, "Radio Jingle")
	file := fileBody(t, dir, "2026-12-10") + fileBody(t, dir, "2026-12-11")
	if rendered := renderedBody(t, o, FormatTracklist); file != rendered {
		t.Errorf("the file has %q, the download %q", file, rendered)
	}
}

// A title that takes over for good after the old one came back for a moment
// is a new entry: only the short exchange at the change is flapping, in the
// file, in the database and in the download.
func TestTitleThatStaysAfterFlappingIsListed(t *testing.T) {
	for _, test := range []struct {
		name string
		raws []string
		want string
	}{
		{"the new title stays", []string{"A - Old", "B - New", "A - Old", "B - New"}, "A - Old\nB - New\nC - Last\n"},
		{"the old title stays", []string{"A - Old", "B - New", "A - Old", "B - New", "A - Old"}, "A - Old\nC - Last\n"},
		{"the new title stays at the third try", []string{"A - Old", "B - New", "A - Old", "B - New", "A - Old", "B - New"},
			"A - Old\nB - New\nC - Last\n"},
	} {
		dir := t.TempDir()
		log, err := OpenTextLog(dir, "Test", "https://radio.example/live", FormatTracklist)
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		o := observer(t, dynamicsDB(t), log, OrderArtistTitle)
		at := time.Date(2026, 12, 10, 8, 10, 0, 0, time.UTC)
		observe := func(raw string) {
			t.Helper()
			if _, _, err := o.Observe(context.Background(), Observation{At: at, Raw: raw, Source: SourceICY}); err != nil {
				t.Fatal(err)
			}
		}
		for i, raw := range test.raws {
			observe(raw)
			at = at.Add(time.Second)
			if i == 0 {
				at = at.Add(4 * time.Minute)
			}
		}
		at = at.Add(4 * time.Minute)
		observe("C - Last")
		o.Flush(context.Background())
		if file := fileBody(t, dir, "2026-12-10"); file != test.want {
			t.Errorf("%s: the file has %q, want %q", test.name, file, test.want)
		}
		if rendered := renderedBody(t, o, FormatTracklist); rendered != test.want {
			t.Errorf("%s: the download has %q, want %q", test.name, rendered, test.want)
		}
	}
}

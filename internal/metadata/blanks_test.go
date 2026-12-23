package metadata

import (
	"bytes"
	"context"
	"errors"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A source that clears its title ends the previous track in every source,
// not only ICY: an empty ID3 title frame (in-band or in HLS segments), an
// HLS EXT-X-DATERANGE with an empty X-TITLE and a new Ogg chain without
// TITLE/ARTIST are all "no title" observations. Tags that carry no title
// frame at all (timestamps, ad markers) are still ignored.
func TestBlanksEndTracksInEverySource(t *testing.T) {
	frames, _, err := ParseID3(buildID3(4, false, false, id3Frame{"TIT2", latin1Text("")}))
	if err != nil {
		t.Fatal(err)
	}
	if obs, ok := id3Observation(frames); !ok || obs.Artist != "" || obs.Title != "" {
		t.Fatalf("empty ID3 title: %+v %v", obs, ok)
	}
	frames, _, err = ParseID3(buildID3(4, false, false, id3Frame{"TXXX", latin1Text("timestamp\x00123")}))
	if err != nil {
		t.Fatal(err)
	}
	if obs, ok := id3Observation(frames); ok {
		t.Fatalf("tag without a title frame: %+v", obs)
	}
	// A later non-empty frame of the same kind wins over an empty one.
	frames, _, _ = ParseID3(buildID3(4, false, false, id3Frame{"TIT2", latin1Text("")}, id3Frame{"TIT2", latin1Text("Song")}))
	if frames["TIT2"] != "Song" {
		t.Fatalf("frames %v", frames)
	}

	base, _ := url.Parse("https://radio.example/live/index.m3u8")
	p, err := ParsePlaylist(base, []byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n"+
		"#EXT-X-DATERANGE:ID=\"a\",START-DATE=\"2026-12-10T08:00:00Z\",X-ARTIST=\"Artist\",X-TITLE=\"Song\"\n"+
		"#EXT-X-DATERANGE:ID=\"b\",START-DATE=\"2026-12-10T08:03:00Z\",X-TITLE=\"\"\n"+
		"#EXT-X-DATERANGE:ID=\"ad\",START-DATE=\"2026-12-10T08:04:00Z\",CLASS=\"ad\"\n"+
		"#EXTINF:6,\na.aac\n"))
	if err != nil || len(p.DateRanges) != 2 || p.DateRanges[1].ID != "b" || p.DateRanges[1].Title != "" || p.DateRanges[1].Artist != "" {
		t.Fatalf("date ranges %+v %v", p.DateRanges, err)
	}

	var stream []byte
	for i, comments := range [][]string{{"ARTIST=Artist", "TITLE=Song"}, {"ENCODER=jingle"}} {
		serial := uint32(200 + i)
		stream = append(stream, oggPage(serial, 0x02, []byte("\x01vorbis....identification"))...)
		comment := append([]byte("\x03vorbis"), vorbisComments(comments...)...)
		stream = append(stream, oggPage(serial, 0, comment, []byte("\x05vorbis setup"))...)
		stream = append(stream, oggPage(serial, 0x04, bytes.Repeat([]byte{0x66}, 100))...)
	}
	var got []OggComments
	_ = ReadOgg(bytes.NewReader(stream), func(c OggComments) error { got = append(got, c); return nil })
	if len(got) != 2 || got[0].Title != "Song" || got[1] != (OggComments{}) {
		t.Fatalf("ogg chains %+v", got)
	}

	// The Observer turns such an observation into a "no title" entry, and
	// the same title afterwards is a new play (A→blank→A).
	db := dynamicsDB(t)
	o := observer(t, db, nil, "")
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for i, obs := range []Observation{{Artist: "Artist", Title: "Song"}, {}, {Artist: "Artist", Title: "Song"}} {
		obs.At = at.Add(time.Duration(i) * time.Minute)
		if _, stored, err := o.Observe(context.Background(), obs); err != nil || !stored {
			t.Fatalf("observation %d: %v %v", i, stored, err)
		}
	}
	rows := storedRows(t, db)
	if len(rows) != 3 || !rows[1].noTitle || rows[1].raw != "" || rows[2].raw != "Artist - Song" {
		t.Fatalf("rows %+v", rows)
	}
}

// Legacy defect 7 at the tracker level: while the database fails (the
// coverage row cannot be created, the last title cannot be read, inserts
// fail), the connection goes on, every title reaches the text log, and the
// rows are stored once the database works again.
func TestTrackerKeepsReadingWhenTheDatabaseFails(t *testing.T) {
	db := dynamicsDB(t)
	if _, err := db.Exec(`ALTER TABLE metadata_logs RENAME TO broken_logs; ALTER TABLE go_metadata_coverage RENAME TO broken_coverage`); err != nil {
		t.Fatal(err)
	}
	var data []byte
	data = append(data, icyBlock("abcd", "StreamTitle='Artist - One';")...)
	data = append(data, icyBlock("efgh", "StreamTitle='Artist - Two';")...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	dir := t.TempDir()
	log, err := OpenTextLog(dir, "Test", server.URL, FormatTracklist)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	defer tracker.client.CloseIdleConnections()
	tracker.Observer.Log = log
	if err := tracker.readOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("the connection should end with the stream, not the database: %v", err)
	}
	tracker.Observer.Flush(context.Background()) // a track list line waits for a quick change
	if err := log.Sync(true); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, time.Now().UTC().Format("2006-01-02")+".txt"))
	if err != nil || !strings.HasSuffix(string(content), "Artist - One\nArtist - Two\n") {
		t.Fatalf("text log %q %v", content, err)
	}
	if tracker.Observer.Pending() != 2 {
		t.Fatalf("pending %d", tracker.Observer.Pending())
	}
	if _, err := db.Exec(`ALTER TABLE broken_logs RENAME TO metadata_logs; ALTER TABLE broken_coverage RENAME TO go_metadata_coverage`); err != nil {
		t.Fatal(err)
	}
	tracker.Observer.Flush(context.Background())
	rows := storedRows(t, db)
	if tracker.Observer.Pending() != 0 || len(rows) != 2 || rows[0].raw != "Artist - One" || rows[1].raw != "Artist - Two" {
		t.Fatalf("retried rows %+v", rows)
	}
}

// Metadata disconnects and errors are logged once a minute per station
// and topic, without URL credentials.
func TestLogLimitedRateAndCredentials(t *testing.T) {
	var buf bytes.Buffer
	stdlog.SetOutput(&buf)
	defer stdlog.SetOutput(os.Stderr)
	err := errors.New(`Get "https://user:secret@radio.example/live?x=1": EOF`)
	LogLimited(987654, "disconnected", err)
	LogLimited(987654, "disconnected", err)
	LogLimited(987654, "title log", err)
	out := buf.String()
	if strings.Count(out, "\n") != 2 || strings.Contains(out, "secret") || strings.Contains(out, "user:") ||
		!strings.Contains(out, "station 987654 metadata: disconnected: Get \"https://radio.example/live?x=1\": EOF") {
		t.Fatalf("log:\n%s", out)
	}
}

// A written line has an fsync scheduled at most 10 seconds later even when
// nothing else follows, and a failed write (a full disk) does not stop the
// log: the next line reopens the file.
func TestTextLogSchedulesSyncAndRecoversFromWriteErrors(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenTextLog(dir, "Test", "http://radio.example/live", FormatTimestamps)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	if err := l.Append(LogEntry{At: at, Raw: "One"}); err != nil {
		t.Fatal(err)
	}
	// The first line is fsynced at once (no fsync for 10 s); the second
	// waits for the timer.
	if err := l.Append(LogEntry{At: at.Add(time.Second), Raw: "Two"}); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	armed := l.timer != nil && l.dirty
	l.mu.Unlock()
	if !armed {
		t.Fatal("no fsync scheduled for a dirty log")
	}
	// Simulate a failing disk: the handle is gone under the log.
	l.mu.Lock()
	_ = l.file.Close()
	l.mu.Unlock()
	if err := l.Append(LogEntry{At: at.Add(2 * time.Second), Raw: "Lost"}); err == nil {
		t.Fatal("write error not reported")
	}
	if err := l.Append(LogEntry{At: at.Add(3 * time.Second), Raw: "Three"}); err != nil {
		t.Fatalf("log did not recover: %v", err)
	}
	content, _ := os.ReadFile(filepath.Join(dir, "2026-12-10.txt"))
	if !strings.HasSuffix(string(content), "08:00:01Z\tTwo\n2026-12-10T08:00:03Z\tThree\n") || strings.Count(string(content), "# OASA") != 1 {
		t.Fatalf("log:\n%s", content)
	}
}

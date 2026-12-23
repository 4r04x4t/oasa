package metadata

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParsePlaylist(t *testing.T) {
	base, _ := url.Parse("https://radio.example/live/master.m3u8")
	master, err := ParsePlaylist(base, []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS=\"mp4a.40.2\"\nhigh/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=64000\n/low/index.m3u8\n"))
	if err != nil || len(master.Variants) != 2 || master.Variants[1] != (Variant{URL: "https://radio.example/low/index.m3u8", Bandwidth: 64000}) ||
		master.Variants[0].URL != "https://radio.example/live/high/index.m3u8" {
		t.Fatalf("master: %+v %v", master, err)
	}
	media, err := ParsePlaylist(base, []byte("#EXTM3U\r\n#EXT-X-TARGETDURATION:6\r\n#EXT-X-MEDIA-SEQUENCE:41\r\n#EXTINF:6.0,\r\nseg41.aac\r\n#EXTINF:6.0,\r\nhttps://cdn.example/seg42.aac\r\n#EXT-X-ENDLIST\r\n"))
	if err != nil || media.Sequence != 41 || media.Target != 6*time.Second || !media.Ended ||
		strings.Join(media.Segments, " ") != "https://radio.example/live/seg41.aac https://cdn.example/seg42.aac" {
		t.Fatalf("media: %+v %v", media, err)
	}
	encrypted, err := ParsePlaylist(base, []byte("#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF:6,\na.ts\n"))
	if err != nil || !encrypted.Encrypted {
		t.Fatalf("encrypted: %+v %v", encrypted, err)
	}
	if _, err := ParsePlaylist(base, []byte("ICY 200 OK\n")); !errors.Is(err, ErrNotPlaylist) {
		t.Fatalf("not a playlist: %v", err)
	}
	if _, err := ParsePlaylist(base, []byte("#EXTM3U\n#EXTINF:6,\nftp://x.example/a.ts\n")); err == nil {
		t.Fatal("non-http segment accepted")
	}
}

func TestPlaylistProgrammeDateTimes(t *testing.T) {
	base, _ := url.Parse("https://radio.example/live.m3u8")
	p, err := ParsePlaylist(base, []byte("#EXTM3U\n"+
		"#EXT-X-PROGRAM-DATE-TIME:2026-10-25T02:59:54+02:00\n"+
		"#EXTINF:6,\na.aac\n#EXTINF:5.5,\nb.aac\n"+
		"#EXT-X-DISCONTINUITY\n#EXTINF:6,\nc.aac\n"+
		"#EXT-X-PROGRAM-DATE-TIME:2026-10-25T02:00:06+01:00\n#EXTINF:6,\nd.aac\n"))
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 10, 25, 0, 59, 54, 0, time.UTC)
	if len(p.SegmentTimes) != 4 || !p.SegmentTimes[0].Equal(first) ||
		!p.SegmentTimes[1].Equal(first.Add(6*time.Second)) || !p.SegmentTimes[2].IsZero() ||
		!p.SegmentTimes[3].Equal(first.Add(12*time.Second)) {
		t.Fatalf("segment times: %v", p.SegmentTimes)
	}
}

func TestHLSInitialRangeUsesStartTime(t *testing.T) {
	db := dynamicsDB(t)
	start := time.Now().UTC().Add(-40 * time.Second).Truncate(time.Second)
	fetch := func(_ context.Context, address string, _ int64) ([]byte, string, error) {
		if strings.HasSuffix(address, ".m3u8") {
			playlist := fmt.Sprintf("#EXTM3U\n#EXT-X-DATERANGE:ID=\"old\",START-DATE=\"%s\",X-TITLE=\"Old\"\n"+
				"#EXT-X-DATERANGE:ID=\"current\",START-DATE=\"%s\",X-ARTIST=\"Artist\",X-TITLE=\"Song\"\n"+
				"#EXT-X-DATERANGE:ID=\"future\",START-DATE=\"%s\",X-TITLE=\"Future\"\n"+
				"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:6,\nsegment.aac\n#EXT-X-ENDLIST\n",
				start.Add(-time.Minute).Format(time.RFC3339), start.Format(time.RFC3339),
				start.Add(time.Minute).Format(time.RFC3339), start.Add(-6*time.Second).Format(time.RFC3339))
			return []byte(playlist), address, nil
		}
		return id3Tag(map[string]string{"TPE1": "Artist", "TIT2": "Old"}), address, nil
	}
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/live.m3u8",
		Fetch: fetch, StoreTracks: true, Observer: &Observer{DB: db, Station: 1}}
	_ = tracker.readOnce(context.Background())
	var epoch float64
	var raw string
	if err := db.QueryRow("SELECT timestamp_epoch,raw_text FROM metadata_logs").Scan(&epoch, &raw); err != nil {
		t.Fatal(err)
	}
	if !epochTime(epoch).Equal(start) || raw != "Artist - Song" {
		t.Fatalf("initial title %q at %v, want %v", raw, epochTime(epoch), start)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM metadata_logs").Scan(&count); err != nil || count != 1 {
		t.Fatalf("count %d: %v", count, err)
	}
}

func TestHLSInitialSegmentTitleUsesProgrammeTime(t *testing.T) {
	db := dynamicsDB(t)
	start := time.Now().UTC().Add(-12 * time.Second).Truncate(time.Second)
	var frameAt time.Time
	fetch := func(_ context.Context, address string, _ int64) ([]byte, string, error) {
		if strings.HasSuffix(address, ".m3u8") {
			return []byte(fmt.Sprintf("#EXTM3U\n#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:6,\nsegment.aac\n#EXT-X-ENDLIST\n", start.Format(time.RFC3339))), address, nil
		}
		return id3Tag(map[string]string{"TPE1": "Artist", "TIT2": "Song"}), address, nil
	}
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/live.m3u8",
		Fetch: fetch, StoreTracks: true, Observer: &Observer{DB: db, Station: 1}, Frame: "TIT2",
		OnFrame: func(at time.Time, _ string) error { frameAt = at; return nil }}
	_ = tracker.readOnce(context.Background())
	var epoch float64
	if err := db.QueryRow("SELECT timestamp_epoch FROM metadata_logs").Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if !epochTime(epoch).Equal(start) {
		t.Fatalf("segment title at %v, want %v", epochTime(epoch), start)
	}
	if frameAt.Before(start.Add(10 * time.Second)) {
		t.Fatalf("programme guide timestamp unexpectedly backdated: %v", frameAt)
	}
}

// liveHLS is a fake live station: every playlist request advances the
// sliding window by one packed-audio segment with an ID3 head.
type liveHLS struct {
	mu       sync.Mutex
	sequence int
	requests map[string][]int64
}

func (l *liveHLS) segment(n int) []byte {
	show := "Show A"
	if n >= 4 {
		show = "Show B"
	}
	tag := buildID3(4, false, false,
		id3Frame{"TIT2", utf8Text(fmt.Sprintf("Song %d", n/2))},
		id3Frame{"TPE1", utf8Text("Artist")},
		id3Frame{"TXXX", append(utf8Text("programme\x00"), []byte(show)...)})
	adts := []byte{0xff, 0xf1, 0x50, 0x80, 0x02, 0x1f, 0xfc}
	return append(tag, append(adts, make([]byte, 100000)...)...)
}

func (l *liveHLS) fetch(_ context.Context, address string, rangeEnd int64) ([]byte, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests[address] = append(l.requests[address], rangeEnd)
	if strings.HasSuffix(address, ".m3u8") {
		l.sequence++
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:0.05\n#EXT-X-MEDIA-SEQUENCE:%d\n", l.sequence)
		for i := 0; i < 3; i++ {
			fmt.Fprintf(&b, "#EXTINF:0.05,\nseg%d.aac\n", l.sequence+i)
		}
		return []byte(b.String()), address, nil
	}
	var n int
	if _, err := fmt.Sscanf(address[strings.LastIndex(address, "/")+1:], "seg%d.aac", &n); err != nil {
		return nil, "", err
	}
	body := l.segment(n)
	if rangeEnd > 0 && int(rangeEnd)+1 < len(body) {
		body = body[:rangeEnd+1]
	}
	return body, address, nil
}

func TestHLSTrackerReadsSegmentHeads(t *testing.T) {
	db := metadataDB(t)
	live := &liveHLS{requests: map[string][]int64{}}
	var mu sync.Mutex
	var frames []string
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/live/index.m3u8", Fetch: live.fetch,
		StoreTracks: true, Frame: "TXXX:programme", minGap: 5 * time.Millisecond,
		OnFrame: func(_ time.Time, value string) error {
			mu.Lock()
			defer mu.Unlock()
			frames = append(frames, value)
			return nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { tracker.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		live.mu.Lock()
		sequence := live.sequence
		live.mu.Unlock()
		if sequence >= 10 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not stop the tracker")
	}
	live.mu.Lock()
	defer live.mu.Unlock()
	segments := 0
	for address, ranges := range live.requests {
		if strings.HasSuffix(address, ".m3u8") {
			continue
		}
		segments++
		if len(ranges) != 1 || ranges[0] != 65535 {
			t.Errorf("%s: requests %v, want one ranged request", address, ranges)
		}
	}
	if segments < 6 {
		t.Fatalf("only %d segments read", segments)
	}
	mu.Lock()
	if strings.Join(frames, ",") != "Show A,Show B" {
		t.Errorf("frame changes: %v", frames)
	}
	mu.Unlock()
	var titles, coverage int
	if err := db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE station_id=1 AND raw_text LIKE 'Artist - Song %'`).Scan(&titles); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM go_metadata_coverage WHERE station_id=1 AND end_epoch>start_epoch`).Scan(&coverage); err != nil {
		t.Fatal(err)
	}
	if titles < 3 || coverage != 1 {
		t.Errorf("titles %d, coverage rows %d", titles, coverage)
	}
}

func TestHLSTrackerRefusesStreamsWithoutPlaylist(t *testing.T) {
	db := metadataDB(t)
	var states []string
	var mu sync.Mutex
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/stream.mp3", minGap: time.Millisecond, longWait: time.Hour,
		Fetch: func(context.Context, string, int64) ([]byte, string, error) {
			return []byte("\xff\xfb\x90\x00 audio bytes"), "https://radio.example/stream.mp3", nil
		},
		OnStatus: func(state string, err error) {
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				state += ": " + err.Error()
			}
			states = append(states, state)
		}}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	tracker.Run(ctx)
	mu.Lock()
	defer mu.Unlock()
	if len(states) < 2 || states[1] != "unavailable: "+ErrNotPlaylist.Error() {
		t.Fatalf("states: %v", states)
	}
	var rows int
	db.QueryRow(`SELECT count(*) FROM go_metadata_coverage`).Scan(&rows)
	if rows != 0 {
		t.Fatal("coverage written for a non-playlist stream")
	}
}

// An encoder restart numbers its segments from 0 again (the default of
// FFmpeg's HLS muxer) while the playlist stays reachable: the titles of the
// new numbering are read, not skipped until it passes the old one. An older
// copy of the playlist from a slow edge server is not such a restart.
func TestHLSTitlesContinueAfterMediaSequenceRestart(t *testing.T) {
	db := dynamicsDB(t)
	polls := 0
	segments := map[string]int{}
	fetch := func(_ context.Context, address string, _ int64) ([]byte, string, error) {
		if !strings.HasSuffix(address, ".m3u8") {
			segments[address]++
			title := "Before restart"
			if strings.Contains(address, "/old49") {
				title = "Long before"
			}
			if strings.Contains(address, "/new") {
				title = "After restart"
			}
			return id3Tag(map[string]string{"TPE1": "Artist", "TIT2": title}), address, nil
		}
		polls++
		first, name := 5000+polls, "old"
		switch {
		case polls == 4:
			first = 5002 // a stale copy: one segment behind
		case polls == 6, polls == 7:
			first = 4990 // an outdated copy, older than the whole playlist, twice
		case polls == 9:
			first = 4995 // another one, on its own
		case polls > 10:
			first, name = polls-11, "new"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:0.001\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
		for i := range 3 {
			fmt.Fprintf(&b, "#EXTINF:0.001,\n%s%d.aac\n", name, first+i)
		}
		if polls == 40 {
			b.WriteString("#EXT-X-ENDLIST\n")
		}
		return []byte(b.String()), address, nil
	}
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/live.m3u8", Fetch: fetch, StoreTracks: true,
		Observer: &Observer{DB: db, Station: 1}, minGap: time.Millisecond}
	err := tracker.readOnce(context.Background())
	rows := storedRows(t, db)
	if len(rows) != 2 || rows[1].raw != "Artist - After restart" {
		t.Errorf("after %d playlists (%v) the stored titles are %+v", polls, err, rows)
	}
	// The first new segment is read although the restart is certain only one
	// playlist later.
	if segments["https://radio.example/new2.aac"] != 1 {
		t.Errorf("the newest segment at the restart was read %d times", segments["https://radio.example/new2.aac"])
	}
	for address, n := range segments {
		if n > 1 {
			t.Errorf("%s was read %d times", address, n)
		}
	}
}

// sparseTagSegment is an MPEG-TS segment; its PMT declares a timed ID3
// stream when declared is set, and it carries a tag when title is set.
func sparseTagSegment(declared bool, title string) []byte {
	streams := []byte{0xe1, 0x01, 0xf0, 0, 0x0f, 0xe1, 0x01, 0xf0, 0}
	if declared {
		streams = append(streams, 0x15, 0xe1, 0x02, 0xf0, 0)
	}
	ts := tsPacket(0, true, psi(0, []byte{0, 1, 0xe1, 0x00}))
	ts = append(ts, tsPacket(0x100, true, psi(2, streams))...)
	if title != "" {
		tag := id3Tag(map[string]string{"TPE1": "Artist", "TIT2": title})
		pes := append([]byte{0, 0, 1, 0xbd, byte((len(tag) + 3) >> 8), byte(len(tag) + 3), 0x84, 0x80, 0}, tag...)
		ts = append(ts, tsPacket(0x102, true, pes)...)
	}
	return append(ts, tsPacket(0x101, true, bytes.Repeat([]byte{0xaa}, 184))...)
}

// readSparseTagStation reads a station with one segment per playlist and a
// tag only in the segments where a song of 18 segments starts. The first
// segment read is number first; the station ends after segment 60.
func readSparseTagStation(t *testing.T, first int, declared, tagged bool, giveUp time.Duration) ([]storedRow, error) {
	t.Helper()
	db := dynamicsDB(t)
	next := first
	fetch := func(_ context.Context, address string, _ int64) ([]byte, string, error) {
		if strings.HasSuffix(address, ".m3u8") {
			list := fmt.Sprintf("#EXTM3U\n#EXT-X-TARGETDURATION:0.001\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:10,\nseg%d.ts\n", next, next)
			if next == 60 {
				list += "#EXT-X-ENDLIST\n"
			}
			next++
			return []byte(list), address, nil
		}
		var n int
		if _, err := fmt.Sscanf(address[strings.LastIndex(address, "/")+1:], "seg%d.ts", &n); err != nil {
			return nil, "", err
		}
		title := ""
		if tagged && n%18 == 1 {
			title = fmt.Sprintf("Song %d", n/18+1)
		}
		return sparseTagSegment(declared, title), address, nil
	}
	tracker := &HLSTracker{DB: db, Station: 1, URL: "https://radio.example/live.m3u8", Fetch: fetch, StoreTracks: true,
		Observer: &Observer{DB: db, Station: 1}, GiveUp: giveUp, minGap: time.Microsecond}
	err := tracker.readOnce(context.Background())
	return storedRows(t, db), err
}

// A station that sends its timed ID3 tag only when the title changes keeps
// its connection between two changes; only a stream that never showed a tag
// (nor declares a timed ID3 stream) is given up.
func TestHLSReaderKeepsStreamsThatTagOnlyTitleChanges(t *testing.T) {
	for _, test := range []struct {
		name  string
		first int
		want  int
	}{{"connected at a title change", 1, 4}, {"connected in the middle of a song", 5, 3}} {
		rows, err := readSparseTagStation(t, test.first, true, true, 0)
		if errors.Is(err, ErrNoTimedID3) || len(rows) != test.want {
			t.Errorf("%s: %d of %d titles stored, connection ended with %q", test.name, len(rows), test.want, err)
		}
	}
	if _, err := readSparseTagStation(t, 1, false, false, 0); !errors.Is(err, ErrNoTimedID3) {
		t.Errorf("a stream without timed ID3 is not given up: %v", err)
	}
	// A recording station does not read a stream twice for a declared tag
	// that never comes; one tag is enough to keep the connection.
	if _, err := readSparseTagStation(t, 1, true, false, time.Nanosecond); !errors.Is(err, ErrNoInStreamTags) {
		t.Errorf("a stream that declares timed ID3 but never sends it is not given up: %v", err)
	}
	if rows, err := readSparseTagStation(t, 1, true, true, time.Nanosecond); errors.Is(err, ErrNoInStreamTags) || len(rows) != 4 {
		t.Errorf("given up after a tag: %d titles, %v", len(rows), err)
	}
}

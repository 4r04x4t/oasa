package metadata

import (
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

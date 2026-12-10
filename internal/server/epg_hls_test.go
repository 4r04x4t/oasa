package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func id3Synchsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// id3Tag builds an ID3v2.4 tag with UTF-8 text frames; keys are TIT2,
// TPE1 or TXXX:<description>.
func id3Tag(frames [][2]string) []byte {
	var body bytes.Buffer
	for _, f := range frames {
		id, data := f[0], append([]byte{3}, []byte(f[1])...)
		if description, ok := strings.CutPrefix(f[0], "TXXX:"); ok {
			id, data = "TXXX", append(append([]byte{3}, []byte(description+"\x00")...), []byte(f[1])...)
		}
		body.WriteString(id)
		body.Write(id3Synchsafe(len(data)))
		body.Write([]byte{0, 0})
		body.Write(data)
	}
	return append(append([]byte{'I', 'D', '3', 4, 0, 0}, id3Synchsafe(body.Len())...), body.Bytes()...)
}

// An hls_id3 source reads the station's live HLS stream while it records:
// the configured TXXX frame becomes observations and then programmes, and
// TIT2/TPE1 are left to the station's own title reader. Only segment heads are requested.
func TestEPGHLSID3Source(t *testing.T) {
	s, _ := epgServer(t)
	s.Now = nil
	var mu sync.Mutex
	sequence := 0
	ranges := map[string][]string{}
	hls := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/live.m3u8" {
			sequence++
			var b strings.Builder
			fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", sequence)
			for i := 0; i < 3; i++ {
				fmt.Fprintf(&b, "#EXTINF:1.0,\nseg%d.aac\n", sequence+i)
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Write([]byte(b.String()))
			return
		}
		ranges[r.URL.Path] = append(ranges[r.URL.Path], r.Header.Get("Range"))
		var n int
		fmt.Sscanf(r.URL.Path, "/seg%d.aac", &n)
		show := "Morning show"
		if n >= 5 {
			show = "News"
		}
		segment := append(id3Tag([][2]string{{"TIT2", fmt.Sprintf("Song %d", n)}, {"TPE1", "Artist"}, {"TXXX:programme", show}}),
			bytes.Repeat([]byte{0xff, 0xf1, 0x50, 0x80}, 50000)...)
		w.Write(segment)
	}))
	defer hls.Close()
	if _, err := s.DB.Exec(`UPDATE stations SET stream_url=? WHERE id=1`, hls.URL+"/live.m3u8"); err != nil {
		t.Fatal(err)
	}
	s.Recorders = &fakeRecorder{state: "recording"}
	id := createSource(t, s, `{"station_id":1,"kind":"hls_id3","label":"Tags","config":{"frame":"TXXX:programme"}}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.superviseHLS(ctx)
	defer s.stopHLSTrackers()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var values int
		s.DB.QueryRow(`SELECT count(*) FROM go_epg_observations WHERE source_id=?`, id).Scan(&values)
		if values >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("observations: %d, tracker %q", values, s.trackerState(epgSource{ID: id, Kind: "hls_id3"}))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := s.deriveObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored := storedProgrammes(t, s.DB)
	if !stored["Morning show"].observed || stored["Morning show"].kind != "hls_id3" || stored["News"].title != "News" {
		t.Fatalf("programmes: %+v", stored)
	}
	// Track titles have one writer, the station's own title reader: this
	// reader stores none, whatever the station's title state is.
	var tracks, coverage int
	s.DB.QueryRow(`SELECT count(*) FROM metadata_logs WHERE station_id=1`).Scan(&tracks)
	s.DB.QueryRow(`SELECT count(*) FROM go_metadata_coverage WHERE station_id=1`).Scan(&coverage)
	if tracks != 0 || coverage != 0 {
		t.Fatalf("track titles %d, coverage rows %d written by the programme guide reader", tracks, coverage)
	}
	mu.Lock()
	for path, list := range ranges {
		if len(list) != 1 || list[0] != "bytes=0-65535" {
			t.Errorf("%s: %v", path, list)
		}
	}
	mu.Unlock()
	// A stopped recording stops the reader.
	s.Recorders.(*fakeRecorder).state = "stopped"
	s.superviseHLS(ctx)
	if state := s.trackerState(epgSource{ID: id, Kind: "hls_id3"}); state != "stopped" {
		t.Fatalf("tracker after stop: %q", state)
	}
}

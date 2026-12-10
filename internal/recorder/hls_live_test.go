package recorder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A live HLS source delivers audio one media segment at a time: the media
// clock jumps by a target duration after each playlist reload and stands
// still in between. The recorder keeps one uninterrupted run instead of
// reconnecting every few segments.
func TestLiveHLSRecordsWithoutReconnecting(t *testing.T) {
	needFFmpeg(t)
	const target = 3 // seconds per HLS segment, twice the old fixed tolerance
	media := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=90",
		"-c:a", "aac", "-b:a", "64k", "-f", "hls", "-hls_time", fmt.Sprint(target), "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(media, "seg%03d.ts"), filepath.Join(media, "all.m3u8")).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	segments, _ := filepath.Glob(filepath.Join(media, "seg*.ts"))
	var once sync.Once
	var started time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { started = time.Now() })
		if strings.HasSuffix(r.URL.Path, ".ts") {
			http.ServeFile(w, r, filepath.Join(media, filepath.Base(r.URL.Path)))
			return
		}
		// A sliding live window of three segments; a new one every target
		// duration.
		live := 3 + int(time.Since(started)/(target*time.Second))
		live = min(live, len(segments))
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", target, live-3)
		for i := live - 3; i < live; i++ {
			fmt.Fprintf(&b, "#EXTINF:%d.000,\nseg%03d.ts\n", target, i)
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Write([]byte(b.String()))
	}))
	defer server.Close()
	db, root, _ := salvageFixture(t)
	var mu sync.Mutex
	var failures []string
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 20 * time.Second,
		OnEvent: func(state string, err error) {
			if err != nil {
				mu.Lock()
				failures = append(failures, err.Error())
				mu.Unlock()
			}
		}}
	station := Station{ID: 1, Slug: "hls", URL: server.URL + "/live.m3u8", Profile: Copy, SourceCodec: "aac", SegmentSeconds: 5}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	time.Sleep(25 * time.Second)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(failures) > 0 {
		t.Fatalf("capture failed: %v", failures)
	}
	runs, _ := filepath.Glob(filepath.Join(root, "recordings", "hls", "run-*"))
	if len(runs) != 1 {
		t.Fatalf("%d runs, want one", len(runs))
	}
	if n := count(t, db, "SELECT count(*) FROM go_finalized_segments"); n < 3 {
		t.Fatalf("%d segments finalized", n)
	}
	if _, err := os.Stat(filepath.Join(runs[0], "run.json")); err != nil {
		t.Fatal(err)
	}
}

// When FFmpeg's HLS demuxer skips a media segment (it failed to load, or it
// expired from the live window), the segment's MPEG-TS timestamps go with
// it: the media clock jumps over the missing audio instead of running on,
// so the segment list shows a gap where the audio is missing and later
// segments keep their place. The run clock's HLS tolerance (about two
// segment durations) is therefore not what keeps a skipped segment from
// shifting the rest of the run.
func TestSkippedHLSSegmentLeavesAGapNotAShift(t *testing.T) {
	needFFmpeg(t)
	const target = 3
	media := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=18",
		"-c:a", "aac", "-b:a", "64k", "-f", "hls", "-hls_time", fmt.Sprint(target), "-hls_list_size", "0",
		"-hls_segment_filename", filepath.Join(media, "seg%03d.ts"), filepath.Join(media, "all.m3u8")).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	segments, _ := filepath.Glob(filepath.Join(media, "seg*.ts"))
	if len(segments) < 6 {
		t.Fatalf("%d fixture segments", len(segments))
	}
	segments = segments[:6] // 18 s; the encoder's last few samples are left out
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			if strings.HasSuffix(r.URL.Path, "seg002.ts") {
				http.NotFound(w, r) // the demuxer skips a segment it cannot load
				return
			}
			http.ServeFile(w, r, filepath.Join(media, filepath.Base(r.URL.Path)))
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n", target)
		for i := range segments {
			fmt.Fprintf(&b, "#EXTINF:%d.000,\nseg%03d.ts\n", target, i)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Write([]byte(b.String()))
	}))
	defer server.Close()
	dir := t.TempDir()
	plan, err := Copy.Plan(SourceInfo{Codec: "aac", Channels: 1, SampleRate: 44100})
	if err != nil {
		t.Fatal(err)
	}
	station := Station{ID: 1, Slug: "hls", URL: server.URL + "/live.m3u8", SegmentSeconds: 2}
	out, err := exec.Command("ffmpeg", captureArgs(station, plan.Args, plan.Ext, dir)...).Output()
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	var last int64
	for _, line := range strings.Split(string(out), "\n") {
		if value, ok := strings.CutPrefix(line, "out_time_us="); ok {
			fmt.Sscan(value, &last)
		}
	}
	rows, err := readManifest(dir)
	if err != nil || len(rows) < 4 {
		t.Fatalf("%d segments listed: %v", len(rows), err)
	}
	gap := 0.0
	for i := 1; i < len(rows); i++ {
		gap += rows[i].start - rows[i-1].end
	}
	end := rows[len(rows)-1].end
	if gap < target-0.2 || gap > target+0.2 || end < 17.8 || end > 18.2 || float64(last)/1e6 < 17.8 {
		t.Fatalf("gap %.3f s, manifest end %.3f s, out_time %.3f s; want a %d s gap and the full 18 s timeline", gap, end, float64(last)/1e6, target)
	}
}

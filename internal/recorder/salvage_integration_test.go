package recorder

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// FFmpeg is killed with SIGKILL while writing an Opus segment, as on an OOM
// kill or power loss: no trailer is written and the open segment is unlisted.
func TestSalvageAfterFFmpegIsKilled(t *testing.T) {
	db, root, dir := salvageFixture(t)
	args := []string{"-nostdin", "-v", "error", "-re", "-f", "lavfi", "-i", "sine=frequency=440:duration=30",
		"-c:a", "libopus", "-b:a", "64k"}
	// The same output options the recorder uses.
	args = append(args, interruptionSafeOutput(".opus")...)
	args = append(args, "-f", "segment", "-segment_time", "2", "-reset_timestamps", "1",
		"-segment_list", filepath.Join(dir, "segments.csv"), "-segment_list_type", "csv",
		filepath.Join(dir, "segment-%09d.opus"))
	cmd := exec.Command("ffmpeg", args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3500 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	rows, err := readManifest(dir)
	if err != nil || len(rows) == 0 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	partial, err := partialSegment(dir, len(rows))
	if err != nil || partial == "" {
		t.Fatalf("no readable partial segment after kill: %q %v", partial, err)
	}
	last := rows[len(rows)-1].end
	// Progress was checkpointed shortly before the kill.
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	trusted := int64((last + 0.3) * 1e6)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: trusted}, true); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Root: root, FFmpeg: "ffmpeg", FFprobe: "ffprobe"}
	if err := w.Recover(context.Background(), Station{ID: 1, Slug: "station"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != len(rows)+1 {
		t.Fatalf("indexed=%d listed=%d", n, len(rows))
	}
	salvaged := filepath.Join(dir, "salvaged-"+partial[len("segment-"):])
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", salvaged, "-f", "null", "-").CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("salvaged opus does not decode cleanly: %v %s", err, out)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Resolve(segments, anchor, anchor.Add(time.Duration(last*float64(time.Second))+200*time.Millisecond)); err != nil {
		t.Fatalf("archive has a gap before the salvaged tail: %v", err)
	}
}

// A normal stop used to leave the last closed segment of every run
// unindexed because it ended after the last progress checkpoint.
func TestStoppedRecordingKeepsItsLastSegment(t *testing.T) {
	db, root, _ := salvageFixture(t)
	source := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, source, "60")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 800 {
			end := min(offset+800, len(data))
			if _, err := w.Write(data[offset:end]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer server.Close()
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 10 * time.Second}
	station := Station{ID: 1, Slug: "test", URL: server.URL, Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 2}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	time.Sleep(5500 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) < 2 {
		t.Fatalf("segments=%+v err=%v", segments, err)
	}
	if n := count(t, db, "SELECT count(*) FROM go_salvaged_segments"); n < 1 {
		t.Fatal("final segment of the stopped run was not indexed")
	}
	if _, err := archive.Resolve(segments, segments[0].Start, segments[len(segments)-1].End); err != nil {
		t.Fatalf("stopped run is not continuous: %v", err)
	}
}

// The automatic profile probes the live source and reports its choice.
func TestAutoProfileProbesLiveSource(t *testing.T) {
	db, root, _ := salvageFixture(t)
	source := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, source, "30")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 800 {
			if _, err := w.Write(data[offset:min(offset+800, len(data))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer server.Close()
	reported := make(chan string, 4)
	var probed SourceInfo
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 10 * time.Second,
		OnSource: func(info SourceInfo, decision string) {
			probed = info
			reported <- decision
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, Station{ID: 1, Slug: "auto", URL: server.URL, Profile: AutoCompact, SegmentSeconds: 2})
	}()
	select {
	case decision := <-reported:
		if decision != "copy" || probed.Codec != "mp3" || probed.Channels != 1 || probed.SampleRate != 44100 {
			t.Fatalf("decision=%q probed=%+v", decision, probed)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("source was not probed")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

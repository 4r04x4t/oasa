package recorder

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// While its stream is unreachable, a station with a fixed profile starts an
// FFmpeg for every attempt. These runs never receive audio: they leave no
// directory behind, and those an earlier version left are removed at the next
// start instead of being reported as recordings that need review.
func TestRecoverIgnoresRunsThatNeverReceivedAudio(t *testing.T) {
	db, root, _ := salvageFixture(t)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer source.Close()
	captures := 0
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), OnProcess: func(pid int) {
		if pid != 0 {
			captures++
		}
	}}
	station := Station{ID: 1, Slug: "s", URL: source.URL, Profile: "music-64", SegmentSeconds: 2}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.Run(ctx, station); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(root, "recordings", "s", "run-*")
	if left, _ := filepath.Glob(runs); captures == 0 || len(left) != 0 {
		t.Errorf("%d captures of an unreachable stream left %d run directories", captures, len(left))
	}

	write := func(run, name, content string) {
		t.Helper()
		dir := filepath.Join(root, "recordings", "s", run)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("run-1", salvageMarker, `{"version":1,"salvaged":null,"skipped":"no run anchor"}`)
	write("run-2", salvageMarker, `{"version":1,"salvaged":null,"skipped":"no run anchor"}`)
	write("run-2", "segments.csv", "")
	if err := w.Recover(context.Background(), station); err != nil {
		t.Errorf("recovery reports a problem although no audio was ever received: %v", err)
	}
	if left, _ := filepath.Glob(runs); len(left) != 0 {
		t.Errorf("empty run directories left: %v", left)
	}

	// Audio without a time anchor is still kept and reported.
	write("run-3", salvageMarker, `{"version":1,"salvaged":null,"skipped":"no run anchor"}`)
	write("run-3", "segment-000000000.mp3", "audio")
	if err := w.Recover(context.Background(), station); err == nil || !strings.Contains(err.Error(), "run-3") {
		t.Errorf("a run with audio but no time anchor is not reported: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(runs, "segment-*")); len(left) != 1 {
		t.Errorf("audio files left: %v", left)
	}
}

// After a restore onto a new disk, a run directory holds only the segments
// that were downloaded from the offload storage since. The database knows
// them, so nothing is incomplete; audio it does not know is still reported.
func TestRecoverIgnoresDownloadedCopiesOfARun(t *testing.T) {
	db, root, dir := salvageFixture(t)
	w := Worker{DB: db, Root: root}
	station := Station{ID: 1, Slug: "station"}
	copied := filepath.Join(dir, "segment-000000000.mp3")
	if err := os.WriteFile(copied, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status)
		VALUES(1,'segment-000000000.mp3',?,'2026-01-01T00:00:00Z','2026-01-01T01:00:00Z','completed')`, copied); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.Recover(context.Background(), station); err != nil {
			t.Errorf("a downloaded copy is reported as an incomplete recording: %v", err)
		}
	}
	if data, err := os.ReadFile(copied); err != nil || string(data) != "audio" {
		t.Errorf("the downloaded copy: %q, %v", data, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segment-000000001.mp3"), []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.Recover(context.Background(), station); err == nil || !strings.Contains(err.Error(), "run-1") {
		t.Errorf("audio that is not indexed and has no time anchor is not reported: %v", err)
	}
}

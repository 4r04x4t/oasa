package recorder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Offloaded files whose local copies were removed are left alone by
// recovery: no error, no duplicate rows, nothing recreated.
func TestRecoverySkipsOffloadedFiles(t *testing.T) {
	db, root, dir := salvageFixture(t)
	if _, err := db.Exec(`CREATE TABLE go_segment_offloads(segment_id INTEGER PRIMARY KEY, local_state TEXT)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		tone(t, filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i)), "1.0")
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 2600000}, true); err != nil {
		t.Fatal(err)
	}
	list := "segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\nsegment-000000002.mp3,2.0,3.0\n"
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := indexManifest(ctx, db, root, 1, dir, "ffprobe", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := salvageRun(ctx, db, root, 1, dir, "ffmpeg", "ffprobe"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 3 {
		t.Fatalf("segments=%d", n)
	}
	if n := count(t, db, "SELECT count(*) FROM go_salvaged_segments"); n != 1 {
		t.Fatalf("salvaged=%d", n)
	}
	// One finalized and the salvaged file are offloaded and removed.
	for _, name := range []string{"segment-000000001.mp3", "segment-000000002.mp3"} {
		if _, err := db.Exec(`INSERT INTO go_segment_offloads(segment_id,local_state) SELECT id,'removed' FROM segments WHERE filename=?`, name); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	// A run whose salvage marker is missing is recovered again.
	if err := os.Remove(filepath.Join(dir, salvageMarker)); err != nil {
		t.Fatal(err)
	}
	w := &Worker{DB: db, Root: root, FFmpeg: "ffmpeg", FFprobe: "ffprobe"}
	if err := w.Recover(ctx, Station{ID: 1, Slug: "station"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 3 {
		t.Fatalf("segments after recovery=%d", n)
	}
	for _, name := range []string{"segment-000000001.mp3", "segment-000000002.mp3"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Fatalf("%s was recreated", name)
		}
	}
}

func TestOnIndexedAfterCapture(t *testing.T) {
	needFFmpeg(t)
	audio := mp3Fixture(t, "4")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(audio)
	}))
	defer server.Close()
	root := filepath.Join(t.TempDir(), "recordings")
	if err := os.MkdirAll(filepath.Join(root, "station"), 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	w := Worker{DB: segmentDB(t), Root: root, OnIndexed: func(id int64) {
		if id == 1 {
			calls.Add(1)
		}
	}}
	encoding, ext, err := Copy.Encoding("mp3")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	station := Station{ID: 1, Slug: "station", URL: server.URL, SegmentSeconds: 1}
	if err := w.capture(ctx, root, station, "ffmpeg", encoding, ext); err == nil || err.Error() != "stream ended" {
		t.Fatalf("capture: %v", err)
	}
	if calls.Load() == 0 {
		t.Fatal("OnIndexed was not called")
	}
	var indexed int
	w.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&indexed)
	if indexed == 0 {
		t.Fatal("no segments indexed")
	}
}

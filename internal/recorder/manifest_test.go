package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"

	_ "github.com/mattn/go-sqlite3"
)

func TestCheckpointRejectsClockDiscontinuity(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	first, err := advanceCheckpoint(runAnchor{}, now, 1000000)
	if err != nil {
		t.Fatal(err)
	}
	next, err := advanceCheckpoint(first, now.Add(time.Second), 2000000)
	if err != nil || next.TrustedUS != 2000000 {
		t.Fatalf("checkpoint=%+v err=%v", next, err)
	}
	if got, err := advanceCheckpoint(next, now.Add(4*time.Second), 3000000); err == nil || got != next {
		t.Fatalf("stall advanced checkpoint: %+v, %v", got, err)
	}
	if _, err := advanceCheckpoint(next, now.Add(2*time.Second), 1000000); err == nil {
		t.Fatal("accepted backward media time")
	}
}

func TestManifestRecoveryTimingAndGaps(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "station", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(root, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for i, duration := range []string{"1.2", "0.6", "0.5"} {
		path := filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i))
		out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration="+duration, "-c:a", "libmp3lame", path).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v: %s", err, out)
		}
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	checkpoint := runAnchor{Version: 1, UTC: anchor, TrustedUS: 1800000}
	if err := saveCheckpoint(dir, checkpoint, true); err != nil {
		t.Fatal(err)
	}
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor.Add(time.Hour)}, true); err == nil {
		t.Fatal("overwrote a pre-existing anchor")
	}
	list := "segment-000000000.mp3,0,1.2\nsegment-000000001.mp3,1.2,1.8\nsegment-000000002.mp3,1.8,2.3\n"
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	var finalized int
	if err := db.QueryRow("SELECT count(*) FROM go_finalized_segments").Scan(&finalized); err != nil || finalized != 2 {
		t.Fatalf("finalized=%d err=%v", finalized, err)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) != 2 {
		t.Fatalf("segments=%+v err=%v", segments, err)
	}
	if segments[0].Start != anchor || !segments[0].End.Equal(anchor.Add(1200*time.Millisecond)) || !segments[1].End.Equal(anchor.Add(1800*time.Millisecond)) {
		t.Fatalf("incorrect nonuniform timing: %+v", segments)
	}
	spans, err := archive.Resolve(segments, anchor.Add(time.Second), anchor.Add(1500*time.Millisecond))
	if err != nil || len(spans) != 2 || spans[0].Length != 200*time.Millisecond || spans[1].Length != 300*time.Millisecond {
		t.Fatalf("seek spans=%+v err=%v", spans, err)
	}
	segments[1].Start = segments[1].Start.Add(time.Second)
	segments[1].End = segments[1].End.Add(time.Second)
	if _, err := archive.Resolve(segments, anchor.Add(time.Second), anchor.Add(2500*time.Millisecond)); !errors.Is(err, archive.ErrGap) {
		t.Fatalf("expected gap: %v", err)
	}
}

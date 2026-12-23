package recorder

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

func salvageFixture(t *testing.T) (*sql.DB, string, string) {
	t.Helper()
	for _, binary := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s not installed", binary)
		}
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
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER);
		CREATE TABLE go_salvaged_segments(segment_id INTEGER PRIMARY KEY,reason TEXT,created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	return db, root, dir
}

func tone(t *testing.T, path, duration string) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration="+duration,
		"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput()
	if err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
}

func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A stopped or ended run closes its last segment slightly after the last
// progress checkpoint; before salvage it was never indexed.
func TestSalvageIndexesSegmentClosedAfterCheckpoint(t *testing.T) {
	db, root, dir := salvageFixture(t)
	for i, duration := range []string{"1.0", "1.0"} {
		tone(t, filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i)), duration)
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1600000}, true); err != nil {
		t.Fatal(err)
	}
	list := "segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\n"
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 1 {
		t.Fatalf("checkpointed segments=%d", n)
	}
	for i := 0; i < 2; i++ {
		if err := salvageRun(context.Background(), db, root, 1, dir, "ffmpeg", "ffprobe"); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 2 {
		t.Fatalf("segments after salvage=%d", n)
	}
	if n := count(t, db, "SELECT count(*) FROM go_salvaged_segments"); n != 1 {
		t.Fatalf("salvaged=%d", n)
	}
	if n := count(t, db, "SELECT count(*) FROM go_finalized_segments"); n != 1 {
		t.Fatalf("salvaged segment marked as attested finalized: %d", n)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) != 2 || !segments[1].Start.Equal(anchor.Add(time.Second)) {
		t.Fatalf("segments=%+v err=%v", segments, err)
	}
	if _, err := archive.Resolve(segments, anchor, anchor.Add(1900*time.Millisecond)); err != nil {
		t.Fatalf("salvaged audio not continuous with the run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, salvageMarker)); err != nil {
		t.Fatalf("marker: %v", err)
	}
}

// A segment still being written when FFmpeg was killed or power was lost has
// no trailer and is not listed. Its readable frames are copied into a new file;
// the original stays byte-for-byte unchanged.
func TestSalvageRecoversPartialSegmentWithoutTouchingOriginal(t *testing.T) {
	db, root, dir := salvageFixture(t)
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "1.0")
	full := filepath.Join(t.TempDir(), "full.mp3")
	tone(t, full, "3.0")
	data, err := os.ReadFile(full)
	if err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(dir, "segment-000000001.mp3")
	// Cut in the middle of a frame, as a crash would.
	truncated := data[:len(data)/2+37]
	if err := os.WriteFile(partial, truncated, 0600); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 2400000}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,1.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := salvageRun(context.Background(), db, root, 1, dir, "ffmpeg", "ffprobe"); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(partial)
	if err != nil || !bytes.Equal(after, truncated) {
		t.Fatal("interrupted original was modified")
	}
	salvaged := filepath.Join(dir, "salvaged-000000001.mp3")
	duration, err := probeDuration(context.Background(), "ffprobe", salvaged)
	if err != nil {
		t.Fatal(err)
	}
	// Bounded by the trusted clock plus slack: 2.4 s + 2 s - 1.0 s.
	if duration < 1200*time.Millisecond || duration > 3400*time.Millisecond {
		t.Fatalf("salvaged duration %s", duration)
	}
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", salvaged, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("salvaged file does not decode cleanly: %v %s", err, out)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) != 2 || segments[1].Path != salvaged || !segments[1].Start.Equal(anchor.Add(time.Second)) {
		t.Fatalf("segments=%+v err=%v", segments, err)
	}
	if n := count(t, db, "SELECT count(*) FROM go_salvaged_segments"); n != 1 {
		t.Fatalf("salvaged=%d", n)
	}
}

func TestSalvageRefusesUntrustedTiming(t *testing.T) {
	db, root, dir := salvageFixture(t)
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "5.0")
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// The media clock was trusted only to 1 s, e.g. after a clock divergence.
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1000000}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,5.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := salvageRun(context.Background(), db, root, 1, dir, "ffmpeg", "ffprobe"); err != nil {
		t.Fatal(err)
	}
	// Only the second before the divergence is kept, in a copy; the file that
	// goes on for 4 s with an unknown time is not indexed.
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) != 1 || filepath.Base(segments[0].Path) != "salvaged-000000000.mp3" ||
		!segments[0].Start.Equal(anchor) || segments[0].End.After(anchor.Add(1100*time.Millisecond)) {
		t.Fatalf("untrusted audio indexed: %+v err=%v", segments, err)
	}
	marker, err := os.ReadFile(filepath.Join(dir, salvageMarker))
	if err != nil || !strings.Contains(string(marker), "trusted media clock") {
		t.Fatalf("marker=%s err=%v", marker, err)
	}
}

func TestSalvageWithoutAnchorDoesNotGuess(t *testing.T) {
	db, root, dir := salvageFixture(t)
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "1.0")
	if err := salvageRun(context.Background(), db, root, 1, dir, "ffmpeg", "ffprobe"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 0 {
		t.Fatalf("segment without timing indexed: %d", n)
	}
}

func TestSalvageReportsUnreadablePartialMP4(t *testing.T) {
	db, root, dir := salvageFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "segment-000000000.m4a"), []byte("not a complete mp4"), 0600); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1000000}, true); err != nil {
		t.Fatal(err)
	}
	if err := salvageRun(context.Background(), db, root, 1, dir, "ffmpeg", "ffprobe"); err == nil {
		t.Fatal("unreadable partial MP4 reported as salvaged")
	}
	if _, err := os.Stat(filepath.Join(dir, salvageMarker)); err == nil {
		t.Fatal("failed salvage marked complete")
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 0 {
		t.Fatalf("unreadable segment indexed: %d", n)
	}
}

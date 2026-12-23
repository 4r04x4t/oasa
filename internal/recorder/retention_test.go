package recorder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Files deleted by retention stay listed in the run manifest. Recovery must
// neither report them missing nor index a file whose removal was interrupted.
func TestIndexManifestSkipsRetentionDeletedFiles(t *testing.T) {
	db, root, dir := salvageFixture(t)
	if _, err := db.Exec(`CREATE TABLE go_retention_deletions(id INTEGER PRIMARY KEY, station_id INTEGER, filepath TEXT,
		start_time TEXT, end_time TEXT, size_bytes INTEGER, deleted_at TEXT, file_removed INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		tone(t, filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i)), "1.0")
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 4500000}, true); err != nil {
		t.Fatal(err)
	}
	list := "segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\nsegment-000000002.mp3,2.0,3.0\nsegment-000000003.mp3,3.0,4.0\n"
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Segment 0 is deleted, segment 1 is pending, and segment 2 is preserved.
	for i, state := range []int{1, 0, 2} {
		path := filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i))
		if _, err := db.Exec(`DELETE FROM segments WHERE filepath=?`, path); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO go_retention_deletions(station_id,filepath,file_removed) VALUES (1,?,?)`, path, state); err != nil {
			t.Fatal(err)
		}
		if state == 1 {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
		t.Fatalf("recovery reported retention-deleted files: %v", err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 1 {
		t.Fatalf("segments=%d, want only the kept one", n)
	}
	// Without a tombstone a missing listed file is still reported.
	if _, err := db.Exec(`DELETE FROM go_retention_deletions`); err != nil {
		t.Fatal(err)
	}
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err == nil {
		t.Fatal("missing file without a retention record was not reported")
	}
}

// The files retention deleted are recognized when the data directory has
// non-ASCII characters in its path.
func TestRetentionRemovedUnderANonASCIIDirectory(t *testing.T) {
	db, root, _ := salvageFixture(t)
	dir := filepath.Join(root, "rádió", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE go_retention_deletions(id INTEGER PRIMARY KEY, filepath TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_retention_deletions(filepath) VALUES (?),(?)`, filepath.Join(dir, "segment-0.mp3"),
		filepath.Join(root, "rádió", "run-2", "segment-1.mp3")); err != nil {
		t.Fatal(err)
	}
	removed, err := retentionRemoved(context.Background(), db, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || !removed["segment-0.mp3"] {
		t.Fatalf("removed: %v, want segment-0.mp3", removed)
	}
}

package recorder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The end of a run is indexed by salvaging it, which leaves a marker in the
// run's folder. A database that does not know those segments (restored from a
// backup made before the run, or new after a corruption) must get them back
// from the files on disk like the other segments of the run.
func TestRecoveryIntoARestoredDatabaseIndexesSalvagedSegments(t *testing.T) {
	ctx := context.Background()
	db, root, dir := salvageFixture(t)
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// run-1: one checkpointed segment and one closed after the checkpoint.
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "1.0")
	tone(t, filepath.Join(dir, "segment-000000001.mp3"), "1.0")
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1600000}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// run-2 was killed while it wrote its first segment.
	killed := filepath.Join(root, "station", "run-2")
	if err := os.Mkdir(killed, 0700); err != nil {
		t.Fatal(err)
	}
	tone(t, filepath.Join(killed, "segment-000000000.mp3"), "3.0")
	if err := saveCheckpoint(killed, runAnchor{Version: 1, UTC: anchor.Add(time.Minute), TrustedUS: 2800000}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(killed, "segments.csv"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	station := Station{ID: 1, Slug: "station"}
	if err := (&Worker{DB: db, Root: root}).Recover(ctx, station); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 3 {
		t.Fatalf("segments in the first database: %d, want 3", n)
	}

	restored, _, _ := salvageFixture(t)
	for range 2 {
		if err := (&Worker{DB: restored, Root: root}).Recover(ctx, station); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := db.Query("SELECT filepath,start_time FROM segments ORDER BY start_time")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var path, start string
		if err := rows.Scan(&path, &start); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := restored.QueryRow("SELECT count(*) FROM segments WHERE filepath=? AND start_time=?", path, start).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("%s is on disk but has %d rows in the restored database", filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path)), n)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if a, b := count(t, db, "SELECT count(*) FROM go_salvaged_segments"), count(t, restored, "SELECT count(*) FROM go_salvaged_segments"); a != b {
		t.Errorf("salvaged segments: %d in the restored database, %d before", b, a)
	}
}

// A recording that was deleted after the backup was made neither comes back
// nor keeps the rest of its run off the timeline.
func TestRecoveryIntoARestoredDatabaseLeavesDeletedSalvageAlone(t *testing.T) {
	for _, deleted := range []string{"segment-000000000.mp3", "segment-000000001.mp3", "salvaged-000000002.mp3"} {
		t.Run(deleted, func(t *testing.T) {
			db, root, dir := salvageFixture(t)
			// One checkpointed segment, one closed after the checkpoint, and one
			// that was still being written.
			for i, duration := range []string{"1.0", "1.0", "3.0"} {
				tone(t, filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i)), duration)
			}
			anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1600000}, true); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\n"), 0600); err != nil {
				t.Fatal(err)
			}
			station := Station{ID: 1, Slug: "station"}
			if err := (&Worker{DB: db, Root: root}).Recover(context.Background(), station); err != nil {
				t.Fatal(err)
			}
			if n := count(t, db, "SELECT count(*) FROM segments"); n != 3 {
				t.Fatalf("segments in the first database: %d, want 3", n)
			}
			if err := os.Remove(filepath.Join(dir, deleted)); err != nil {
				t.Fatal(err)
			}
			restored, _, _ := salvageFixture(t)
			for range 2 {
				if err := (&Worker{DB: restored, Root: root}).Recover(context.Background(), station); err != nil {
					t.Fatal(err)
				}
			}
			if n := count(t, restored, "SELECT count(*) FROM segments"); n != 2 {
				t.Errorf("segments in the restored database: %d, want the 2 that still exist", n)
			}
			if _, err := os.Stat(filepath.Join(dir, deleted)); !os.IsNotExist(err) {
				t.Errorf("the deleted recording was made again: %v", err)
			}
			// A backup older than the deletion still lists the recording. Its
			// row is kept, because the file may only be out of reach.
			if err := (&Worker{DB: db, Root: root}).Recover(context.Background(), station); err != nil {
				t.Errorf("with a backup that still lists the recording: %v", err)
			}
			if n := count(t, db, "SELECT count(*) FROM segments"); n != 3 {
				t.Errorf("segments in the older backup: %d, want 3", n)
			}
		})
	}
}

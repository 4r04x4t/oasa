package metadata

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestStoreAndHistoricalLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	a, b := Track{Raw: "A", Title: "A"}, Track{Raw: "B", Title: "B"}
	for _, step := range []struct {
		track Track
		at    time.Time
		want  bool
	}{
		{a, start, true}, {a, start.Add(time.Second), false},
		{b, start.Add(2 * time.Second), true}, {a, start.Add(3 * time.Second), true},
	} {
		got, err := Store(ctx, db, 1, step.track, step.at, start)
		if err != nil || got != step.want {
			t.Fatalf("stored=%v error=%v", got, err)
		}
	}
	if _, err := Store(ctx, db, 1, b, start.Add(time.Second), start); err == nil {
		t.Fatal("accepted out-of-order observation")
	}
	track, err := At(ctx, db, 1, start.Add(2500*time.Millisecond), start)
	if err != nil || track.Raw != "B" {
		t.Fatalf("historical track=%+v error=%v", track, err)
	}
	if _, err := At(ctx, db, 1, start.Add(2500*time.Millisecond), start.Add(2200*time.Millisecond)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("carried track across gap: %v", err)
	}
	base := float64(start.Unix())
	if _, err := db.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch)
		VALUES(1,?,?),(1,?,?)`, base, base+3.5, base+4, base+4.5); err != nil {
		t.Fatal(err)
	}
	track, err = AtCovered(ctx, db, 1, start.Add(2500*time.Millisecond), start)
	if err != nil || track.Raw != "B" {
		t.Fatalf("covered track=%+v error=%v", track, err)
	}
	for _, seconds := range []time.Duration{3700, 4200, 5000} {
		if _, err := AtCovered(ctx, db, 1, start.Add(seconds*time.Millisecond), start); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("invented track across metadata gap at %v: %v", seconds, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inserted, err := Store(ctx, db, 1, a, start.Add(4*time.Second), start)
	if err != nil || inserted {
		t.Fatalf("reopened store inserted=%v error=%v", inserted, err)
	}
	inserted, err = Store(ctx, db, 1, a, start.Add(6*time.Second), start.Add(5*time.Second))
	if err != nil || !inserted {
		t.Fatalf("new continuity inserted=%v error=%v", inserted, err)
	}
}

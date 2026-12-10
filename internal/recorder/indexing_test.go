package recorder

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const unindexableSchema = `CREATE TABLE go_unindexable_segments (
  filepath TEXT PRIMARY KEY, station_id INTEGER NOT NULL, start_time TEXT NOT NULL, end_time TEXT NOT NULL,
  reason TEXT NOT NULL, attempts INTEGER NOT NULL, size_bytes INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, updated_at TEXT NOT NULL)`

func writeRun(t *testing.T, dir string, anchor time.Time, trustedUS int64, manifest string) {
	t.Helper()
	data, _ := json.Marshal(runAnchor{Version: 1, UTC: anchor, TrustedUS: trustedUS})
	if err := os.WriteFile(filepath.Join(dir, "run.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
}

// countingProbe wraps ffprobe in a script that counts its invocations.
func countingProbe(t *testing.T) (string, func() int) {
	t.Helper()
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := filepath.Join(dir, "ffprobe")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho x >> '"+calls+"'\nexec '"+real+"' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return script, func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "x")
	}
}

// A segment that can never be indexed is retried with exponential backoff,
// not every second, then recorded as unindexable with its reason; recovery
// does not probe it again.
func TestUnindexableSegmentBacksOffAndIsMarked(t *testing.T) {
	db, root, dir := salvageFixture(t)
	if _, err := db.Exec(unindexableSchema); err != nil {
		t.Fatal(err)
	}
	probe, calls := countingProbe(t)
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "2")
	if err := os.WriteFile(filepath.Join(dir, "segment-000000001.mp3"), []byte("not audio at all"), 0600); err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	writeRun(t, dir, anchor, 5_000_000, "segment-000000000.mp3,0.000000,2.000000\nsegment-000000001.mp3,2.000000,4.000000\n")
	state := newIndexState()
	clock := anchor
	state.now = func() time.Time { return clock }
	// Ten minutes of the recorder's one-second ticks.
	for tick := 0; tick < 600; tick++ {
		_ = indexManifest(context.Background(), db, root, 1, dir, probe, state)
		clock = clock.Add(time.Second)
	}
	if n := count(t, db, "SELECT count(*) FROM segments WHERE status='completed'"); n != 1 {
		t.Fatalf("%d segments indexed, want the good one", n)
	}
	// The good segment needs a few probes; the bad one one per attempt.
	if n := calls(); n > unindexableAfter+4 {
		t.Fatalf("%d ffprobe runs in ten minutes; the bad segment was not backed off", n)
	}
	var attempts int
	var reason, start string
	if err := db.QueryRow(`SELECT attempts,reason,start_time FROM go_unindexable_segments WHERE filepath=?`,
		filepath.Join(dir, "segment-000000001.mp3")).Scan(&attempts, &reason, &start); err != nil {
		t.Fatal(err)
	}
	if attempts < unindexableAfter || !strings.Contains(reason, "cannot be indexed") || start != anchor.Add(2*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("attempts=%d reason=%q start=%s", attempts, reason, start)
	}
	before := calls()
	if err := indexManifest(context.Background(), db, root, 1, dir, probe, nil); err != nil {
		t.Fatalf("recovery reported a segment already given up: %v", err)
	}
	if calls() != before {
		t.Fatal("recovery probed a segment already given up")
	}
}

func TestIndexBackoffSchedule(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newIndexState()
	s.now = func() time.Time { return now }
	var waits []time.Duration
	for i := 0; i < 9; i++ {
		f := s.failure("a")
		waits = append(waits, f.next.Sub(now))
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60}
	for i := range want {
		if waits[i] != want[i]*time.Second {
			t.Fatalf("backoff %v", waits)
		}
	}
	if s.due("a") {
		t.Fatal("due before its time")
	}
	s.force = true
	if !s.due("a") {
		t.Fatal("the final pass skipped a failed segment")
	}
	s.failed["a"].given = true
	if s.due("a") {
		t.Fatal("the final pass retried a segment given up")
	}
}

// The final indexing of a run waits out a locked database instead of
// leaving the last segment unindexed until the next start.
func TestFinalIndexRetriesLockedDatabase(t *testing.T) {
	_, root, dir := salvageFixture(t)
	path := filepath.Join(root, "index.db")
	db, err := sql.Open("sqlite3", path+"?_busy_timeout=50")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "2")
	writeRun(t, dir, time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC), 3_000_000, "segment-000000000.mp3,0.000000,2.000000\n")
	other, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(1500 * time.Millisecond)
		conn.ExecContext(context.Background(), "COMMIT")
		close(released)
	}()
	state := newIndexState()
	state.force = true
	// One attempt fails with the lock …
	if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", state); err == nil || !transient(err) {
		t.Fatalf("expected a lock error, got %v", err)
	}
	// … the retried final pass succeeds once the lock is released.
	err = retryLocked(finalRetryDelays, func() error {
		return indexManifest(context.Background(), db, root, 1, dir, "ffprobe", state)
	})
	<-released
	if err != nil {
		t.Fatalf("final index: %v", err)
	}
	if n := count(t, db, "SELECT count(*) FROM go_finalized_segments"); n != 1 {
		t.Fatalf("%d finalized", n)
	}
}

// Recovery at the next start indexes a closed segment that the previous run
// failed to index.
func TestRecoveryIndexesOrphanedSegments(t *testing.T) {
	db, root, _ := salvageFixture(t)
	dir := filepath.Join(root, "recordings", "test", "run-7")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "2")
	tone(t, filepath.Join(dir, "segment-000000001.mp3"), "2")
	writeRun(t, dir, time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC), 4_500_000,
		"segment-000000000.mp3,0.000000,2.000000\nsegment-000000001.mp3,2.000000,4.000000\n")
	w := Worker{DB: db, Root: filepath.Join(root, "recordings")}
	if err := w.Recover(context.Background(), Station{ID: 1, Slug: "test"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments s JOIN go_finalized_segments f ON f.segment_id=s.id"); n != 2 {
		t.Fatalf("%d orphaned segments indexed, want 2", n)
	}
}

// When a new run's connect burst replays audio the previous run recorded, a
// segment wholly inside another is a duplicate: the better one stays.
func TestOverlappingDuplicateKeepsTheBetterSegment(t *testing.T) {
	db, _, _ := salvageFixture(t)
	at := func(s string) string { return "2026-12-10T" + s + "Z" }
	rows := []struct {
		id         int64
		start, end string
		finalized  bool
		salvaged   bool
	}{
		{33, at("08:37:44.047551078"), at("08:39:44.094308078"), true, false}, // new run, finalized
		{22, at("08:37:49.910854579"), at("08:38:00.220514579"), false, true}, // old run's salvaged tail, inside 33
		{72, at("08:43:40.426834843"), at("08:44:29.653138843"), false, true}, // partial overlap of 19 s with 75
		{75, at("08:44:10.699557746"), at("08:44:56.303548746"), false, true}, // keeps both
		{80, at("09:00:00"), at("09:00:10"), false, true},                     // salvaged, indexed first
		{81, at("08:59:59.5"), at("09:02:00"), true, false},                   // finalized, covers 80
	}
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status) VALUES(?,1,'x',?,?,?,'completed')`,
			r.id, "/r/"+string(rune('a'+r.id%26))+r.start, r.start, r.end); err != nil {
			t.Fatal(err)
		}
		if r.finalized {
			db.Exec(`INSERT INTO go_finalized_segments VALUES(?,0,0)`, r.id)
		}
		if r.salvaged {
			db.Exec(`INSERT INTO go_salvaged_segments VALUES(?,'x','x')`, r.id)
		}
	}
	for _, id := range []int64{33, 22, 72, 75, 80, 81} {
		var path string
		if err := db.QueryRow(`SELECT filepath FROM segments WHERE id=?`, id).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if err := resolveDuplicate(context.Background(), db, 1, path); err != nil {
			t.Fatal(err)
		}
	}
	got := map[int64]string{}
	r, err := db.Query(`SELECT id,status FROM segments`)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		var id int64
		var status string
		r.Scan(&id, &status)
		got[id] = status
	}
	r.Close()
	want := map[int64]string{33: "completed", 22: "duplicate", 72: "completed", 75: "completed", 80: "duplicate", 81: "completed"}
	for id, status := range want {
		if got[id] != status {
			t.Errorf("segment %d: %s, want %s", id, got[id], status)
		}
	}
}

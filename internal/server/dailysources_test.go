package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func dailyCleanupFixture(t *testing.T) (*destFixture, retentionCandidate) {
	t.Helper()
	f := offloadServer(t, "s3")
	start := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC)
	id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
	passOffload(t, f.s)
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1 WHERE station_id=1`); err != nil {
		t.Fatal(err)
	}
	candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
	return f, candidate
}

func TestDailyCleanupKeepsVerifiedOffloadAndIndex(t *testing.T) {
	f, candidate := dailyCleanupFixture(t)
	f.s.Offload.DeleteRemote = true
	if err := f.s.dailySourceCleanup(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(candidate.path) {
		t.Fatal("covered local copy was not removed")
	}
	status, local, key, _ := offloadRowState(t, f.s.DB, candidate.id)
	if status != "verified" || local != "removed" {
		t.Fatalf("offload status=%s local=%s", status, local)
	}
	var remote bytes.Buffer
	if _, err := f.s.Offload.Store.Get(context.Background(), key, &remote); err != nil || remote.String() != "audio" {
		t.Fatalf("remote copy %q: %v", remote.String(), err)
	}
	var segments, deletions, audits int
	if err := f.s.DB.QueryRow(`SELECT (SELECT count(*) FROM segments WHERE id=?),
		(SELECT count(*) FROM go_offload_remote_deletions),
		(SELECT count(*) FROM go_audit_log WHERE action='daily.delete_recordings')`, candidate.id).
		Scan(&segments, &deletions, &audits); err != nil {
		t.Fatal(err)
	}
	if segments != 1 || deletions != 0 || audits != 1 {
		t.Fatalf("segments=%d remote deletions=%d audits=%d", segments, deletions, audits)
	}
}

func TestDailyCleanupKeepsUnsafeSources(t *testing.T) {
	for _, tt := range []struct {
		name, query string
	}{
		{"disabled rule", `UPDATE go_daily_archive_rules SET enabled=0`},
		{"disabled cleanup", `UPDATE go_daily_archive_rules SET delete_recordings=0`},
		{"missing offload", `DELETE FROM go_segment_offloads`},
		{"failed offload", `UPDATE go_segment_offloads SET status='failed'`},
		{"weak offload", `UPDATE go_segment_offloads SET verify_grade='size'`},
		{"legacy layout", `UPDATE go_daily_archive_parts SET layout_proof_v1=''`},
		{"weak daily copy", `UPDATE go_destination_uploads SET verify_grade='size' WHERE source_kind='daily'`},
		{"new destination", `UPDATE go_daily_archive_rules SET destinations='s3,ftp'`},
		{"foreign duplicate", `UPDATE go_daily_archive_rules SET upload=1,item_prefix='test';
			UPDATE go_daily_archive_files SET item_id='test-20260301',status='skipped_duplicate',duplicate_of='foreign',
			duplicate_md5=0,md5='bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb'`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, candidate := dailyCleanupFixture(t)
			if _, err := f.s.DB.Exec(tt.query); err != nil {
				t.Fatal(err)
			}
			if err := f.s.dailySourceCleanup(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !exists(candidate.path) {
				t.Fatal("unsafe local source was removed")
			}
		})
	}
	for _, mode := range []string{"missing remote", "corrupt remote", "changed local", "retention disabled"} {
		t.Run(mode, func(t *testing.T) {
			f, candidate := dailyCleanupFixture(t)
			_, _, key, _ := offloadRowState(t, f.s.DB, candidate.id)
			switch mode {
			case "missing remote":
				if err := f.s.Offload.Store.Delete(context.Background(), key); err != nil {
					t.Fatal(err)
				}
			case "corrupt remote":
				f.s3.Put("oasa/"+key, []byte("wrong"), "")
			case "changed local":
				if err := os.WriteFile(candidate.path, []byte("wrong"), 0600); err != nil {
					t.Fatal(err)
				}
			case "retention disabled":
				f.s.RetentionDelete = false
			}
			err := f.s.dailySourceCleanup(context.Background())
			if mode == "changed local" && err == nil {
				t.Fatal("changed local source was not reported")
			}
			if mode != "changed local" && err != nil {
				t.Fatal(err)
			}
			if !exists(candidate.path) {
				t.Fatal("unsafe local source was removed")
			}
		})
	}
}

func TestDailyCleanupReportsInvalidSegmentMetadata(t *testing.T) {
	for _, query := range []string{
		`UPDATE segments SET size_bytes=size_bytes+1`,
		`UPDATE segments SET start_time='not a timestamp'`,
	} {
		t.Run(query, func(t *testing.T) {
			f, candidate := dailyCleanupFixture(t)
			if _, err := f.s.DB.Exec(query); err != nil {
				t.Fatal(err)
			}
			if err := f.s.dailySourceCleanup(context.Background()); err == nil || !exists(candidate.path) {
				t.Fatalf("invalid segment metadata: err=%v exists=%t", err, exists(candidate.path))
			}
		})
	}
}

func TestDailyCleanupRetriesAfterOffloadVerification(t *testing.T) {
	f := offloadServer(t, "s3")
	start := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC)
	id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
	candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
	if err := f.s.dailySourceCleanup(context.Background()); err != nil || !exists(path) {
		t.Fatalf("before offload: exists=%t err=%v", exists(path), err)
	}
	passOffload(t, f.s)
	for i := 0; i < 2; i++ {
		if err := f.s.dailySourceCleanup(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if exists(path) {
		t.Fatal("verified offload was not retried after cursor wrap")
	}
}

func TestDailyCleanupBoundsScan(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < dailyCleanupScanLimit; i++ {
		if _, err := tx.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,status,created_at)
			VALUES(1,?,?,'2026-03-01T10:00:00Z','recording','x')`, fmt.Sprintf("dummy-%d.mp3", i), fmt.Sprintf("dummy-%d", i)); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 3, 1, 11, 0, 0, 0, time.UTC)
	id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
	passOffload(t, f.s)
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), retentionCandidate{id: id, start: start, end: start.Add(5 * time.Minute)})
	if err := f.s.dailySourceCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var cursor int64
	if err := f.s.DB.QueryRow(`SELECT last_segment_id FROM go_daily_source_cleanup_cursor WHERE id=1`).Scan(&cursor); err != nil || cursor != dailyCleanupScanLimit || !exists(path) {
		t.Fatalf("cursor=%d exists=%t err=%v", cursor, exists(path), err)
	}
	db, err := OpenDatabase(ctx, filepath.Dir(f.s.Recordings))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := New(db, f.s.Recordings, f.s.Exports, false)
	restarted.Now, restarted.Offload, restarted.Destinations = f.s.Now, f.s.Offload, f.s.Destinations
	restarted.RetentionDelete = true
	if err := restarted.dailySourceCleanup(ctx); err != nil || exists(path) {
		t.Fatalf("second pass exists=%t err=%v", exists(path), err)
	}
}

func TestDailyCleanupBoundsReadbacks(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var paths []string
	for i := 0; i < dailyCleanupReadbacks+1; i++ {
		start := day.Add(time.Hour + time.Duration(i)*5*time.Minute)
		id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
		paths = append(paths, path)
		addCoveragePart(t, f.s, day, fmt.Sprintf("late%02d", i+1), timeRange{day, day.AddDate(0, 0, 1)},
			retentionCandidate{id: id, start: start, end: start.Add(5 * time.Minute)})
	}
	passOffload(t, f.s)
	if err := f.s.dailySourceCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	for i, path := range paths {
		if exists(path) != (i == dailyCleanupReadbacks) {
			t.Fatalf("first pass path %d exists=%t", i, exists(path))
		}
	}
	if err := f.s.dailySourceCleanup(ctx); err != nil || exists(paths[dailyCleanupReadbacks]) {
		t.Fatalf("second pass exists=%t err=%v", exists(paths[dailyCleanupReadbacks]), err)
	}
}

func TestDailyCleanupRechecksDuringReadback(t *testing.T) {
	for _, tt := range []struct{ name, query string }{
		{"cleanup disabled", `UPDATE go_daily_archive_rules SET delete_recordings=0`},
		{"rule disabled", `UPDATE go_daily_archive_rules SET enabled=0`},
		{"layout changed", `UPDATE go_daily_archive_parts SET layout=layout||' '`},
		{"destination changed", `UPDATE go_daily_archive_rules SET destinations='s3,ftp'`},
		{"copy weakened", `UPDATE go_destination_uploads SET verify_grade='size' WHERE source_kind='daily'`},
		{"playback pin", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, candidate := dailyCleanupFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			done := make(chan error, 1)
			go func() { done <- f.s.dailySourceCleanup(ctx) }()
			select {
			case <-blocked.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var mutationErr error
			var release func()
			if tt.name == "playback pin" {
				release = f.s.pin([]int64{candidate.id})
			} else {
				_, mutationErr = f.s.DB.Exec(tt.query)
			}
			close(blocked.resume)
			err := <-done
			if release != nil {
				release()
			}
			if mutationErr != nil || err != nil || !exists(candidate.path) {
				t.Fatalf("mutation=%v cleanup=%v exists=%t", mutationErr, err, exists(candidate.path))
			}
			if _, state, _, _ := offloadRowState(t, f.s.DB, candidate.id); state != "present" {
				t.Fatalf("state=%q", state)
			}
		})
	}
}

func TestDailyCleanupRecoversCancelledReadback(t *testing.T) {
	f, candidate := dailyCleanupFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	done := make(chan error, 1)
	go func() { done <- f.s.dailySourceCleanup(ctx) }()
	select {
	case <-blocked.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-done; err == nil || !exists(candidate.path) {
		t.Fatalf("cancelled cleanup err=%v exists=%t", err, exists(candidate.path))
	}
	if _, state, _, _ := offloadRowState(t, f.s.DB, candidate.id); state != "present" {
		t.Fatalf("cancelled cleanup left state=%q", state)
	}
	if err := f.s.finishOffloadRemovals(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, state, _, _ := offloadRowState(t, f.s.DB, candidate.id); state != "present" || !exists(candidate.path) {
		t.Fatalf("recovered state=%q exists=%t", state, exists(candidate.path))
	}
}

func TestDailyCleanupRetriesSkippedCoverageFairly(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var paths []string
	for i := 0; i < 2; i++ {
		start := day.Add(time.Hour + time.Duration(i)*5*time.Minute)
		id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
		paths = append(paths, path)
		addCoveragePart(t, f.s, day, fmt.Sprintf("late%02d", i+1), timeRange{day, day.AddDate(0, 0, 1)},
			retentionCandidate{id: id, start: start, end: start.Add(5 * time.Minute)})
	}
	passOffload(t, f.s)
	var proof string
	if err := f.s.DB.QueryRow(`SELECT layout_proof_v1 FROM go_daily_archive_parts WHERE part='late01'`).Scan(&proof); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout_proof_v1='' WHERE part='late01'`); err != nil {
		t.Fatal(err)
	}
	if err := f.s.dailySourceCleanup(ctx); err != nil || !exists(paths[0]) || exists(paths[1]) {
		t.Fatalf("first pass first=%t second=%t err=%v", exists(paths[0]), exists(paths[1]), err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout_proof_v1=? WHERE part='late01'`, proof); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.s.dailySourceCleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if exists(paths[0]) {
		t.Fatal("previously skipped source was not retried")
	}
}

func TestDailyCleanupRetainsUncoveredCrossDaySegment(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	start := time.Date(2026, 3, 1, 23, 58, 0, 0, time.UTC)
	id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
	passOffload(t, f.s)
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	candidate := retentionCandidate{id: id, start: start, end: start.Add(5 * time.Minute)}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
	if err := f.s.dailySourceCleanup(ctx); err != nil || !exists(path) {
		t.Fatalf("uncovered cross-day source exists=%t: %v", exists(path), err)
	}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour).AddDate(0, 0, 1), candidate)
	for i := 0; i < 2; i++ {
		if err := f.s.dailySourceCleanup(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if exists(path) {
		t.Fatal("fully covered cross-day source was not removed")
	}
}

func TestDailyCleanupReportsCoverageErrors(t *testing.T) {
	f, candidate := dailyCleanupFixture(t)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout='not json'`); err != nil {
		t.Fatal(err)
	}
	err := f.s.dailySourceCleanup(context.Background())
	if err == nil || !strings.Contains(err.Error(), "layout of") || !exists(candidate.path) {
		t.Fatalf("coverage error=%v exists=%t", err, exists(candidate.path))
	}
}

func TestDailyCleanupAfterRenderedDayAndLateOffload(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	fakeDestinations(t, s, "download")
	s.Offload = &OffloadConfig{Store: s.Destinations["s3"], Destination: "s3", Backfill: true, DeleteRemote: true}
	s.RetentionDelete = true
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,delete_recordings,updated_at)
			VALUES(1,1,0,'original','2026-03-01','s3',1,'x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	runCopies(t, s, 2)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("day status=%s: %s", status, message)
	}
	rows, err := s.DB.Query(`SELECT id,filepath FROM segments ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	type segment struct {
		id   int64
		path string
	}
	var segments []segment
	for rows.Next() {
		var seg segment
		if err := rows.Scan(&seg.id, &seg.path); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		segments = append(segments, seg)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, seg := range segments {
		info, err := os.Stat(seg.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE segments SET size_bytes=? WHERE id=?;
				INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`,
			info.Size(), seg.id, seg.id, info.Size(), info.ModTime().UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	passOffload(t, s)
	for i := 0; i < 2; i++ {
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, seg := range segments {
		if exists(seg.path) {
			t.Fatalf("segment %d was not removed after offload", seg.id)
		}
		status, local, key, _ := offloadRowState(t, s.DB, seg.id)
		var remote bytes.Buffer
		if status != "verified" || local != "removed" {
			t.Fatalf("segment %d status=%s local=%s", seg.id, status, local)
		}
		if _, err := s.Offload.Store.Get(ctx, key, &remote); err != nil || remote.Len() == 0 {
			t.Fatalf("segment %d remote bytes=%d: %v", seg.id, remote.Len(), err)
		}
	}
}

type slowReadback struct {
	Destination
	entered, release chan struct{}
}

func (z *slowReadback) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	close(z.entered)
	select {
	case <-z.release:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	return z.Destination.Get(ctx, key, w)
}

// Retention downloads every expired segment from the offload destination
// before it removes the local copy, which takes hours for a long archive.
// No daily rule deletes recordings here, so the daily archive of every
// station must go on meanwhile.
func TestDailyArchiveGoesOnWhileRetentionReadsRemoteCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addOffloadSegment(t, f.s, time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), []byte("old audio"), false)
	passOffload(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE stations SET retention_days=30 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := setRetentionPolicy(ctx, f.s.DB, 1, true, f.s.clock()); err != nil {
		t.Fatal(err)
	}
	coverageRule(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_recordings=0`); err != nil {
		t.Fatal(err)
	}
	f.s.RetentionDelete = true
	store := &slowReadback{f.s.Offload.Store, make(chan struct{}), make(chan struct{})}
	f.s.Offload.Store, f.s.Destinations["s3"] = store, store
	retention := make(chan error, 1)
	go func() { _, err := f.s.RetentionPass(ctx); retention <- err }()
	select {
	case <-store.entered:
	case err := <-retention:
		t.Fatalf("retention read nothing back: %v", err)
	}
	daily := make(chan error, 1)
	go func() { daily <- f.s.dailyPass(ctx) }()
	blocked := false
	select {
	case err := <-daily:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		blocked = true
		t.Error("the daily archive pass waits for the retention pass, although no rule deletes recordings")
	}
	close(store.release)
	if err := <-retention; err != nil {
		t.Error(err)
	}
	if blocked {
		if err := <-daily; err != nil {
			t.Error(err)
		}
	}
}

// countingReadback reports every readback and holds the first one.
type countingReadback struct {
	Destination
	reads            atomic.Int32
	entered, release chan struct{}
}

func (z *countingReadback) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	if z.reads.Add(1) == 1 {
		close(z.entered)
		select {
		case <-z.release:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	time.Sleep(20 * time.Millisecond)
	return z.Destination.Get(ctx, key, w)
}

// A storage cap and a range deletion take turns with a long retention pass
// instead of waiting until it has read back every expired segment.
func TestRetentionPassLetsOtherDeletionsTakeTurns(t *testing.T) {
	const segments = 8
	f := offloadServer(t, "s3")
	ctx := context.Background()
	for i := range segments {
		addOffloadSegment(t, f.s, time.Date(2026, 1, 1, 10, 5*i, 0, 0, time.UTC), []byte("old audio "+strconv.Itoa(i)), false)
	}
	for range segments {
		passOffload(t, f.s)
	}
	if _, err := f.s.DB.Exec(`UPDATE stations SET retention_days=30 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := setRetentionPolicy(ctx, f.s.DB, 1, true, f.s.clock()); err != nil {
		t.Fatal(err)
	}
	f.s.RetentionDelete = true
	store := &countingReadback{Destination: f.s.Offload.Store, entered: make(chan struct{}), release: make(chan struct{})}
	f.s.Offload.Store, f.s.Destinations["s3"] = store, store
	type outcome struct {
		pass retentionPass
		err  error
	}
	retention := make(chan outcome, 1)
	go func() { pass, err := f.s.RetentionPass(ctx); retention <- outcome{pass, err} }()
	select {
	case <-store.entered:
	case result := <-retention:
		t.Fatalf("retention read nothing back: %+v", result)
	}
	turn := make(chan int32, 1)
	go func() {
		f.s.retentionMu.Lock()
		defer f.s.retentionMu.Unlock()
		turn <- store.reads.Load()
	}()
	time.Sleep(50 * time.Millisecond)
	close(store.release)
	if reads := <-turn; reads >= segments {
		t.Errorf("another deletion had to wait for all %d readbacks", reads)
	}
	if result := <-retention; result.err != nil || result.pass.Deleted != segments {
		t.Errorf("retention removed %d of %d local copies: %v", result.pass.Deleted, segments, result.err)
	}
}

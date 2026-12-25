package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
)

type retentionFixture struct {
	s    *Server
	root string
	dir  string
	now  time.Time
}

func newRetentionFixture(t *testing.T) *retentionFixture {
	t.Helper()
	storage := t.TempDir()
	db, err := OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	root, err := filepath.EvalSymlinks(storage)
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, "recordings")
	dir := filepath.Join(root, "local", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s := New(db, root, filepath.Join(storage, "exports"), false)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,retention_days,created_at)
		VALUES (1,'Local','local','http://127.0.0.1/stream',30,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	return &retentionFixture{s: s, root: root, dir: dir, now: now}
}

// segment writes a file and indexes it as a segment that ended ageDays ago.
func (f *retentionFixture) segment(t *testing.T, name string, ageDays float64) (int64, string) {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(strings.Repeat("a", 1000)), 0600); err != nil {
		t.Fatal(err)
	}
	return f.row(t, path, ageDays), path
}

func (f *retentionFixture) row(t *testing.T, path string, ageDays float64) int64 {
	t.Helper()
	end := f.now.Add(-time.Duration(ageDays * 24 * float64(time.Hour)))
	start := end.Add(-5 * time.Minute)
	result, err := f.s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		VALUES (1,?,?,?,?,300,1000,'completed',?)`, filepath.Base(path), path, start.Format(time.RFC3339Nano),
		end.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	return id
}

func (f *retentionFixture) enable(t *testing.T) {
	t.Helper()
	if err := setRetentionPolicy(context.Background(), f.s.DB, 1, true, f.now); err != nil {
		t.Fatal(err)
	}
}

func (f *retentionFixture) pass(t *testing.T) retentionPass {
	t.Helper()
	pass, err := f.s.RetentionPass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pass
}

func (f *retentionFixture) station(t *testing.T) StationRetention {
	t.Helper()
	plan, err := f.s.RetentionPlan(context.Background())
	if err != nil || len(plan) != 1 {
		t.Fatalf("plan=%v err=%v", plan, err)
	}
	return plan[0]
}

func (f *retentionFixture) verifiedOffload(t *testing.T, id int64, path string) {
	t.Helper()
	if f.s.Offload == nil {
		fakeDestinations(t, f.s, "download")
		f.s.Offload = &OffloadConfig{Store: f.s.Destinations["s3"], Destination: "s3"}
	}
	md5, sha, size, err := fileDigests(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("segments/test/%d.mp3", id)
	if _, err := f.s.Offload.Store.Put(context.Background(), key, path,
		destination.Fingerprint{Size: size, MD5: md5, SHA256: sha}, noParts); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
		(segment_id,destination,object_key,size_bytes,sha256,status,verify_grade,created_at)
		VALUES (?,'s3',?,?,?,'verified','download','x')`, id, key, size, sha); err != nil {
		t.Fatal(err)
	}
}

func (f *retentionFixture) rangeCandidates(t *testing.T) []retentionCandidate {
	t.Helper()
	plan, _, err := f.s.rangeCandidates(context.Background(), f.s.DB, 1, f.now.Add(-500*24*time.Hour), f.now, false)
	if err != nil {
		t.Fatal(err)
	}
	return plan.Candidates
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func rows(t *testing.T, f *retentionFixture, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.s.DB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRetentionLegacyDaysAloneNeverDeletes(t *testing.T) {
	f := newRetentionFixture(t)
	f.s.RetentionDelete = true
	_, old := f.segment(t, "segment-000000001.mp3", 400)
	f.pass(t)
	if !exists(old) || rows(t, f, "SELECT count(*) FROM segments") != 1 {
		t.Fatal("legacy retention_days deleted a recording without an explicit policy")
	}
	if station := f.station(t); station.Enabled || station.Candidates != 0 || station.AwaitingCopy != 1 {
		t.Fatalf("preview=%+v", station)
	}
}

func TestRetentionReportOnlyDeletesNothing(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	id, old := f.segment(t, "segment-000000001.mp3", 31)
	f.verifiedOffload(t, id, old)
	pass := f.pass(t)
	if pass.Mode != "report" || pass.Deleted != 0 || !exists(old) || rows(t, f, "SELECT count(*) FROM segments") != 1 {
		t.Fatalf("report-only pass changed data: %+v", pass)
	}
	station := f.station(t)
	if !station.Enabled || station.Candidates != 1 || station.CandidateBytes != 1000 || station.OldestStart == nil {
		t.Fatalf("preview=%+v", station)
	}
}

func TestRetentionDeletesOnlyExpiredSegments(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	oldID, old := f.segment(t, "segment-000000001.mp3", 31)
	_, recent := f.segment(t, "segment-000000002.mp3", 29)
	f.verifiedOffload(t, oldID, old)
	if _, err := f.s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES (?,1000,1)`, oldID); err != nil {
		t.Fatal(err)
	}
	pass := f.pass(t)
	if pass.Deleted != 1 || pass.FreedBytes != 1000 {
		t.Fatalf("pass=%+v", pass)
	}
	if exists(old) || !exists(recent) {
		t.Fatal("wrong file deleted")
	}
	if rows(t, f, "SELECT count(*) FROM segments WHERE id=?", oldID) != 1 ||
		rows(t, f, "SELECT count(*) FROM go_finalized_segments") != 1 ||
		rows(t, f, "SELECT count(*) FROM go_segment_offloads WHERE segment_id=? AND local_state='removed'", oldID) != 1 {
		t.Fatal("remote segment index was not preserved")
	}
	if pass := f.pass(t); pass.Deleted != 0 {
		t.Fatalf("second pass deleted again: %+v", pass)
	}
	release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: oldID}})
	if err != nil || !exists(old) {
		t.Fatalf("retained remote segment could not be played: %v", err)
	}
	release()
}

func TestRetentionKeepsProtectedSegments(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	published, publishedPath := f.segment(t, "segment-000000001.mp3", 40)
	_, exported := f.segment(t, "segment-000000002.mp3", 39)
	_, transcribed := f.segment(t, "segment-000000003.mp3", 38)
	finishedID, finished := f.segment(t, "segment-000000004.mp3", 37)
	f.verifiedOffload(t, finishedID, finished)
	if _, err := f.s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES (?,1000,1);
		INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES ('a',?,'item','f.mp3','t','d','verified','x','x')`, published, published); err != nil {
		t.Fatal(err)
	}
	span := func(ageDays float64) (string, string) {
		end := f.now.Add(-time.Duration(ageDays*24) * time.Hour)
		return end.Add(-time.Minute).Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)
	}
	start, end := span(39)
	if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES ('go-1',1,?,?,'pending','x')`, start, end); err != nil {
		t.Fatal(err)
	}
	start, end = span(37)
	if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES ('go-2',1,?,?,'completed','x')`, start, end); err != nil {
		t.Fatal(err)
	}
	start, end = span(38)
	if _, err := f.s.DB.Exec(`INSERT INTO go_transcript_jobs
		(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES ('tr',1,?,?,'auto','local','interrupted',1,'x','x')`, start, end); err != nil {
		t.Fatal(err)
	}
	if station := f.station(t); station.Protected != 3 || station.Candidates != 1 {
		t.Fatalf("preview=%+v", station)
	}
	f.pass(t)
	if !exists(publishedPath) || !exists(exported) || !exists(transcribed) || exists(finished) {
		t.Fatal("protection not applied")
	}
}

func TestRetentionProtectsUnverifiedPrivateCopies(t *testing.T) {
	for _, tc := range []struct {
		status    string
		grade     string
		badHash   bool
		protected bool
	}{
		{"pending", "", false, true},
		{"uploading", "", false, true},
		{"uncertain", "", false, true},
		{"failed", "", false, true},
		{"deleting", "", false, true},
		{"unknown", "", false, true},
		{"verified", "", false, true},
		{"verified", "size", false, true},
		{"verified", "checksum", true, true},
		{"verified", "checksum", false, false},
		{"verified", "download", false, false},
		{"deleted", "", false, false},
		{"superseded", "", false, false},
	} {
		t.Run(fmt.Sprintf("%s-%s-bad-hash-%t", tc.status, tc.grade, tc.badHash), func(t *testing.T) {
			f := newRetentionFixture(t)
			f.enable(t)
			f.s.RetentionDelete = true
			id, path := f.segment(t, "segment-000000001.mp3", 40)
			sha := strings.Repeat("a", 64)
			if tc.badHash {
				sha = strings.Repeat("z", 64)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads
				(id,destination,source_kind,source_id,station_id,remote_key,path,status,verify_grade,sha256,size_bytes,created_at,updated_at)
				VALUES ('copy','s3','segment',CAST(? AS TEXT),1,'remote',?,?,?,?,1000,'x','x')`, id, path, tc.status, tc.grade, sha); err != nil {
				t.Fatal(err)
			}
			plan := f.station(t)
			if got := plan.Protected == 1 && plan.Candidates == 0; got != tc.protected {
				t.Fatalf("status %s: preview=%+v", tc.status, plan)
			}
			pass := f.pass(t)
			if !exists(path) || pass.Deleted != 0 || rows(t, f, "SELECT count(*) FROM segments WHERE id=?", id) != 1 {
				t.Fatalf("status %s: pass=%+v file exists=%t", tc.status, pass, exists(path))
			}
		})
	}
}

func TestRetentionProtectsUnverifiedOffload(t *testing.T) {
	for _, tc := range []struct {
		status, grade, local string
		badHash              bool
		protected            bool
	}{
		{"pending", "", "present", false, true},
		{"failed", "", "present", false, true},
		{"verified", "", "present", false, true},
		{"verified", "size", "present", false, true},
		{"verified", "checksum", "present", true, true},
		{"verified", "checksum", "removing", false, true},
		{"verified", "checksum", "present", false, false},
		{"verified", "download", "present", false, false},
	} {
		t.Run(fmt.Sprintf("%s-%s-%s-bad-hash-%t", tc.status, tc.grade, tc.local, tc.badHash), func(t *testing.T) {
			f := newRetentionFixture(t)
			f.enable(t)
			id, path := f.segment(t, "segment-000000001.mp3", 40)
			sha := strings.Repeat("a", 64)
			if tc.badHash {
				sha = strings.Repeat("z", 64)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
				(segment_id,destination,object_key,size_bytes,status,verify_grade,local_state,sha256,created_at)
				VALUES (?,'s3','segments/test',1000,?,?,?,?,'x')`, id, tc.status, tc.grade, tc.local, sha); err != nil {
				t.Fatal(err)
			}
			plan := f.station(t)
			if got := plan.Protected == 1 && plan.Candidates == 0; got != tc.protected {
				t.Fatalf("preview=%+v", plan)
			}
			if tc.protected {
				f.s.RetentionDelete = true
				if pass := f.pass(t); pass.Deleted != 0 || !exists(path) {
					t.Fatalf("protected offload was deleted: %+v", pass)
				}
			}
		})
	}
}

func TestRetentionRechecksFailedCopyAfterPreview(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	id, path := f.segment(t, "segment-000000001.mp3", 40)
	candidates := f.rangeCandidates(t)
	if len(candidates) != 1 {
		t.Fatalf("candidates=%+v", candidates)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads
		(id,destination,source_kind,source_id,station_id,remote_key,path,status,created_at,updated_at)
		VALUES ('copy','s3','segment',CAST(? AS TEXT),1,'remote',?,'failed','x','x')`, id, path); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := f.s.deleteBatch(context.Background(), 1, candidates, "manual", "")
	if err != nil || deleted != 0 || !exists(path) || rows(t, f, "SELECT count(*) FROM segments WHERE id=?", id) != 1 {
		t.Fatalf("deleted=%d exists=%t err=%v", deleted, exists(path), err)
	}
}

func TestRetentionRechecksPendingOffloadAfterPreview(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	id, path := f.segment(t, "segment-000000001.mp3", 40)
	candidates := f.rangeCandidates(t)
	if len(candidates) != 1 {
		t.Fatalf("candidates=%+v", candidates)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
		(segment_id,destination,object_key,size_bytes,status,created_at)
		VALUES (?,'s3','segments/test',1000,'pending','x')`, id); err != nil {
		t.Fatal(err)
	}
	deleted, _, err := f.s.deleteBatch(context.Background(), 1, candidates, "manual", "")
	if err != nil || deleted != 0 || !exists(path) {
		t.Fatalf("deleted=%d exists=%t err=%v", deleted, exists(path), err)
	}
}

func TestRetentionDoesNotTombstoneCopyForStaleCandidate(t *testing.T) {
	for _, changed := range []string{"path", "station"} {
		t.Run(changed, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.enable(t)
			f.s.Offload = &OffloadConfig{DeleteRemote: true}
			id, path := f.segment(t, "segment-000000001.mp3", 40)
			candidates := f.rangeCandidates(t)
			if len(candidates) != 1 {
				t.Fatalf("candidates=%+v", candidates)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
				(segment_id,destination,object_key,size_bytes,status,verify_grade,sha256,created_at)
				VALUES (?,'s3','segments/test',1000,'verified','checksum',?,'x')`, id, strings.Repeat("a", 64)); err != nil {
				t.Fatal(err)
			}
			if changed == "path" {
				if _, err := f.s.DB.Exec(`UPDATE segments SET filepath=? WHERE id=?`, path+".new", id); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,retention_days,created_at)
					VALUES (2,'Other','other','http://127.0.0.1/stream',30,'2026-01-01T00:00:00Z')`); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.DB.Exec(`UPDATE segments SET station_id=2 WHERE id=?`, id); err != nil {
					t.Fatal(err)
				}
			}
			deleted, _, err := f.s.deleteBatch(context.Background(), 1, candidates, "manual", "")
			if err != nil || deleted != 0 || !exists(path) {
				t.Fatalf("deleted=%d exists=%t err=%v", deleted, exists(path), err)
			}
			if n := rows(t, f, "SELECT count(*) FROM go_offload_remote_deletions"); n != 0 {
				t.Fatalf("stale candidate scheduled %d remote deletions", n)
			}
		})
	}
}

func TestRetentionSkipsChangedCandidateMetadata(t *testing.T) {
	for _, field := range []string{"start", "end", "status", "size", "salvaged"} {
		t.Run(field, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.enable(t)
			id, path := f.segment(t, "segment-000000001.mp3", 40)
			candidates := f.rangeCandidates(t)
			if len(candidates) != 1 {
				t.Fatalf("candidates=%+v", candidates)
			}
			var err error
			switch field {
			case "start":
				_, err = f.s.DB.Exec(`UPDATE segments SET start_time=? WHERE id=?`, f.now.Add(-time.Hour).Format(time.RFC3339Nano), id)
			case "end":
				_, err = f.s.DB.Exec(`UPDATE segments SET end_time=? WHERE id=?`, f.now.Format(time.RFC3339Nano), id)
			case "status":
				_, err = f.s.DB.Exec(`UPDATE segments SET status='recording' WHERE id=?`, id)
			case "size":
				_, err = f.s.DB.Exec(`UPDATE segments SET size_bytes=2000 WHERE id=?`, id)
			case "salvaged":
				_, err = f.s.DB.Exec(`INSERT INTO go_salvaged_segments(segment_id,reason,created_at) VALUES (?,'test','x')`, id)
			}
			if err != nil {
				t.Fatal(err)
			}
			deleted, _, err := f.s.deleteBatch(context.Background(), 1, candidates, "manual", "")
			if err != nil || deleted != 0 || !exists(path) || rows(t, f, "SELECT count(*) FROM segments WHERE id=?", id) != 1 {
				t.Fatalf("deleted=%d exists=%t err=%v", deleted, exists(path), err)
			}
		})
	}
}

func TestStationDeletionDoesNotTombstoneMovedSegment(t *testing.T) {
	f := newRetentionFixture(t)
	id, _ := f.segment(t, "segment-000000001.mp3", 40)
	if _, err := f.s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,retention_days,created_at)
		VALUES (2,'Other','other','http://127.0.0.1/stream',30,'2026-01-01T00:00:00Z');
		INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,status,created_at)
		VALUES (?,'s3','segments/test',1000,'verified','x');
		UPDATE segments SET station_id=2 WHERE id=?`, id, id); err != nil {
		t.Fatal(err)
	}
	tx, err := f.s.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := f.s.tombstoneRemoteCopies(context.Background(), tx, 1, []int64{id}, "manual"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, f, "SELECT count(*) FROM go_offload_remote_deletions"); n != 0 {
		t.Fatalf("moved segment scheduled %d remote deletions", n)
	}
}

func TestOffloadPlanningKeepsOtherCopyProtections(t *testing.T) {
	f := newRetentionFixture(t)
	first, firstPath := f.segment(t, "segment-000000001.mp3", 40)
	second, secondPath := f.segment(t, "segment-000000002.mp3", 40)
	for _, id := range []int64{first, second} {
		if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
			(segment_id,destination,object_key,size_bytes,status,created_at)
			VALUES (?,'s3',?,1000,'pending','x')`, id, fmt.Sprintf("segments/%d", id)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads
		(id,destination,source_kind,source_id,station_id,remote_key,path,status,created_at,updated_at)
		VALUES ('copy','s3','segment',CAST(? AS TEXT),1,'remote',?,'failed','x','x')`, second, secondPath); err != nil {
		t.Fatal(err)
	}
	plan, _, err := f.s.rangeCandidates(context.Background(), f.s.DB, 1, f.now.Add(-50*24*time.Hour), f.now, true)
	if err != nil || len(plan.Candidates) != 1 || plan.Candidates[0].path != firstPath || plan.Protected != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
}

func TestRetentionKeepsRowsOfMissingFilesAndPathsOutsideRoot(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	f.row(t, filepath.Join(f.dir, "segment-000000009.mp3"), 50)
	outside := filepath.Join(filepath.Dir(f.root), "outside.mp3")
	if err := os.WriteFile(outside, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	f.row(t, outside, 50)
	station := f.station(t)
	if station.MissingFiles != 1 || station.Skipped != 1 || station.Candidates != 0 {
		t.Fatalf("preview=%+v", station)
	}
	f.pass(t)
	if !exists(outside) || rows(t, f, "SELECT count(*) FROM segments") != 2 {
		t.Fatal("a missing or outside file changed the index")
	}
}

func TestRetentionFinishesInterruptedDeletions(t *testing.T) {
	f := newRetentionFixture(t)
	leftover := filepath.Join(f.dir, "segment-000000001.mp3")
	reindexed := filepath.Join(f.dir, "segment-000000002.mp3")
	for _, path := range []string{leftover, reindexed} {
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DB.Exec(`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,size_bytes,deleted_at,reason)
			VALUES (1,?,'a','b',1,'c','manual')`, path); err != nil {
			t.Fatal(err)
		}
	}
	f.row(t, reindexed, 50)
	f.pass(t)
	if exists(leftover) || !exists(reindexed) {
		t.Fatal("interrupted deletion not finished correctly")
	}
	if rows(t, f, "SELECT count(*) FROM go_retention_deletions WHERE file_removed=0") != 0 ||
		rows(t, f, "SELECT count(*) FROM go_retention_deletions WHERE filepath=? AND file_removed=2", reindexed) != 1 {
		t.Fatal("tombstones not completed")
	}
}

func TestRetentionPreservesLegacyPendingAutomaticDeletions(t *testing.T) {
	for _, reason := range []string{"retention", "cap", "daily"} {
		t.Run(reason, func(t *testing.T) {
			f := newRetentionFixture(t)
			path := filepath.Join(f.dir, "segment-000000001.mp3")
			if err := os.WriteFile(path, []byte("only copy"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_retention_deletions
				(station_id,filepath,start_time,end_time,size_bytes,deleted_at,reason)
				VALUES (1,?,'a','b',9,'c',?)`, path, reason); err != nil {
				t.Fatal(err)
			}
			if err := f.s.finishTombstones(context.Background()); err == nil {
				t.Fatal("unproven deletion was not reported")
			}
			if !exists(path) || rows(t, f, `SELECT count(*) FROM go_retention_deletions WHERE filepath=? AND file_removed=0`, path) != 1 {
				t.Fatal("unproven interrupted deletion was not preserved for inspection")
			}
		})
	}
}

func TestRetentionTombstoneWaitsForConcurrentReindex(t *testing.T) {
	f := newRetentionFixture(t)
	path := filepath.Join(f.dir, "segment-000000003.mp3")
	if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,size_bytes,deleted_at)
		VALUES (1,?,'a','b',5,'c')`, path); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		VALUES (1,?,?,'2026-01-01T00:00:00Z','2026-01-01T00:05:00Z',300,5,'completed','x')`, filepath.Base(path), path); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- f.s.finishTombstones(ctx) }()
	deadline := time.Now().Add(300 * time.Millisecond)
	for exists(path) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	removedBeforeCommit := !exists(path)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if removedBeforeCommit || !exists(path) {
		t.Fatal("tombstone removed a concurrently reindexed file")
	}
	if rows(t, f, "SELECT count(*) FROM go_retention_deletions WHERE filepath=? AND file_removed=2", path) != 1 {
		t.Fatal("reindexed file was not preserved")
	}
}

func TestRetentionTombstoneRejectsOutsideSymlinkParent(t *testing.T) {
	f := newRetentionFixture(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "audio.mp3")
	if err := os.WriteFile(target, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.root, "redirected")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(link, "audio.mp3")
	if _, err := f.s.DB.Exec(`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,size_bytes,deleted_at)
		VALUES (1,?,'a','b',5,'c')`, path); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finishTombstones(context.Background()); err == nil {
		t.Fatal("outside symlink parent was not rejected")
	}
	if !exists(target) {
		t.Fatal("tombstone deleted a file outside the recordings directory")
	}
}

func TestRetentionPreservesInterruptedOriginalOfSalvagedSegment(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	id, salvaged := f.segment(t, "salvaged-000000003.mp3", 40)
	original := filepath.Join(f.dir, "segment-000000003.mp3")
	if err := os.WriteFile(original, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_salvaged_segments(segment_id,reason,created_at) VALUES (?,'r','x')`, id); err != nil {
		t.Fatal(err)
	}
	f.verifiedOffload(t, id, salvaged)
	pass := f.pass(t)
	if exists(salvaged) || !exists(original) || pass.Deleted != 1 || pass.FreedBytes != 1000 {
		t.Fatalf("salvaged copy or original handled incorrectly: %+v", pass)
	}
	if rows(t, f, `SELECT count(*) FROM segments WHERE id=?`, id) != 1 ||
		rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE segment_id=? AND local_state='removed'`, id) != 1 {
		t.Fatal("salvaged offload index was not preserved for recovery")
	}
}

func TestRetentionPolicyThroughStationSettings(t *testing.T) {
	f := newRetentionFixture(t)
	f.s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test"+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://example.test")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		w := httptest.NewRecorder()
		f.s.ServeHTTP(w, req)
		return w
	}
	base := `{"name":"Local","slug":"local","stream_url":"http://127.0.0.1/stream","description":"","mode":"bypass","transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":false,"retention_days":30`
	enabled := func() int { return rows(t, f, "SELECT count(*) FROM go_retention_policies WHERE station_id=1") }
	if w := post("/api/stations/1/settings", base+`,"retention_enabled":true}`); w.Code != http.StatusOK || enabled() != 1 {
		t.Fatalf("enable=%d %s", w.Code, w.Body)
	}
	if w := post("/api/stations/1/settings", base+`}`); w.Code != http.StatusOK || enabled() != 1 {
		t.Fatalf("omitted field changed policy=%d", w.Code)
	}
	if w := post("/api/stations/1/settings", base+`,"retention_enabled":false}`); w.Code != http.StatusOK || enabled() != 0 {
		t.Fatalf("disable=%d", w.Code)
	}
	created := strings.Replace(base, `"local"`, `"second"`, 1) + `,"retention_enabled":true}`
	if w := post("/api/stations", created); w.Code != http.StatusCreated ||
		rows(t, f, "SELECT count(*) FROM go_retention_policies p JOIN stations s ON s.id=p.station_id WHERE s.slug='second'") != 1 {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_retention_deletions
		(station_id,filepath,start_time,end_time,size_bytes,deleted_at,reason) VALUES
		(1,'/old','a','b',3,'c','daily'),(1,'/manual','a','b',3,'c','manual');
		INSERT INTO go_offload_remote_deletions(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3','segments/old',1,'retention','pending','x','x'),
		('s3','segments/manual',1,'manual','pending','x','x')`); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.test/api/retention", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, req)
	var report struct {
		DeleteEnabled bool               `json:"delete_enabled"`
		Stations      []StationRetention `json:"stations"`
		Pending       int                `json:"unverified_pending"`
		RemotePending int                `json:"unverified_remote_pending"`
	}
	if err := json.NewDecoder(w.Body).Decode(&report); err != nil || w.Code != http.StatusOK || report.DeleteEnabled ||
		len(report.Stations) != 2 || report.Pending != 1 || report.RemotePending != 1 {
		t.Fatalf("report=%d %+v %v", w.Code, report, err)
	}
}

func TestParseMinFree(t *testing.T) {
	for value, want := range map[string]MinFree{
		"": {}, "20GiB": {Bytes: 20 << 30}, "500 MB": {Bytes: 500e6}, "1073741824": {Bytes: 1 << 30},
		"1.5TiB": {Bytes: 3 << 39}, "10%": {Percent: 10},
	} {
		if got, err := ParseMinFree(value); err != nil || got != want {
			t.Errorf("%q=%+v %v", value, got, err)
		}
	}
	for _, invalid := range []string{"0", "100%", "-5GiB", "abc", "10 apples", "0%", "1KB"} {
		if _, err := ParseMinFree(invalid); err == nil {
			t.Errorf("%q accepted", invalid)
		}
	}
	if (MinFree{}).threshold(100<<30) != 5<<30 || (MinFree{}).threshold(4<<30) != 1<<30 || (MinFree{Percent: 10}).threshold(100) != 10 {
		t.Fatal("thresholds")
	}
}

func TestClassifyStorageHysteresis(t *testing.T) {
	hours := func(h float64) *float64 { return &h }
	cases := []struct {
		free     uint64
		left     *float64
		previous string
		want     string
	}{
		{100, nil, "", "ok"}, {99, nil, "ok", "low"}, {104, nil, "low", "low"}, {106, nil, "low", "ok"},
		{200, hours(71), "ok", "warning"}, {200, hours(80), "warning", "warning"}, {200, hours(83), "ok", "ok"},
		{200, hours(90), "warning", "ok"}, {104, hours(80), "low", "low"},
	}
	for _, c := range cases {
		if got := classifyStorage(c.free, 100, c.left, 72, c.previous); got != c.want {
			t.Errorf("free=%d previous=%q: %s, want %s", c.free, c.previous, got, c.want)
		}
	}
}

func TestStorageProjectionAndAlerts(t *testing.T) {
	f := newRetentionFixture(t)
	free := uint64(100 << 30)
	f.s.statfs = func(string) (uint64, uint64, error) { return free, 1000 << 30, nil }
	f.s.MinFree = MinFree{Bytes: 10 << 30}
	// 2 GiB written over the last 12 hours: 4 GiB per day.
	for i := 0; i < 12; i++ {
		created := f.now.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339Nano)
		if _, err := f.s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
			VALUES (1,'s','/x',?,?,3600,?,'completed',?)`, created, created, int64(2<<30)/12, created); err != nil {
			t.Fatal(err)
		}
	}
	// A 40-day-old run indexed just now by recovery is not new audio.
	old := f.now.Add(-40 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := f.s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		VALUES (1,'o','/o',?,?,300,?,'completed',?)`, old, old, int64(50<<30), f.now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	status := f.s.StorageStatus(context.Background())
	if status.State != "ok" || status.HoursLeft == nil || *status.HoursLeft < 530 || *status.HoursLeft > 550 ||
		status.BytesPerDay < 4<<30-1<<20 || status.BytesPerDay > 4<<30+1<<20 {
		t.Fatalf("status=%+v hours=%v", status, status.HoursLeft)
	}
	notifier := &recordedNotifier{}
	f.s.checkStorage(context.Background(), notifier)
	free = 20 << 30 // 10 GiB above the minimum: 60 hours left.
	f.s.checkStorage(context.Background(), notifier)
	f.s.checkStorage(context.Background(), notifier)
	free = 9 << 30
	f.s.checkStorage(context.Background(), notifier)
	free = 100 << 30
	f.s.checkStorage(context.Background(), notifier)
	if len(notifier.messages) != 3 || !strings.HasPrefix(notifier.messages[0], "Storage warning") ||
		!strings.HasPrefix(notifier.messages[1], "Low storage") || !strings.HasPrefix(notifier.messages[2], "Storage OK") {
		t.Fatalf("messages=%q", notifier.messages)
	}
	for _, message := range notifier.messages {
		if strings.Contains(message, "http") || strings.Contains(message, f.root) {
			t.Fatalf("alert exposes a URL or path: %q", message)
		}
	}
	f.s.statfs = func(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs") }
	f.s.checkStorage(context.Background(), notifier)
	if len(notifier.messages) != 3 || f.s.StorageStatus(context.Background()).State != "unknown" {
		t.Fatal("unknown storage state alerted")
	}
}

// The preview looks at every expired recording inside the request, and the
// hourly pass repeats it. The recordings folder and the run folders are
// resolved once per station, not again for every file.
func TestRetentionPreviewResolvesFoldersOnce(t *testing.T) {
	f := newRetentionFixture(t)
	const files, limit = 1000, 60
	tx, err := f.s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range files {
		path := filepath.Join(f.dir, fmt.Sprintf("segment-%09d.mp3", i))
		if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
			t.Fatal(err)
		}
		start := f.now.AddDate(0, 0, -90).Add(time.Duration(i) * 5 * time.Minute)
		if _, err := tx.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(1,?,?,?,?,300,5,'mp3','completed','x')`, filepath.Base(path), path, start.Format(time.RFC3339), start.Add(5*time.Minute).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	perFile := testing.AllocsPerRun(3, func() {
		plan, err := f.s.RetentionPlan(context.Background())
		if err != nil || len(plan) != 1 || plan[0].AwaitingCopy != files {
			t.Fatalf("plan %+v: %v", plan, err)
		}
	}) / files
	if perFile > limit {
		t.Fatalf("the preview costs %.0f allocations for each expired recording, want at most %d", perFile, limit)
	}
}

// Paths resolved through the remembered folders are those archive.SafePath
// returns, also for missing files, links and folders outside the archive.
func TestScanPathMatchesSafePath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, outside := filepath.Join(base, "real"), filepath.Join(base, "outside")
	run := filepath.Join(real, "radio", "run-1")
	for _, dir := range []string{run, filepath.Join(real, "radio", "run-2"), filepath.Join(run, "folder"), outside} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(run, "a.mp3"), filepath.Join(run, "b.mp3"), filepath.Join(real, "radio", "run-2", "a.mp3"),
		filepath.Join(outside, "a.mp3")} {
		if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(base, "recordings")
	for link, target := range map[string]string{
		root:                                real,
		filepath.Join(run, "link.mp3"):      filepath.Join(real, "radio", "run-2", "a.mp3"),
		filepath.Join(run, "out.mp3"):       filepath.Join(outside, "a.mp3"),
		filepath.Join(real, "radio", "in"):  run,
		filepath.Join(real, "radio", "out"): outside,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{Recordings: root}
	folders := map[string]string{}
	for _, name := range []string{"run-1/link.mp3", "run-1/a.mp3", "run-1/b.mp3", "run-1/none.mp3", "run-1/out.mp3", "run-1/folder", "run-1/..", "run-1/",
		"in/a.mp3", "in/none.mp3", "out/a.mp3", "out/none.mp3", "none/a.mp3", "none/b.mp3"} {
		for _, form := range []string{root, real} {
			stored := form + "/radio/" + name
			want, wantErr := archive.SafePath(root, stored)
			got, err := s.scanPath(folders, stored)
			if got != want || (err == nil) != (wantErr == nil) || errors.Is(err, fs.ErrNotExist) != errors.Is(wantErr, fs.ErrNotExist) {
				t.Errorf("%s: %q %v, want %q %v", stored, got, err, want, wantErr)
			}
		}
	}
}

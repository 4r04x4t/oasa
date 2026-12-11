package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

type blockingOffloadStore struct {
	destination.Store
	started chan struct{}
	resume  chan struct{}
}

type blockingOffloadDeleteStore struct {
	destination.Store
	started chan struct{}
	resume  chan struct{}
}

func (s *blockingOffloadDeleteStore) Delete(ctx context.Context, key string) error {
	close(s.started)
	select {
	case <-s.resume:
		return s.Store.Delete(ctx, key)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *blockingOffloadStore) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	close(s.started)
	select {
	case <-s.resume:
		return s.Store.Get(ctx, key, w)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// offloadServer is destServer with offload to dest configured from the
// start, so segments added afterwards are candidates.
func offloadServer(t *testing.T, dest string) *destFixture {
	t.Helper()
	f := destServer(t)
	f.s.Offload = &OffloadConfig{Store: f.s.Destinations[dest], Destination: dest, LocalKeep: time.Hour, CacheBytes: 1 << 30}
	if err := f.s.enqueueOffloads(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	return f
}

// addSegment indexes a finalized (or salvaged) segment file of data that
// starts at start and lasts 5 minutes.
func addOffloadSegment(t *testing.T, s *Server, start time.Time, data []byte, salvaged bool) (int64, string) {
	t.Helper()
	dir := filepath.Join(s.Recordings, "radio", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("segment-%d.mp3", start.Unix())
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	end := start.Add(5 * time.Minute)
	result, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(1,?,?,?,?,300,?,'mp3','completed','x')`, name, path, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), len(data))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	info, _ := os.Stat(path)
	if salvaged {
		_, err = s.DB.Exec(`INSERT INTO go_salvaged_segments(segment_id,reason,created_at) VALUES(?,'test','x')`, id)
	} else {
		_, err = s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`, id, info.Size(), info.ModTime().UnixNano())
	}
	if err != nil {
		t.Fatal(err)
	}
	return id, path
}

func offloadRowState(t *testing.T, db *sql.DB, id int64) (status, local, key, message string) {
	t.Helper()
	if err := db.QueryRow(`SELECT status,local_state,object_key,error FROM go_segment_offloads WHERE segment_id=?`, id).
		Scan(&status, &local, &key, &message); err != nil {
		t.Fatal(err)
	}
	return
}

func passOffload(t *testing.T, s *Server) {
	t.Helper()
	if err := s.OffloadPass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOffloadKeys(t *testing.T) {
	start := time.Date(2026, 3, 1, 23, 59, 59, 5_000_000, time.FixedZone("x", 3600))
	sha := strings.Repeat("ab", 32)
	key := offloadKey("radio", start, 300500*time.Millisecond, true, sha, ".MP3")
	if key != "segments/radio/2026/03/01/20260301T225959.005000000Z_300500_s_"+sha+".mp3" {
		t.Fatal(key)
	}
	info, ok := parseOffloadKey(key)
	if !ok || !info.Start.Equal(start) || info.Duration != 300500*time.Millisecond || !info.Salvaged || info.SHA256 != sha || info.Ext != ".mp3" {
		t.Fatalf("%v %+v", ok, info)
	}
	for _, bad := range []string{"segments/radio/2026/03/02/20260301T225959.005000000Z_300500_s_" + sha + ".mp3",
		"segments/radio/2026/03/01/20260301T225959Z_300500_s_" + sha + ".mp3", "backups/x", "segments/../x"} {
		if _, ok := parseOffloadKey(bad); ok {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestOffloadUploadsAndVerifies(t *testing.T) {
	for _, dest := range []string{"s3", "ftp"} {
		f := offloadServer(t, dest)
		start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		data := bytes.Repeat([]byte("audio "), 1000)
		id, _ := addOffloadSegment(t, f.s, start, data, false)
		salvagedID, _ := addOffloadSegment(t, f.s, start.Add(5*time.Minute), []byte("salvaged audio"), true)
		passOffload(t, f.s)
		sum := sha256.Sum256(data)
		status, local, key, message := offloadRowState(t, f.s.DB, id)
		want := "segments/radio/2026/03/01/20260301T100000.000000000Z_300000_f_" + hex.EncodeToString(sum[:]) + ".mp3"
		if status != "verified" || local != "present" || key != want {
			t.Fatalf("%s: %s %s %s %s", dest, status, local, key, message)
		}
		if status, _, key, _ := offloadRowState(t, f.s.DB, salvagedID); status != "verified" || !strings.Contains(key, "_s_") {
			t.Fatalf("%s: salvaged %s %s", dest, status, key)
		}
		switch dest {
		case "s3":
			if !bytes.Equal(f.s3.Objects()["oasa/"+want], data) {
				t.Fatal("s3 object differs")
			}
		case "ftp":
			if !bytes.Equal(f.ftp.Files()["/oasa/"+want], data) && !bytes.Equal(f.ftp.Files()["oasa/"+want], data) {
				t.Fatalf("ftp file missing: %v", mapKeys(f.ftp.Files()))
			}
			retr := 0
			for _, c := range f.ftp.Commands() {
				if strings.HasPrefix(c, "RETR") {
					retr++
				}
			}
			if retr < 2 {
				t.Fatalf("FTP verification did not read the copies back: %d RETR", retr)
			}
		}
	}
}

func mapKeys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestOffloadOnlyNewSegmentsUnlessBackfill(t *testing.T) {
	f := destServer(t)
	old, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), []byte("old audio"), false)
	f.s.Offload = &OffloadConfig{Store: f.s.Destinations["s3"], Destination: "s3", LocalKeep: time.Hour}
	passOffload(t, f.s)
	newID, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("new audio"), false)
	passOffload(t, f.s)
	var n int
	f.s.DB.QueryRow(`SELECT count(*) FROM go_segment_offloads WHERE segment_id=?`, old).Scan(&n)
	if n != 0 {
		t.Fatal("an older segment was offloaded without backfill")
	}
	if status, _, _, _ := offloadRowState(t, f.s.DB, newID); status != "verified" {
		t.Fatal(status)
	}
	f.s.Offload.Backfill = true
	passOffload(t, f.s)
	if status, _, _, _ := offloadRowState(t, f.s.DB, old); status != "verified" {
		t.Fatalf("backfill: %s", status)
	}
}

func TestOffloadRetriesAndLocalChanges(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio data"), false)
	f.s3.FailNext("PUT", http.StatusForbidden, "AccessDenied")
	if err := f.s.OffloadPass(context.Background()); err == nil {
		t.Fatal("the failed upload was not reported")
	}
	var attempts int
	var next string
	if err := f.s.DB.QueryRow(`SELECT attempts,next_attempt_at FROM go_segment_offloads WHERE segment_id=?`, id).Scan(&attempts, &next); err != nil {
		t.Fatal(err)
	}
	if status, _, _, message := offloadRowState(t, f.s.DB, id); status != "pending" || attempts != 1 || next <= stamp(*f.now) || message == "" {
		t.Fatalf("after a failure: %s %d %s %s", status, attempts, next, message)
	}
	// The retry is due later; meanwhile the file changes.
	*f.now = f.now.Add(3 * time.Minute)
	later := time.Now().Add(time.Hour)
	os.Chtimes(path, later, later)
	passOffload(t, f.s)
	if status, _, _, message := offloadRowState(t, f.s.DB, id); status != "failed" || message != msgLocalChanged {
		t.Fatalf("changed file: %s %s", status, message)
	}
	if v := f.s.cachedOffloadStatus(); v.State != "backlog" || v.Failed != 1 {
		t.Fatalf("status %+v", v)
	}
}

func TestOffloadLocalRemovalRules(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	base := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)
	plain, plainPath := addOffloadSegment(t, f.s, base, []byte("plain"), false)
	exported, exportedPath := addOffloadSegment(t, f.s, base.Add(5*time.Minute), []byte("exported"), false)
	pinned, pinnedPath := addOffloadSegment(t, f.s, base.Add(10*time.Minute), []byte("pinned"), false)
	if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at)
		VALUES('go-pending',1,?,?,'pending','x')`, base.Add(6*time.Minute).Format(time.RFC3339), base.Add(7*time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	*f.now = base.Add(30 * time.Minute)
	passOffload(t, f.s)
	for _, path := range []string{plainPath, exportedPath, pinnedPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal("removed before the keep period")
		}
	}
	release := f.s.pin([]int64{pinned})
	*f.now = base.Add(2 * time.Hour)
	passOffload(t, f.s)
	if _, err := os.Stat(plainPath); err == nil {
		t.Fatal("the plain segment was not removed")
	}
	if _, local, _, _ := offloadRowState(t, f.s.DB, plain); local != "removed" {
		t.Fatal(local)
	}
	for id, path := range map[int64]string{exported: exportedPath, pinned: pinnedPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("segment %d was removed although it is needed", id)
		}
	}
	release()
	passOffload(t, f.s)
	if _, err := os.Stat(pinnedPath); err == nil {
		t.Fatal("the unpinned segment was not removed")
	}
	if _, err := os.Stat(exportedPath); err != nil {
		t.Fatal("the exported range lost its segment")
	}
}

func TestOffloadFinishesInterruptedRemoval(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing' WHERE segment_id=?`, id)
	if err := f.s.finishOffloadRemovals(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("file left behind")
	}
	if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "removed" {
		t.Fatal(local)
	}
}

// A removal interrupted before the remote check checks the remote copy at
// startup: when it vanished meanwhile, the local file is the only copy and
// stays.
func TestOffloadInterruptedRemovalChecksTheRemoteCopy(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	var key string
	f.s.DB.QueryRow(`SELECT object_key FROM go_segment_offloads WHERE segment_id=?`, id).Scan(&key)
	if err := f.s.Destinations["s3"].Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing' WHERE segment_id=?`, id)
	if err := f.s.finishOffloadRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("the only copy was removed")
	}
	if status, local, _, _ := offloadRowState(t, f.s.DB, id); local != "present" || status != "pending" {
		t.Fatal(status, local)
	}
}

func TestOffloadRemovalKeepsLocalWhenRemoteDeletionExists(t *testing.T) {
	for _, state := range []string{"pending", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			_, _, key, _ := offloadRowState(t, f.s.DB, id)
			if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
				(destination,object_key,station_id,reason,state,created_at,updated_at)
				VALUES ('s3',?,1,'retention',?,'x','x')`, key, state); err != nil {
				t.Fatal(err)
			}
			if err := f.s.removeLocal(ctx, id); err == nil {
				t.Fatal("conflicting remote deletion was not reported")
			}
			if !exists(path) {
				t.Fatal("local copy was removed despite a remote deletion")
			}
			if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "present" {
				t.Fatalf("local state %q", local)
			}
		})
	}
}

func TestOffloadRemovalAllowsPreviouslyDeletedAndReuploadedObject(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','deleted','x','x')`, key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.removeLocal(context.Background(), id); err != nil || exists(path) {
		t.Fatalf("previous deletion prevented verified removal: exists=%t err=%v", exists(path), err)
	}
}

func TestOffloadRemovalRechecksRemoteDeletionAfterReadback(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	result := make(chan error, 1)
	go func() { result <- f.s.removeLocal(ctx, id) }()
	<-blocked.started
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','deleted','x','x')`, key); err != nil {
		close(blocked.resume)
		<-result
		t.Fatal(err)
	}
	close(blocked.resume)
	if err := <-result; err == nil {
		t.Fatal("concurrent remote deletion was not reported")
	}
	if !exists(path) {
		t.Fatal("local copy was removed despite a concurrent remote deletion")
	}
}

func TestOffloadRemoteDeletionKeepsReferencedObject(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if err := f.s.removeLocal(ctx, id); err != nil || exists(path) {
		t.Fatalf("local removal: exists=%t err=%v", exists(path), err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','pending','x','x')`, key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.deleteRemoteTombstones(ctx); err == nil {
		t.Fatal("referenced remote deletion was not reported")
	}
	if _, ok := f.s3.Objects()["oasa/"+key]; !ok {
		t.Fatal("deleted the only copy of an indexed segment")
	}
}

func TestOffloadReindexRejectsPendingRemoteDeletion(t *testing.T) {
	for _, state := range []string{"pending", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			_, _, key, _ := offloadRowState(t, f.s.DB, id)
			if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
				(destination,object_key,station_id,reason,state,created_at,updated_at)
				VALUES ('s3',?,1,'retention',?,'x','x')`, key, state); err != nil {
				t.Fatal(err)
			}
			n, err := f.s.reindexDay(ctx, 1, "radio", f.s.Recordings, []destination.Object{{Key: key, Size: 5}})
			if err == nil || n != 0 {
				t.Fatalf("reindexed conflicting object: count=%d err=%v", n, err)
			}
			if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE object_key=?`, key); n != 0 {
				t.Fatalf("created %d remote-only rows from an object scheduled for deletion", n)
			}
		})
	}
}

func TestOffloadReindexVerifiesObjectContents(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	f.s3.Put("oasa/"+key, []byte("other"), "")
	if n, err := f.s.reindexDay(ctx, 1, "radio", f.s.Recordings, []destination.Object{{Key: key, Size: 5}}); err == nil || n != 0 {
		t.Fatalf("reindexed corrupt object: count=%d err=%v", n, err)
	}
	f.s3.Put("oasa/"+key, []byte("audio"), "")
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','deleted','x','x')`, key); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.reindexDay(ctx, 1, "radio", f.s.Recordings, []destination.Object{{Key: key, Size: 5}}); err != nil || n != 1 {
		t.Fatalf("could not reindex verified reuploaded object: count=%d err=%v", n, err)
	}
}

func TestOffloadReindexContinuesAfterCorruptDay(t *testing.T) {
	f := offloadServer(t, "s3")
	data := []byte("audio")
	sha := sha256.Sum256(data)
	digest := hex.EncodeToString(sha[:])
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	bad := offloadKey("radio", day.Add(time.Hour), 5*time.Minute, false, digest, ".mp3")
	good := offloadKey("radio", day.Add(25*time.Hour), 5*time.Minute, false, digest, ".mp3")
	f.s3.Put("oasa/"+bad, []byte("other"), "")
	f.s3.Put("oasa/"+good, data, "")
	n, err := f.s.ReindexOffloaded(context.Background(), day)
	if err == nil || n != 1 || count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE object_key=?`, good) != 1 {
		t.Fatalf("reindex=%d err=%v", n, err)
	}
}

func TestOffloadReindexRechecksRemoteDeletionAfterReadback(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	result := make(chan error, 1)
	go func() {
		_, err := f.s.reindexDay(ctx, 1, "radio", f.s.Recordings, []destination.Object{{Key: key, Size: 5}})
		result <- err
	}()
	<-blocked.started
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','deleted','x','x')`, key); err != nil {
		close(blocked.resume)
		<-result
		t.Fatal(err)
	}
	close(blocked.resume)
	if err := <-result; err == nil {
		t.Fatal("concurrent remote deletion was not reported")
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE object_key=?`, key); n != 0 {
		t.Fatalf("created %d remote-only rows from stale readback", n)
	}
}

func TestOffloadReindexWaitsForInFlightRemoteDeletion(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
		(destination,object_key,station_id,reason,state,created_at,updated_at)
		VALUES ('s3',?,1,'retention','pending','x','x')`, key); err != nil {
		t.Fatal(err)
	}
	blocked := &blockingOffloadDeleteStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	result := make(chan error, 1)
	go func() { result <- f.s.deleteRemoteTombstones(ctx) }()
	select {
	case <-blocked.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	n, err := f.s.reindexDay(ctx, 1, "radio", f.s.Recordings, []destination.Object{{Key: key, Size: 5}})
	close(blocked.resume)
	deleteErr := <-result
	if err == nil || n != 0 || deleteErr != nil {
		t.Fatalf("reindex=%d err=%v deletion=%v", n, err, deleteErr)
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE object_key=?`, key); n != 0 {
		t.Fatalf("created %d remote-only rows during deletion", n)
	}
}

func TestOffloadRemovalPreservesChangedCopies(t *testing.T) {
	for _, changed := range []string{"local", "remote"} {
		t.Run(changed, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			_, _, key, _ := offloadRowState(t, f.s.DB, id)
			if changed == "local" {
				if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				sum := sha256.Sum256([]byte("other"))
				f.s3.Put("oasa/"+key, []byte("other"), hex.EncodeToString(sum[:]))
			}
			err := f.s.removeLocal(ctx, id)
			if changed == "local" && err == nil {
				t.Fatal("local change was not reported")
			}
			if changed == "remote" && err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("local copy was removed after %s changed: %v", changed, err)
			}
			status, local, _, _ := offloadRowState(t, f.s.DB, id)
			if local != "present" || status == "verified" {
				t.Fatalf("changed %s copy: status=%s local=%s", changed, status, local)
			}
		})
	}
}

func TestOffloadRemovalRequiresStrongVerification(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET verify_grade='size' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := f.s.removeLocal(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("weakly verified local copy was removed: %v", err)
	}
}

func TestOffloadRemovalRecoversAfterFileUnlinked(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finishOffloadRemovals(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, local, _, _ := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" {
		t.Fatalf("status=%s local=%s", status, local)
	}
}

func TestOffloadRemovalReportsBothCopiesMissing(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Destinations["s3"].Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finishOffloadRemovals(ctx); err == nil {
		t.Fatal("missing copies were not reported")
	}
	if status, _, _, _ := offloadRowState(t, f.s.DB, id); status != "failed" {
		t.Fatalf("status=%s, want failed", status)
	}
}

func TestOffloadRemovalRechecksConcurrentChanges(t *testing.T) {
	for _, change := range []string{"deleted", "failed", "replaced", "export", "pin", "pin-hydrated"} {
		t.Run(change, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			passOffload(t, f.s)
			if change == "pin-hydrated" {
				if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='hydrated' WHERE segment_id=?`, id); err != nil {
					t.Fatal(err)
				}
			}
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			done := make(chan error, 1)
			go func() { done <- f.s.removeLocal(ctx, id) }()
			select {
			case <-blocked.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch change {
			case "deleted":
				_, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id)
				if err != nil {
					t.Fatal(err)
				}
			case "failed":
				if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET status='failed' WHERE segment_id=?`, id); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET object_key='segments/replaced' WHERE segment_id=?`, id); err != nil {
					t.Fatal(err)
				}
			case "export":
				if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at)
					VALUES ('go-new',1,?,?,'pending','x')`, stamp(start), stamp(start.Add(5*time.Minute))); err != nil {
					t.Fatal(err)
				}
			case "pin", "pin-hydrated":
				release := f.s.pin([]int64{id})
				defer release()
			}
			close(blocked.resume)
			err := <-done
			protected := change == "export" || change == "pin" || change == "pin-hydrated"
			if protected && err != nil {
				t.Fatal(err)
			}
			if !protected && err == nil {
				t.Fatal("concurrent offload change was not reported")
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("local audio removed after concurrent %s: %v", change, err)
			}
			if protected {
				want := "present"
				if change == "pin-hydrated" {
					want = "hydrated"
				}
				if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != want {
					t.Fatalf("local state after %s: %s", change, local)
				}
			}
		})
	}
}

func TestOffloadCacheEvictsPastNewlyProtectedCopy(t *testing.T) {
	f := offloadServer(t, "s3")
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	first, firstPath := addOffloadSegment(t, f.s, base, bytes.Repeat([]byte("a"), 500), false)
	second, secondPath := addOffloadSegment(t, f.s, base.Add(5*time.Minute), bytes.Repeat([]byte("b"), 500), false)
	passOffload(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='hydrated',local_changed_at=? WHERE segment_id IN (?,?)`,
		stamp(*f.now), first, second); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at)
		VALUES ('go-new',1,?,?,'pending','x')`, stamp(base), stamp(base.Add(5*time.Minute))); err != nil {
		t.Fatal(err)
	}
	f.s.Offload.CacheBytes = 500
	if err := f.s.evictHydrated(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(firstPath) || exists(secondPath) {
		t.Fatal("cache did not preserve the protected copy and evict the other")
	}
}

func TestOffloadHydratesAndEvicts(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	data := bytes.Repeat([]byte("x"), 4000)
	id, path := addOffloadSegment(t, f.s, start, data, false)
	other, otherPath := addOffloadSegment(t, f.s, start.Add(5*time.Minute), bytes.Repeat([]byte("y"), 4000), false)
	var mtime int64
	f.s.DB.QueryRow(`SELECT mtime_ns FROM go_finalized_segments WHERE segment_id=?`, id).Scan(&mtime)
	passOffload(t, f.s)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("not removed")
	}
	release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}, {ID: other, Path: otherPath}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	info, _ := os.Stat(path)
	if err != nil || !bytes.Equal(got, data) || info.ModTime().UnixNano() != mtime {
		t.Fatalf("hydrated copy: %v mtime %v", err, info.ModTime())
	}
	if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "hydrated" {
		t.Fatal(local)
	}
	// Pinned copies stay; released ones go after an hour.
	*f.now = f.now.Add(2 * time.Hour)
	passOffload(t, f.s)
	if _, err := os.Stat(path); err != nil {
		t.Fatal("a pinned copy was evicted")
	}
	release()
	passOffload(t, f.s)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("an old copy was not evicted")
	}
	// Over the size limit the oldest copy goes first.
	release, err = f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
	if err != nil {
		t.Fatal(err)
	}
	release()
	*f.now = f.now.Add(time.Minute)
	release, _ = f.s.materialize(context.Background(), []archive.Segment{{ID: other, Path: otherPath}})
	release()
	f.s.Offload.CacheBytes = 5000
	passOffload(t, f.s)
	_, errFirst := os.Stat(path)
	_, errSecond := os.Stat(otherPath)
	if errFirst == nil || errSecond != nil {
		t.Fatalf("size eviction: first %v second %v", errFirst, errSecond)
	}
}

func TestOffloadRetentionTombstones(t *testing.T) {
	for _, deleteRemote := range []bool{false, true} {
		f := offloadServer(t, "s3")
		f.s.Offload.DeleteLocal, f.s.Offload.DeleteRemote = true, deleteRemote
		f.s.RetentionDelete = true
		f.s.DB.Exec(`UPDATE stations SET retention_days=1 WHERE id=1`)
		f.s.DB.Exec(`INSERT INTO go_retention_policies(station_id,enabled_at) VALUES(1,'x')`)
		id, _ := addOffloadSegment(t, f.s, f.now.Add(-72*time.Hour), []byte("old audio"), false)
		passOffload(t, f.s)
		_, local, key, _ := offloadRowState(t, f.s.DB, id)
		if local != "removed" {
			t.Fatal(local)
		}
		pass, err := f.s.RetentionPass(context.Background())
		if err != nil || pass.Deleted != 1 {
			t.Fatalf("retention: %+v %v", pass, err)
		}
		var state, reason string
		if err := f.s.DB.QueryRow(`SELECT state,reason FROM go_offload_remote_deletions WHERE object_key=?`, key).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		_, stored := f.s3.Objects()["oasa/"+key]
		if !deleteRemote {
			if state != "kept" || reason != "retention" || !stored {
				t.Fatalf("kept: %s %s %v", state, reason, stored)
			}
			continue
		}
		passOffload(t, f.s)
		f.s.DB.QueryRow(`SELECT state FROM go_offload_remote_deletions WHERE object_key=?`, key).Scan(&state)
		if _, stored := f.s3.Objects()["oasa/"+key]; state != "deleted" || stored {
			t.Fatalf("deleted: %s %v", state, stored)
		}
	}
}

func TestDailyDeletionTombstonesRemoteCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.RetentionDelete = true
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("day audio"), false)
	passOffload(t, f.s)
	c := retentionCandidate{id: id, stored: path, path: path, start: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
		end: time.Date(2026, 3, 1, 10, 5, 0, 0, time.UTC), size: 9}
	if n, _, err := f.s.deleteBatch(context.Background(), 1, []retentionCandidate{c}, "daily", ""); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	var reason, state string
	if err := f.s.DB.QueryRow(`SELECT reason,state FROM go_offload_remote_deletions`).Scan(&reason, &state); err != nil || reason != "daily" || state != "kept" {
		t.Fatalf("%s %s %v", reason, state, err)
	}
	var logged string
	f.s.DB.QueryRow(`SELECT reason FROM go_retention_deletions`).Scan(&logged)
	if logged != "daily" {
		t.Fatal(logged)
	}
}

func TestReindexOffloaded(t *testing.T) {
	f := offloadServer(t, "s3")
	digest := sha256.Sum256([]byte("remote audio"))
	sha := hex.EncodeToString(digest[:])
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	good := offloadKey("radio", day.Add(10*time.Hour), 5*time.Minute, false, sha, ".mp3")
	tailDigest := sha256.Sum256([]byte("remote tail"))
	tailSHA := hex.EncodeToString(tailDigest[:])
	salvaged := offloadKey("radio", day.Add(11*time.Hour), 90*time.Second, true, tailSHA, ".opus")
	f.s3.Put("oasa/"+good, []byte("remote audio"), sha)
	f.s3.Put("oasa/"+salvaged, []byte("remote tail"), tailSHA)
	f.s3.Put("oasa/segments/radio/2026/03/01/garbage.mp3", []byte("x"), "")
	f.s3.Put("oasa/segments/other/2026/03/01/"+filepath.Base(good), []byte("x"), "")
	n, err := f.s.ReindexOffloaded(context.Background(), day)
	if err != nil || n != 2 {
		t.Fatalf("reindex: %d %v", n, err)
	}
	var path, start string
	var finalized, salvagedRows int
	f.s.DB.QueryRow(`SELECT filepath,start_time FROM segments WHERE filename=?`, filepath.Base(good)).Scan(&path, &start)
	f.s.DB.QueryRow(`SELECT count(*) FROM go_finalized_segments`).Scan(&finalized)
	f.s.DB.QueryRow(`SELECT count(*) FROM go_salvaged_segments`).Scan(&salvagedRows)
	if !strings.HasPrefix(path, filepath.Join(f.s.Recordings, "radio", "offloaded", "2026", "03", "01")) || start != "2026-03-01T10:00:00Z" ||
		finalized != 1 || salvagedRows != 1 {
		t.Fatalf("rows: %s %s %d %d", path, start, finalized, salvagedRows)
	}
	if n, err := f.s.ReindexOffloaded(context.Background(), day); err != nil || n != 0 {
		t.Fatalf("second reindex: %d %v", n, err)
	}
	// The re-indexed segment plays from the destination.
	var id int64
	f.s.DB.QueryRow(`SELECT id FROM segments WHERE filename=?`, filepath.Base(good)).Scan(&id)
	code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "")
	if code != http.StatusOK || body != "remote audio" {
		t.Fatalf("play: %d %q", code, body)
	}
}

func rawGet(t *testing.T, s *Server, path, rangeHeader string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
	if rangeHeader != "" {
		r.Header.Set("Range", rangeHeader)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	body, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(body)
}

func TestRemoteSegmentPlaybackAndTimeline(t *testing.T) {
	f := offloadServer(t, "ftp")
	f.s.Offload.DeleteLocal = true
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	data := bytes.Repeat([]byte("0123456789"), 500)
	id, path := addOffloadSegment(t, f.s, start, data, false)
	addOffloadSegment(t, f.s, start.Add(5*time.Minute), []byte("kept local"), false)
	f.s.Offload.LocalKeep = 0
	*f.now = start.Add(6 * time.Minute)
	passOffload(t, f.s)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("not removed")
	}
	code, out := f.call(t, "viewer", http.MethodGet, "/api/timeshift/timeline?station_id=1&date=2026-03-01", "")
	if code != http.StatusOK || fmt.Sprint(out["remote_segments"]) != "1" {
		t.Fatalf("timeline: %d %v", code, out["remote_segments"])
	}
	segs := out["segments"].([]any)
	if segs[0].(map[string]any)["stored"] != "remote" || segs[0].(map[string]any)["offload"] != "verified" {
		t.Fatalf("segment: %v", segs[0])
	}
	code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "")
	if code != http.StatusOK || body != string(data) {
		t.Fatalf("play: %d", code)
	}
	code, body = rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "bytes=10-19")
	if code != http.StatusPartialContent || body != "0123456789" {
		t.Fatalf("range: %d %q", code, body)
	}
	code, out = f.call(t, "viewer", http.MethodGet, "/api/timeshift/timeline?station_id=1&date=2026-03-01", "")
	if segs := out["segments"].([]any); segs[0].(map[string]any)["stored"] != "cached" {
		t.Fatalf("after playback: %v", segs[0])
	}
	// A broken remote copy gives 404, never a redirect.
	f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removed',sha256=? WHERE segment_id=?`, strings.Repeat("0", 64), id)
	os.Remove(path)
	if code, _ := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), ""); code != http.StatusNotFound {
		t.Fatalf("bad copy: %d", code)
	}
}

func TestRecordingRateNetOfOffload(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	f.s.Offload.LocalKeep = 0
	for i := 0; i < 4; i++ {
		addOffloadSegment(t, f.s, f.now.Add(-time.Duration(4-i)*10*time.Minute), bytes.Repeat([]byte("z"), 10000), false)
	}
	before, err := f.s.recordingRate(context.Background(), *f.now)
	if err != nil || before <= 0 {
		t.Fatalf("rate %v %v", before, err)
	}
	passOffload(t, f.s)
	after, err := f.s.recordingRate(context.Background(), *f.now)
	if err != nil || after != 0 {
		t.Fatalf("net rate %v %v (before %v)", after, err, before)
	}
}

// A download waiting for a removal in progress gives up when its request
// ends, instead of waiting for the removal's remote check.
func TestOffloadHydrateWaitHonoursContext(t *testing.T) {
	f := offloadServer(t, "s3")
	id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing' WHERE segment_id=?`, id)
	m := f.s.offloadMem()
	if err := m.lockRemoving(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.unlockRemoving()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.s.hydrate(ctx, id) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hydrate: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hydrate ignored its context")
	}
}

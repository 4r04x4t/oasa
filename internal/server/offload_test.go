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
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/usage"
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

type unavailableOffloadStore struct{ destination.Store }

func (s *unavailableOffloadStore) Get(context.Context, string, io.Writer) (int64, error) {
	return 0, errors.New("synthetic destination outage")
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

// putHookStore calls hook once, during the first upload.
type putHookStore struct {
	destination.Store
	hook func()
}

func (s *putHookStore) Put(ctx context.Context, key, path string, want destination.Fingerprint,
	onPart func(destination.MultipartState) error) (destination.Receipt, error) {
	receipt, err := s.Store.Put(ctx, key, path, want, onPart)
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return receipt, err
}

// Segments that wait for their upload while the station gets a new
// identifier are uploaded from their new folder.
func TestOffloadBatchSurvivesStationRename(t *testing.T) {
	f := offloadServer(t, "s3")
	s := f.s
	var ids []int64
	for i := range 4 {
		id, _ := addOffloadSegment(t, s, time.Date(2026, 3, 2, 1, 5*i, 0, 0, time.UTC), []byte(strings.Repeat("a", 1000+i)), false)
		ids = append(ids, id)
	}
	var op string
	s.Offload.Store = &putHookStore{s.Offload.Store, func() {
		code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
		if code != http.StatusAccepted {
			t.Errorf("rename: %d %v", code, out)
			return
		}
		op = out["op_id"].(string)
		if err := s.managementPass(context.Background()); err != nil {
			t.Error(err)
		}
	}}
	passOffload(t, s)
	drainOps(t, s)
	if status, phase, message := opState(t, s, op); status != "completed" {
		t.Fatalf("rename: %s/%s %q", status, phase, message)
	}
	passOffload(t, s)
	for _, id := range ids {
		var path string
		if err := s.DB.QueryRow(`SELECT filepath FROM segments WHERE id=?`, id).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(path, "/radio-one/") || !exists(path) {
			t.Fatalf("segment %d is not at %s", id, path)
		}
		if status, _, _, message := offloadRowState(t, s.DB, id); status != "verified" {
			t.Errorf("segment %d is %s (%q) although its audio is unchanged", id, status, message)
		}
	}
}

// The same holds for segments that are only being queued: neither a finished
// rename nor one in progress makes them failed.
func TestOffloadQueueingSurvivesStationRename(t *testing.T) {
	for name, meanwhile := range map[string]string{
		"finished":    `UPDATE segments SET filepath=replace(filepath,'/run-1/','/run-2/') WHERE id=2`,
		"in progress": `INSERT INTO go_station_maintenance(station_id,op_id,since) VALUES(1,'op','x')`,
	} {
		t.Run(name, func(t *testing.T) {
			f := offloadServer(t, "s3")
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			first, _ := addOffloadSegment(t, f.s, start, []byte("first"), false)
			second, path := addOffloadSegment(t, f.s, start.Add(5*time.Minute), []byte("second"), false)
			if first != 1 || second != 2 {
				t.Fatalf("fixture: segments %d and %d", first, second)
			}
			// The second file moves after both paths were read.
			moved := strings.Replace(path, "/run-1/", "/run-2/", 1)
			if err := os.MkdirAll(filepath.Dir(moved), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB.Exec(`CREATE TRIGGER meanwhile AFTER INSERT ON go_segment_offloads WHEN NEW.segment_id=1 BEGIN ` + meanwhile + `; END`); err != nil {
				t.Fatal(err)
			}
			passOffload(t, f.s)
			if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE status='failed'`); n != 0 {
				t.Fatal("the moved segment is failed")
			}
			for _, statement := range []string{`DELETE FROM go_station_maintenance`,
				`UPDATE segments SET filepath=replace(filepath,'/run-1/','/run-2/') WHERE id=2`} {
				if _, err := f.s.DB.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			passOffload(t, f.s)
			if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE status='verified'`); n != 2 {
				t.Fatalf("%d of 2 segments are uploaded", n)
			}
		})
	}
}

// Pending rows of a destination that is no longer configured stay queued
// and say why, but do not keep new segments from the configured one.
func TestOffloadUploadsDespiteBacklogOfUnconfiguredDestination(t *testing.T) {
	f := offloadServer(t, "s3")
	base := time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)
	for i := range 20 {
		addOffloadSegment(t, f.s, base.Add(time.Duration(i)*5*time.Minute), fmt.Appendf(nil, "old %d", i), false)
	}
	if err := f.s.enqueueOffloads(context.Background(), 200); err != nil {
		t.Fatal(err)
	}
	// S3 is removed from the settings and offload goes to FTP.
	s3 := f.s.Destinations["s3"]
	f.s.Offload.Store, f.s.Offload.Destination = f.s.Destinations["ftp"], "ftp"
	delete(f.s.Destinations, "s3")
	passOffload(t, f.s)
	id, _ := addOffloadSegment(t, f.s, base.Add(2*time.Hour), []byte("new audio"), false)
	passOffload(t, f.s)
	if status, _, _, message := offloadRowState(t, f.s.DB, id); status != "verified" {
		t.Fatalf("the new segment was not uploaded to the configured destination: %s %q, FTP files %d", status, message, len(f.ftp.Files()))
	}
	const reason = "The destination s3 is not configured"
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE destination='s3' AND status='pending' AND error='`+reason+`'`); n != 20 {
		t.Fatalf("%d of 20 old rows are pending with a reason", n)
	}
	if v := f.s.cachedOffloadStatus(); v.LastError != reason {
		t.Fatalf("status %+v", v)
	}
	// They are uploaded once the old destination is back.
	f.s.Destinations["s3"] = s3
	passOffload(t, f.s)
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE destination='s3' AND status='verified' AND error=''`); n != 20 {
		t.Fatalf("%d of 20 old rows uploaded after the destination returned", n)
	}
}

func TestOffloadDeletesRemoteDespiteTombstonesOfUnconfiguredDestination(t *testing.T) {
	f := offloadServer(t, "ftp")
	f.s.Offload.DeleteRemote = true
	delete(f.s.Destinations, "s3")
	add := func(dest, key string) {
		t.Helper()
		if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions(destination,object_key,station_id,reason,state,created_at,updated_at)
			VALUES(?,?,1,'manual','pending','x','x')`, dest, key); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 50 {
		add("s3", fmt.Sprintf("segments/radio/2026/03/01/%d.mp3", i))
	}
	const key = "segments/radio/2026/03/01/new.mp3"
	add("ftp", key)
	f.ftp.PutFile("/oasa/"+key, []byte("x"))
	passOffload(t, f.s)
	if n := count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions WHERE destination='ftp' AND state='deleted'`); n != 1 {
		t.Fatal("the deletion at the configured destination was not tried")
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions WHERE destination='s3' AND state='pending'`); n != 50 {
		t.Fatalf("%d of 50 deletions at the old destination are still pending", n)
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

// addVerifiedOffloads indexes n 5-minute segments of station from first on,
// all with a verified offload and a local copy (their files do not exist).
func addVerifiedOffloads(t *testing.T, s *Server, station int64, first time.Time, n int) {
	t.Helper()
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i := range n {
		start, name := first.Add(time.Duration(i)*5*time.Minute), fmt.Sprintf("verified-%d-%d.mp3", station, i)
		result, err := tx.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(?,?,?,?,?,300,5,'mp3','completed','x')`, station, name, filepath.Join(s.Recordings, "verified", name),
			start.Format(time.RFC3339Nano), start.Add(5*time.Minute).Format(time.RFC3339Nano))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := result.LastInsertId()
		if _, err := tx.Exec(`INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,verify_grade,created_at)
			VALUES(?,'s3',?,5,?,'verified','checksum','x')`, id, "segments/verified/"+name, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// A failed archive day protects everything its station recorded from that
// day on. However many copies that is, the unprotected copies of the other
// stations are still removed.
func TestOffloadLocalRemovalPassesProtectedCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	first := time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC)
	for _, statement := range []string{
		`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(2,'Two','two','https://two.example/',5,'x')`,
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at) VALUES(2,1,0,'original','2026-02-10','x')`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(2,'2026-02-10','failed','x','x')`,
	} {
		if _, err := f.s.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	const protected = 1200
	addVerifiedOffloads(t, f.s, 2, first, protected)
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("other station"), false)
	passOffload(t, f.s)
	if status, local, _, message := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" || exists(path) {
		t.Fatalf("the unprotected copy stays behind the protected ones: %s %s %q", status, local, message)
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
		WHERE g.station_id=2 AND o.local_state='present'`); n != protected {
		t.Fatalf("%d of %d protected copies kept", n, protected)
	}
}

// One pass tries a limited number of removals. Copies whose removal fails
// every time must not use up that limit in every pass.
func TestOffloadLocalRemovalPassesFailingCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	const limit = 3
	addVerifiedOffloads(t, f.s, 1, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC), limit)
	// A held remote deletion of the same object refuses the removal.
	if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions(destination,object_key,station_id,reason,state,created_at,updated_at)
		SELECT destination,object_key,1,'retention','pending','x','x' FROM go_segment_offloads`); err != nil {
		t.Fatal(err)
	}
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("free to go"), false)
	passOffload(t, f.s)
	for range 2 {
		if err := f.s.removeLocalCopies(ctx, limit); err == nil {
			t.Fatal("the refused removals were not reported")
		}
	}
	if status, local, _, message := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" || exists(path) {
		t.Fatalf("the removable copy stays behind the failing ones: %s %s %q", status, local, message)
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE local_state='present'`); n != limit {
		t.Fatalf("%d copies kept", n)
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

func TestOffloadRemovalColumnsMigrateExistingDatabase(t *testing.T) {
	f := newRetentionFixture(t)
	id, path := f.segment(t, "segment-000000001.mp3", 40)
	if _, err := f.s.DB.Exec(`INSERT INTO go_segment_offloads
		(segment_id,destination,object_key,size_bytes,sha256,status,verify_grade,created_at)
		VALUES (?,'s3','segments/test',1000,?,'verified','checksum','x')`, id, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE old_offloads (
			segment_id INTEGER PRIMARY KEY REFERENCES segments(id) ON DELETE CASCADE,
			destination TEXT NOT NULL, object_key TEXT NOT NULL, size_bytes INTEGER NOT NULL, sha256 TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL, local_state TEXT NOT NULL DEFAULT 'present', verify_grade TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL, uploaded_at TEXT NOT NULL DEFAULT '', local_changed_at TEXT NOT NULL DEFAULT '',
			UNIQUE(destination,object_key))`,
		`INSERT INTO old_offloads SELECT segment_id,destination,object_key,size_bytes,sha256,status,local_state,verify_grade,
			attempts,next_attempt_at,error,created_at,uploaded_at,local_changed_at FROM go_segment_offloads`,
		`DROP TABLE go_segment_offloads`,
		`ALTER TABLE old_offloads RENAME TO go_segment_offloads`,
	} {
		if _, err := f.s.DB.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := f.s.DB.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		db, err := OpenDatabase(context.Background(), filepath.Dir(f.root))
		if err != nil {
			t.Fatal(err)
		}
		var origin, previous, status, sha string
		err = db.QueryRow(`SELECT removal_origin,removal_previous,status,sha256 FROM go_segment_offloads WHERE segment_id=?`, id).
			Scan(&origin, &previous, &status, &sha)
		if err != nil || origin != "" || previous != "" || status != "verified" || sha != strings.Repeat("a", 64) || !exists(path) {
			db.Close()
			t.Fatalf("migration changed existing data: origin=%q previous=%q status=%q err=%v", origin, previous, status, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOffloadInterruptedAutomaticRemovalPreservesExistingFile(t *testing.T) {
	for _, origin := range []string{"retention", "cap", "daily"} {
		t.Run(origin, func(t *testing.T) {
			f := offloadServer(t, "s3")
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',
				removal_origin=?,removal_previous='present' WHERE segment_id=?`, origin, id); err != nil {
				t.Fatal(err)
			}
			if err := f.s.finishOffloadRemovals(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !exists(path) {
				t.Fatal("recovery completed an automatic deletion without re-evaluating the policy")
			}
			var state, savedOrigin string
			if err := f.s.DB.QueryRow(`SELECT local_state,removal_origin FROM go_segment_offloads WHERE segment_id=?`, id).Scan(&state, &savedOrigin); err != nil || state != "present" || savedOrigin != "" {
				t.Fatalf("state=%q origin=%q err=%v", state, savedOrigin, err)
			}
		})
	}
}

func TestOffloadInterruptedAutomaticRemovalVerifiesMissingLocal(t *testing.T) {
	for _, origin := range []string{"retention", "daily"} {
		t.Run(origin, func(t *testing.T) {
			f := offloadServer(t, "s3")
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',
				removal_origin=?,removal_previous='present' WHERE segment_id=?`, origin, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := f.s.finishOffloadRemovals(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "removed" {
				t.Fatalf("local state %q", local)
			}
		})
	}
}

func TestOffloadInterruptedDailyRemovalReportsMissingCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	_, _, key, _ := offloadRowState(t, f.s.DB, id)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',
		removal_origin='daily',removal_previous='present' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Offload.Store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finishOffloadRemovals(ctx); err == nil {
		t.Fatal("missing copies were not reported")
	}
	status, local, _, _ := offloadRowState(t, f.s.DB, id)
	if status != "failed" || local == "removed" {
		t.Fatalf("status=%s local=%s", status, local)
	}
}

func TestMaterializeRecoversInterruptedRemovalWithoutOffload(t *testing.T) {
	for _, origin := range []string{"", "retention", "cap", "daily"} {
		for _, status := range []string{"verified", "failed"} {
			t.Run(origin+"/"+status, func(t *testing.T) {
				f := offloadServer(t, "s3")
				ctx := context.Background()
				id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
				passOffload(t, f.s)
				previous := "present"
				if origin == "" {
					previous = ""
				}
				if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',status=?,
				removal_origin=?,removal_previous=? WHERE segment_id=?`, status, origin, previous, id); err != nil {
					t.Fatal(err)
				}
				before := len(f.s3.Requests())
				f.s.Offload, f.s.Destinations = nil, nil
				release, err := f.s.materialize(ctx, []archive.Segment{{ID: id}})
				if err != nil {
					t.Fatal(err)
				}
				release()
				if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "present" || !exists(path) {
					t.Fatalf("local=%s exists=%t", local, exists(path))
				}
				if len(f.s3.Requests()) != before {
					t.Fatal("local recovery contacted the remote store")
				}
			})
		}
	}
}

func TestMaterializeWaitsForActiveAutomaticRemoval(t *testing.T) {
	f, candidate := dailyCleanupFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	unblocked := false
	defer func() {
		if !unblocked {
			close(blocked.resume)
		}
	}()
	cleanup := make(chan error, 1)
	go func() { cleanup <- f.s.dailySourceCleanup(ctx) }()
	select {
	case <-blocked.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	type result struct {
		release func()
		err     error
	}
	materialized := make(chan result, 1)
	go func() {
		release, err := f.s.materialize(ctx, []archive.Segment{{ID: candidate.id}})
		materialized <- result{release, err}
	}()
	for !f.s.pinned(candidate.id) {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-materialized:
		t.Fatal("materialization did not wait for the active removal")
	default:
	}
	close(blocked.resume)
	unblocked = true
	if err := <-cleanup; err != nil {
		t.Fatal(err)
	}
	got := <-materialized
	if got.err != nil {
		t.Fatal(got.err)
	}
	got.release()
	if _, state, _, _ := offloadRowState(t, f.s.DB, candidate.id); state != "present" || !exists(candidate.path) {
		t.Fatalf("state=%s exists=%t", state, exists(candidate.path))
	}
}

func TestMaterializeRecoversInterruptedRemovalWithMissingLocal(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(fmt.Sprintf("offload=%t", configured), func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',
				removal_origin='daily',removal_previous='present' WHERE segment_id=?`, id); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if !configured {
				f.s.Offload, f.s.Destinations = nil, nil
			}
			release, err := f.s.materialize(ctx, []archive.Segment{{ID: id}})
			if !configured {
				if err == nil || exists(path) {
					t.Fatalf("unavailable remote err=%v exists=%t", err, exists(path))
				}
				if _, state, _, _ := offloadRowState(t, f.s.DB, id); state == "removed" {
					t.Fatal("missing copies were marked removed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			release()
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "audio" {
				t.Fatalf("restored %q: %v", data, err)
			}
		})
	}
}

func TestMaterializeRejectsUnknownRemovalMetadata(t *testing.T) {
	for _, tt := range []struct{ origin, previous string }{
		{"unknown", "present"},
		{"daily", "unknown"},
	} {
		t.Run(tt.origin+"/"+tt.previous, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',removal_origin=?,removal_previous=?
				WHERE segment_id=?`, tt.origin, tt.previous, id); err != nil {
				t.Fatal(err)
			}
			_, err := f.s.materialize(ctx, []archive.Segment{{ID: id}})
			if err == nil || !strings.Contains(err.Error(), "unknown") || !exists(path) {
				t.Fatalf("error=%v exists=%t", err, exists(path))
			}
		})
	}
}

func TestAutomaticRemovalRechecksSelectionDuringReadback(t *testing.T) {
	for _, changed := range []string{"status", "time", "policy"} {
		t.Run(changed, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			passOffload(t, f.s)
			*f.now = start.Add(40 * 24 * time.Hour)
			f.s.RetentionDelete = true
			if err := setRetentionPolicy(ctx, f.s.DB, 1, true, *f.now); err != nil {
				t.Fatal(err)
			}
			candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
			automatic := &automaticRemoval{station: 1, candidate: candidate, reason: "retention"}
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			type outcome struct {
				removed bool
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				removed, err := f.s.startLocalRemoval(ctx, id, automatic)
				result <- outcome{removed, err}
			}()
			<-blocked.started
			var err error
			switch changed {
			case "status":
				_, err = f.s.DB.Exec(`UPDATE segments SET status='recording' WHERE id=?`, id)
			case "time":
				_, err = f.s.DB.Exec(`UPDATE segments SET end_time=? WHERE id=?`, f.now.Format(time.RFC3339Nano), id)
			case "policy":
				err = setRetentionPolicy(ctx, f.s.DB, 1, false, *f.now)
			}
			close(blocked.resume)
			got := <-result
			if err != nil || got.err != nil || got.removed || !exists(path) {
				t.Fatalf("mutation=%v removed=%t exists=%t err=%v", err, got.removed, exists(path), got.err)
			}
		})
	}
}

func TestCapRemovalRechecksPolicyDuringReadback(t *testing.T) {
	for _, scope := range []string{"global", "station"} {
		t.Run(scope, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			passOffload(t, f.s)
			f.s.RetentionDelete = true
			cfg := usage.Config{StorageCap: 1000, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}
			f.s.Usage = usageMeterAt(f.s.DB, cfg, f.now)
			var capScope int64
			if scope == "station" {
				capScope = 1
				if _, err := f.s.DB.Exec(`INSERT INTO go_station_options(station_id,storage_cap_bytes,storage_cap_action,updated_at)
					VALUES(1,1000,'delete-oldest','x') ON CONFLICT(station_id) DO UPDATE
					SET storage_cap_bytes=1000,storage_cap_action='delete-oldest'`); err != nil {
					t.Fatal(err)
				}
			}
			candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
			automatic := &automaticRemoval{station: 1, candidate: candidate, reason: "cap", capScope: capScope}
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			type outcome struct {
				removed bool
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				removed, err := f.s.startLocalRemoval(ctx, id, automatic)
				result <- outcome{removed, err}
			}()
			select {
			case <-blocked.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var err error
			if scope == "global" {
				_, err = f.s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at)
					VALUES('OASA_STORAGE_CAP_ACTION','stop','x')
					ON CONFLICT(key) DO UPDATE SET value='stop'`)
				cfg.StorageAction = usage.ActionStop
				f.s.Usage.SetConfig(cfg)
			} else {
				_, err = f.s.DB.Exec(`UPDATE go_station_options SET storage_cap_action='stop' WHERE station_id=1`)
			}
			close(blocked.resume)
			got := <-result
			if err != nil || got.err != nil || got.removed || !exists(path) {
				t.Fatalf("mutation=%v removed=%t exists=%t err=%v", err, got.removed, exists(path), got.err)
			}
		})
	}
}

func TestCapRemovalRechecksDailyDaysDuringReadback(t *testing.T) {
	for _, changed := range []string{"new rule", "day status", "next day status"} {
		t.Run(changed, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Date(2026, 3, 1, 23, 58, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			passOffload(t, f.s)
			f.s.RetentionDelete = true
			f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 1000, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, f.now)
			candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
			if changed != "new rule" {
				coverageRule(t, f.s)
				addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
				addCoverageDay(t, f.s, start.Truncate(24*time.Hour).AddDate(0, 0, 1), candidate)
			}
			automatic := &automaticRemoval{station: 1, candidate: candidate, reason: "cap"}
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			type outcome struct {
				removed bool
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				removed, err := f.s.startLocalRemoval(ctx, id, automatic)
				result <- outcome{removed, err}
			}()
			select {
			case <-blocked.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var err error
			switch changed {
			case "new rule":
				_, err = f.s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
					VALUES(1,1,0,'original','2026-03-01','x')`)
			case "day status":
				_, err = f.s.DB.Exec(`UPDATE go_daily_archive_days SET status='uploading' WHERE station_id=1 AND day='2026-03-01'`)
			case "next day status":
				_, err = f.s.DB.Exec(`UPDATE go_daily_archive_days SET status='uploading' WHERE station_id=1 AND day='2026-03-02'`)
			}
			close(blocked.resume)
			got := <-result
			if err != nil || got.err != nil || got.removed || !exists(path) {
				t.Fatalf("mutation=%v removed=%t exists=%t err=%v", err, got.removed, exists(path), got.err)
			}
			if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "present" {
				t.Fatalf("local state %q", state)
			}
		})
	}
}

func TestCapRemovalRechecksDailyCoverageDuringReadback(t *testing.T) {
	for _, changed := range []struct{ name, query string }{
		{"layout", `UPDATE go_daily_archive_parts SET layout=layout||' ' WHERE day='2026-03-01'`},
		{"copy", `UPDATE go_destination_uploads SET verify_grade='size' WHERE day='2026-03-02'`},
		{"destination", `UPDATE go_daily_archive_rules SET destinations='s3,ftp' WHERE station_id=1`},
		{"new revision", `INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at,part,revision)
			SELECT 'new',station_id,day,kind,filename,path,sha256,size_bytes,'pending','x','x',part,revision+1 FROM go_daily_archive_files WHERE day='2026-03-01'`},
	} {
		t.Run(changed.name, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Date(2026, 3, 1, 23, 58, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			passOffload(t, f.s)
			f.s.RetentionDelete = true
			f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 1000, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, f.now)
			candidate := retentionCandidate{id: id, stored: path, path: path, start: start, end: start.Add(5 * time.Minute), size: 5}
			coverageRule(t, f.s)
			addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
			addCoverageDay(t, f.s, start.Truncate(24*time.Hour).AddDate(0, 0, 1), candidate)
			checker, err := newDailyCoverageChecker(ctx, f.s.DB, 1)
			if err != nil {
				t.Fatal(err)
			}
			if covered, err := checker.covers(ctx, candidate); err != nil || !covered {
				t.Fatalf("initial coverage=%t: %v", covered, err)
			}
			blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
			f.s.Offload.Store = blocked
			type outcome struct {
				removed bool
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				removed, err := f.s.startLocalRemoval(ctx, id, &automaticRemoval{station: 1, candidate: candidate, reason: "cap"})
				result <- outcome{removed, err}
			}()
			select {
			case <-blocked.started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			_, err = f.s.DB.Exec(changed.query)
			close(blocked.resume)
			got := <-result
			if err != nil || got.err != nil || got.removed || !exists(path) {
				t.Fatalf("mutation=%v removed=%t exists=%t err=%v", err, got.removed, exists(path), got.err)
			}
			if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "present" {
				t.Fatalf("local state %q", state)
			}
		})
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
		VALUES ('s3',?,1,'manual','pending','x','x')`, key); err != nil {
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
		VALUES ('s3',?,1,'manual','pending','x','x')`, key); err != nil {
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

// Segments that the backup lists as verified and still present locally stay
// playable after a restore into an empty directory, also once the worker
// removes their (missing) local copies.
func TestRestoredSegmentsPlayAfterLocalRemoval(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	f.s.Offload.DeleteLocal = true
	data := "audio of the last hour"
	id, path := addOffloadSegment(t, f.s, f.now.Add(-20*time.Minute), []byte(data), false)
	passOffload(t, f.s)
	if status, local, _, _ := offloadRowState(t, f.s.DB, id); status != "verified" || local != "present" {
		t.Fatalf("at the backup: %s %s", status, local)
	}
	// The disk is lost, and with it the folder of the run.
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(path))); err != nil {
		t.Fatal(err)
	}
	*f.now = f.now.Add(2 * time.Hour)
	play := func(name string) {
		t.Helper()
		passOffload(t, f.s)
		if status, local, _, _ := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" {
			t.Errorf("%s: %s %s", name, status, local)
		}
		if code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), ""); code != http.StatusOK || body != data {
			t.Errorf("%s: the segment does not play although its copy is at the destination: %d %s", name, code, body)
		}
	}
	play("after the removal")
	// A row that an earlier version left in 'removing' recovers at the start
	// of the worker.
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(path))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',removal_previous='present' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := f.s.finishOffloadRemovals(ctx); err != nil {
		t.Fatal(err)
	}
	play("after an interrupted removal")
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

// OASA_OFFLOAD_CACHE also bounds the copies that are downloaded while offload
// is off and the destination is still configured.
func TestOffloadCacheLimitAppliesWithoutOffload(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	var segs []archive.Segment
	for i := range 2 {
		id, path := addOffloadSegment(t, f.s, start.Add(time.Duration(i)*5*time.Minute), bytes.Repeat([]byte{byte(i + 1)}, 4000), false)
		segs = append(segs, archive.Segment{ID: id, Path: path})
	}
	passOffload(t, f.s)
	f.s.Offload, f.s.OffloadCache = nil, 5000
	for _, seg := range segs {
		release, err := f.s.materialize(context.Background(), []archive.Segment{seg})
		if err != nil {
			t.Fatal(err)
		}
		release()
		*f.now = f.now.Add(time.Minute)
	}
	passOffload(t, f.s)
	if exists(segs[0].Path) || !exists(segs[1].Path) {
		t.Fatalf("downloaded copies: first %v, second %v", exists(segs[0].Path), exists(segs[1].Path))
	}
}

// A clip or day file downloads all its remote-only segments before it
// starts. It is refused when they would use the space recording needs.
func TestOffloadHydrationKeepsMinimumFreeSpace(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	const segments, size, minimum = 20, 100_000, 1_000_000
	capacity := 2_000_000
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var segs []archive.Segment
	for i := range segments {
		id, path := addOffloadSegment(t, f.s, start.Add(time.Duration(i)*5*time.Minute), bytes.Repeat([]byte{byte(i + 1)}, size), false)
		segs = append(segs, archive.Segment{ID: id, Path: path})
	}
	local := func() (n int) {
		for _, seg := range segs {
			if exists(seg.Path) {
				n++
			}
		}
		return n
	}
	passOffload(t, f.s)
	if n := local(); n != 0 {
		t.Fatalf("%d segments are still stored locally", n)
	}
	f.s.Offload.CacheBytes = 5 * size
	f.s.MinFree = MinFree{Bytes: minimum}
	f.s.statfs = func(string) (uint64, uint64, error) { return uint64(capacity - local()*size), uint64(capacity), nil }
	refused := func(segs []archive.Segment) {
		t.Helper()
		release, err := f.s.materialize(context.Background(), segs)
		if err == nil {
			release()
		}
		if !errors.Is(err, errHydrate) || exportFailure(err) != msgHydrateSpace || dayFailure(err) != msgHydrateSpace {
			t.Errorf("%d segments with %d bytes free: %v", len(segs), capacity, err)
		}
		if n := local(); n != 0 {
			t.Errorf("%d segments were downloaded", n)
		}
		for _, seg := range segs {
			if f.s.pinned(seg.ID) {
				t.Fatalf("segment %d is still pinned", seg.ID)
			}
		}
	}
	// 1 MB may be used; the 20 segments need 2 MB.
	refused(segs)
	// What fits into the space set aside for downloads may use the minimum,
	// but not more than there is.
	capacity = 4 * size
	refused(segs[:5])
	capacity = 5 * size
	release, err := f.s.materialize(context.Background(), segs[:5])
	if err != nil {
		t.Fatalf("five segments that fit: %v", err)
	}
	release()
	// Local copies need no space.
	f.s.statfs = func(string) (uint64, uint64, error) { return 0, 1, nil }
	if release, err = f.s.materialize(context.Background(), segs[:5]); err != nil {
		t.Fatalf("five local segments: %v", err)
	}
	release()
}

// A segment that was deleted while its download waited for a free slot does
// not bring its folder back.
func TestOffloadHydrationOfDeletedSegmentCreatesNothing(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	m := f.s.offloadMem()
	for range cap(m.slots) {
		m.slots <- struct{}{}
	}
	done := make(chan struct{})
	go func() {
		release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
		if err == nil {
			release()
		}
		close(done)
	}()
	waitForDownloads(t, f.s, 1)
	time.Sleep(200 * time.Millisecond) // it waits for the slot now
	if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(f.s.Recordings, "radio")
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	for range cap(m.slots) {
		<-m.slots
	}
	<-done
	if exists(folder) {
		t.Fatal("the folder is back")
	}
}

// waitForDownloads waits until n segments are being downloaded or wait for a
// download slot.
func waitForDownloads(t *testing.T, s *Server, n int) {
	t.Helper()
	m := s.offloadMem()
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		m.hydrateMu.Lock()
		running := len(m.hydrating)
		m.hydrateMu.Unlock()
		if running == n {
			return
		}
	}
	t.Fatalf("%d downloads did not start", n)
}

func TestOffloadHydrationExistingDestination(t *testing.T) {
	for _, mode := range []string{"matching", "different", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			f := offloadServer(t, "s3")
			f.s.Offload.DeleteLocal = true
			data := []byte("original audio")
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), data, false)
			passOffload(t, f.s)
			if exists(path) {
				t.Fatal("fixture local copy was not removed")
			}
			other := []byte("different data")
			if mode == "matching" {
				other = data
			}
			if mode == "symlink" {
				outside := filepath.Join(t.TempDir(), "outside.mp3")
				if err := os.WriteFile(outside, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, other, 0600); err != nil {
				t.Fatal(err)
			}
			release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
			if mode == "matching" {
				if err != nil {
					t.Fatalf("matching interrupted copy: %v", err)
				}
				release()
				if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "hydrated" {
					t.Fatalf("state %q", state)
				}
			} else {
				if err == nil {
					release()
					t.Fatal("unexpected existing destination was accepted")
				}
				if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "removed" {
					t.Fatalf("state %q", state)
				}
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil || mode != "symlink" && !bytes.Equal(got, other) || mode == "symlink" && !bytes.Equal(got, data) {
				t.Fatalf("existing destination changed: %q, %v", got, readErr)
			}
		})
	}
}

func TestOffloadHydrationRejectsSymlinkParentOutsideRecordings(t *testing.T) {
	for _, ancestor := range []bool{false, true} {
		t.Run(fmt.Sprintf("ancestor=%t", ancestor), func(t *testing.T) {
			f := offloadServer(t, "s3")
			f.s.Offload.DeleteLocal = true
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			parent := filepath.Dir(path)
			if err := os.Remove(parent); err != nil {
				t.Fatal(err)
			}
			if ancestor {
				parent = filepath.Dir(parent)
				if err := os.Remove(parent); err != nil {
					t.Fatal(err)
				}
			}
			outside := t.TempDir()
			if err := os.Symlink(outside, parent); err != nil {
				t.Fatal(err)
			}
			release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
			if err == nil {
				release()
				t.Fatal("hydration followed an outside symlink")
			}
			entries, err := os.ReadDir(outside)
			if err != nil || len(entries) != 0 {
				t.Fatalf("hydration wrote outside the archive: %v, %v", entries, err)
			}
			if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "removed" {
				t.Fatalf("state %q", state)
			}
		})
	}
}

// With OASA_STORAGE reached through a symbolic link, the indexer stores
// resolved paths while Server.Recordings keeps the configured path. Both
// forms can be downloaded again.
func TestOffloadHydratesUnderSymlinkedStorage(t *testing.T) {
	symlinked := func(t *testing.T) (*destFixture, string) {
		f := offloadServer(t, "s3")
		real, err := filepath.EvalSymlinks(f.s.Recordings)
		if err != nil {
			t.Fatal(err)
		}
		f.s.Recordings = real
		link := filepath.Join(t.TempDir(), "storage")
		if err := os.Symlink(filepath.Dir(real), link); err != nil {
			t.Fatal(err)
		}
		return f, filepath.Join(link, "recordings")
	}
	t.Run("recorded segment", func(t *testing.T) {
		f, configured := symlinked(t)
		f.s.Offload.DeleteLocal = true
		data := []byte("audio data")
		id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), data, false)
		f.s.Recordings = configured
		stored, err := archive.SafePath(configured, filepath.Join(configured, "radio", "run-1", filepath.Base(path)))
		if err != nil || stored != path {
			t.Fatalf("the indexer stores %q, the fixture %q: %v", stored, path, err)
		}
		passOffload(t, f.s)
		if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "removed" {
			t.Fatalf("the local copy was not removed: %s", local)
		}
		code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "")
		if code != http.StatusOK || body != string(data) {
			t.Fatalf("play: %d %q", code, body)
		}
	})
	t.Run("re-indexed segment", func(t *testing.T) {
		f, configured := symlinked(t)
		f.s.Recordings = configured
		data := []byte("remote audio")
		sum := sha256.Sum256(data)
		start := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
		key := offloadKey("radio", start, 5*time.Minute, false, hex.EncodeToString(sum[:]), ".mp3")
		f.s3.Put("oasa/"+key, data, "")
		if n, err := f.s.ReindexOffloaded(context.Background(), utcMidnight(start)); err != nil || n != 1 {
			t.Fatalf("reindex: %d %v", n, err)
		}
		var id int64
		var path string
		if err := f.s.DB.QueryRow(`SELECT g.id,g.filepath FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
			WHERE o.object_key=?`, key).Scan(&id, &path); err != nil {
			t.Fatal(err)
		}
		code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "")
		if code != http.StatusOK || body != string(data) || !exists(path) {
			t.Fatalf("play: %d %q", code, body)
		}
		// The downloaded copy is removed again after an hour.
		*f.now = f.now.Add(2 * time.Hour)
		passOffload(t, f.s)
		if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "removed" || exists(path) {
			t.Fatalf("the downloaded copy was not evicted: %s", local)
		}
	})
}

func TestWithinRootAcceptsBothFormsOfASymlinkedRoot(t *testing.T) {
	real := filepath.Join(t.TempDir(), "real")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		filepath.Join(real, "a", "b.mp3"): true, filepath.Join(link, "a", "b.mp3"): true,
		link + "/a/../../b.mp3": false, link + "-other/b.mp3": false, real + "-other/b.mp3": false,
		real: false, link: false, "a/b.mp3": false, "/etc/passwd": false,
	} {
		if got := withinRoot(link, path); got != want {
			t.Errorf("withinRoot(%q)=%t, want %t", path, got, want)
		}
	}
	if withinRoot(filepath.Join(link, "missing"), filepath.Join(link, "missing", "b.mp3")) {
		t.Error("a missing root contains a path")
	}
}

func TestOffloadHydrationCreatesMissingDirectories(t *testing.T) {
	for _, rootFile := range []bool{false, true} {
		t.Run(fmt.Sprintf("root=%t", rootFile), func(t *testing.T) {
			f := offloadServer(t, "s3")
			f.s.Offload.DeleteLocal = true
			data := []byte("audio")
			id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), data, false)
			passOffload(t, f.s)
			if rootFile {
				path = filepath.Join(f.s.Recordings, filepath.Base(path))
				if _, err := f.s.DB.Exec(`UPDATE segments SET filepath=? WHERE id=?`, path, id); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			}
			release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("hydrated data %q: %v", got, err)
			}
		})
	}
}

func TestOffloadHydrationRejectsParentSwappedDuringDownload(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.Offload.DeleteLocal = true
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	blocked := &blockingOffloadStore{Store: f.s.Offload.Store, started: make(chan struct{}), resume: make(chan struct{})}
	f.s.Offload.Store = blocked
	result := make(chan error, 1)
	go func() {
		release, err := f.s.materialize(context.Background(), []archive.Segment{{ID: id, Path: path}})
		if err == nil {
			release()
		}
		result <- err
	}()
	<-blocked.started
	parent := filepath.Dir(path)
	if err := os.Rename(parent, parent+"-moved"); err != nil {
		close(blocked.resume)
		<-result
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, parent); err != nil {
		close(blocked.resume)
		<-result
		t.Fatal(err)
	}
	close(blocked.resume)
	if err := <-result; err == nil {
		t.Fatal("hydration accepted a changed destination directory")
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("hydration wrote outside the archive: %v, %v", entries, err)
	}
	if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "removed" {
		t.Fatalf("state %q", state)
	}
}

func TestOffloadRetentionKeepsRemoteIndex(t *testing.T) {
	for _, deleteRemote := range []bool{false, true} {
		f := offloadServer(t, "s3")
		f.s.Offload.DeleteRemote = deleteRemote
		f.s.RetentionDelete = true
		f.s.DB.Exec(`UPDATE stations SET retention_days=1 WHERE id=1`)
		f.s.DB.Exec(`INSERT INTO go_retention_policies(station_id,enabled_at) VALUES(1,'x')`)
		id, path := addOffloadSegment(t, f.s, f.now.Add(-72*time.Hour), []byte("old audio"), false)
		passOffload(t, f.s)
		_, _, key, _ := offloadRowState(t, f.s.DB, id)
		pass, err := f.s.RetentionPass(context.Background())
		if err != nil || pass.Deleted != 1 || exists(path) {
			t.Fatalf("retention: %+v %v", pass, err)
		}
		passOffload(t, f.s)
		if _, stored := f.s3.Objects()["oasa/"+key]; !stored ||
			count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE segment_id=? AND local_state='removed'`, id) != 1 ||
			count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions WHERE object_key=?`, key) != 0 {
			t.Fatalf("retention did not preserve the indexed remote copy (deleteRemote=%t)", deleteRemote)
		}
	}
}

func TestRetentionKeepsLocalWhenOffloadCannotBeVerified(t *testing.T) {
	for _, failure := range []string{"missing", "corrupt", "unavailable"} {
		t.Run(failure, func(t *testing.T) {
			f := offloadServer(t, "s3")
			ctx := context.Background()
			f.s.RetentionDelete = true
			if _, err := f.s.DB.Exec(`UPDATE stations SET retention_days=1 WHERE id=1`); err != nil {
				t.Fatal(err)
			}
			if err := setRetentionPolicy(ctx, f.s.DB, 1, true, *f.now); err != nil {
				t.Fatal(err)
			}
			id, path := addOffloadSegment(t, f.s, f.now.Add(-72*time.Hour), []byte("old audio"), false)
			passOffload(t, f.s)
			_, _, key, _ := offloadRowState(t, f.s.DB, id)
			switch failure {
			case "missing":
				if err := f.s.Destinations["s3"].Delete(ctx, key); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				f.s3.Put("oasa/"+key, []byte("bad audio"), "")
			case "unavailable":
				f.s.Offload.Store = &unavailableOffloadStore{Store: f.s.Offload.Store}
			}
			pass, err := f.s.RetentionPass(ctx)
			if (failure == "unavailable") != (err != nil) || pass.Deleted != 0 || !exists(path) {
				t.Fatalf("pass=%+v exists=%t err=%v", pass, exists(path), err)
			}
			if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "present" {
				t.Fatalf("local state %q", local)
			}
		})
	}
}

func TestDailyDeletionCannotTombstoneRemoteCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	f.s.RetentionDelete = true
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("day audio"), false)
	passOffload(t, f.s)
	c := retentionCandidate{id: id, stored: path, path: path, start: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
		end: time.Date(2026, 3, 1, 10, 5, 0, 0, time.UTC), size: 9}
	if n, _, err := f.s.deleteBatch(context.Background(), 1, []retentionCandidate{c}, "daily", ""); err == nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
	if !exists(path) || count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions`) != 0 {
		t.Fatal("daily deletion removed the local file or queued remote deletion")
	}
}

func TestLegacyAutomaticRemoteDeletionsAreHeld(t *testing.T) {
	for _, reason := range []string{"retention", "cap", "daily"} {
		t.Run(reason, func(t *testing.T) {
			f := offloadServer(t, "s3")
			id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
			passOffload(t, f.s)
			_, _, key, _ := offloadRowState(t, f.s.DB, id)
			if _, err := f.s.DB.Exec(`DELETE FROM segments WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions
				(destination,object_key,station_id,reason,state,created_at,updated_at)
				VALUES ('s3',?,1,?,'pending','x','x')`, key, reason); err != nil {
				t.Fatal(err)
			}
			if err := f.s.deleteRemoteTombstones(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, ok := f.s3.Objects()["oasa/"+key]; !ok {
				t.Fatal("legacy automatic remote copy was deleted")
			}
			if count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions WHERE state='pending'`) != 1 {
				t.Fatal("legacy automatic deletion was not held")
			}
		})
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

// Segments that a backup knows but that were uploaded only after it was
// taken play again after the disk is lost and the backup is restored: their
// verified copies are at the destination.
func TestRestoreRecoversSegmentsUploadedAfterBackup(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	base := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	want := map[int64]string{}
	add := func(minutes int, data string, salvaged bool) {
		id, _ := addOffloadSegment(t, f.s, base.Add(time.Duration(minutes)*time.Minute), []byte(data), salvaged)
		want[id] = data
	}
	add(0, "queued at the backup", false)
	if err := f.s.enqueueOffloads(ctx, 10); err != nil {
		t.Fatal(err)
	}
	add(5, "not queued at the backup", false)
	add(10, "salvaged and not queued", true)
	restored := t.TempDir()
	if err := SnapshotDatabase(ctx, f.s.DB, filepath.Join(restored, "data.db")); err != nil {
		t.Fatal(err)
	}
	passOffload(t, f.s)
	if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE status='verified'`); n != len(want) {
		t.Fatalf("%d segments uploaded, want %d", n, len(want))
	}
	// The disk is lost and the backup is restored.
	if err := os.RemoveAll(filepath.Join(f.s.Recordings, "radio")); err != nil {
		t.Fatal(err)
	}
	if err := RestoreFixup(ctx, restored, restored, "s3", "backups/oasa-20260302T100700Z.sqlite.gz.enc"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f.s.DB = db
	f.s.offload = offloadMemory{}
	passOffload(t, f.s)
	if value, err := getMeta(ctx, db, "reindex_pending"); err != nil || value != "0" {
		t.Fatalf("the re-index did not finish: %q %v", value, err)
	}
	if value, err := getMeta(ctx, db, "reindexed_segments"); err != nil || value != fmt.Sprint(len(want)) {
		t.Errorf("%q segments re-indexed, want %d: %v", value, len(want), err)
	}
	if n := count(t, f.s, `SELECT count(*) FROM segments`); n != len(want) {
		t.Errorf("%d segments in the index, want %d", n, len(want))
	}
	for id, data := range want {
		status, local, _, message := offloadRowState(t, db, id)
		code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), "")
		if code != http.StatusOK || body != data || status != "verified" || message != "" {
			t.Errorf("segment %d (%q) is at the destination but does not play: %d, offload %s/%s %q", id, data, code, status, local, message)
		}
	}
}

// The re-index links a known segment to its object only when the local file
// is gone and the object is exactly that segment.
func TestReindexKeepsKnownSegments(t *testing.T) {
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	data := []byte("audio")
	sum := sha256.Sum256(data)
	key := offloadKey("radio", start, 5*time.Minute, false, hex.EncodeToString(sum[:]), ".mp3")
	for name, c := range map[string]struct {
		local   bool   // the local file exists
		object  []byte // content at the destination
		key     string
		prepare string // extra statement
		fails   bool
	}{
		"local file present": {local: true, object: data, key: key},
		"other length":       {object: data, key: offloadKey("radio", start, 4*time.Minute, false, hex.EncodeToString(sum[:]), ".mp3")},
		"other size":         {object: data, key: key, prepare: `UPDATE segments SET size_bytes=6`},
		"other checksum": {object: data, key: key, prepare: `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,created_at)
			SELECT id,'s3','segments/radio/other.mp3',5,'` + strings.Repeat("a", 64) + `','failed','x' FROM segments`},
		"damaged object": {object: []byte("other"), key: key, fails: true},
		"held deletion": {object: data, key: key, fails: true, prepare: `INSERT INTO go_offload_remote_deletions
			(destination,object_key,station_id,reason,state,created_at,updated_at) VALUES('s3','` + key + `',1,'retention','pending','x','x')`},
	} {
		t.Run(name, func(t *testing.T) {
			f := offloadServer(t, "s3")
			id, path := addOffloadSegment(t, f.s, start, data, false)
			if !c.local {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if c.prepare != "" {
				if _, err := f.s.DB.Exec(c.prepare); err != nil {
					t.Fatal(err)
				}
			}
			f.s3.Put("oasa/"+c.key, c.object, "")
			if n, err := f.s.ReindexOffloaded(context.Background(), utcMidnight(start)); n != 0 || (err != nil) != c.fails {
				t.Fatalf("reindex: %d %v", n, err)
			}
			if n := count(t, f.s, `SELECT count(*) FROM segments`); n != 1 {
				t.Fatalf("%d segments", n)
			}
			if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE status='verified'`); n != 0 {
				t.Fatalf("segment %d was linked to the object", id)
			}
		})
	}
}

// An object that can never be re-indexed is reported and counted, but does
// not make every pass list the range (and download the object) again.
func TestReindexFinishesDespiteUnusableObject(t *testing.T) {
	data := []byte("audio")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	for _, kind := range []string{"damaged", "held deletion"} {
		t.Run(kind, func(t *testing.T) {
			f := offloadServer(t, "s3")
			first := utcMidnight(*f.now).AddDate(0, 0, -4)
			bad := offloadKey("radio", first.Add(time.Hour), 5*time.Minute, false, digest, ".mp3")
			good := offloadKey("radio", first.Add(25*time.Hour), 5*time.Minute, false, digest, ".mp3")
			f.s3.Put("oasa/"+good, data, "")
			if kind == "damaged" {
				f.s3.Put("oasa/"+bad, []byte("other"), "")
			} else {
				f.s3.Put("oasa/"+bad, data, "")
				if _, err := f.s.DB.Exec(`INSERT INTO go_offload_remote_deletions(destination,object_key,station_id,reason,state,created_at,updated_at)
					VALUES('s3',?,1,'retention','pending','x','x')`, bad); err != nil {
					t.Fatal(err)
				}
			}
			request := func() {
				t.Helper()
				if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{"from_day":"`+first.Format(dayLayout)+`"}`); code != http.StatusAccepted {
					t.Fatalf("request: %d %v", code, out)
				}
			}
			restore := func() map[string]any {
				t.Helper()
				code, out := f.call(t, "admin", http.MethodGet, "/api/backups", "")
				if code != http.StatusOK {
					t.Fatalf("status: %d %v", code, out)
				}
				return out["restore"].(map[string]any)
			}
			requests := func() int {
				t.Helper()
				before := len(f.s3.Requests())
				_ = f.s.OffloadPass(context.Background()) // may report the object
				return len(f.s3.Requests()) - before
			}
			request()
			if requests() == 0 {
				t.Fatal("the requested re-index did not run")
			}
			if r := restore(); r["reindex_pending"] != false || r["reindexed_segments"] != 1.0 || r["reindex_skipped"] != 1.0 {
				t.Fatalf("after the re-index: %v", r)
			}
			for range 4 {
				*f.now = f.now.Add(30 * time.Second)
				if n := requests(); n != 0 {
					t.Fatalf("an idle pass made %d requests", n)
				}
			}
			// Once the object is usable, a new request indexes it.
			f.s3.Put("oasa/"+bad, data, "")
			if _, err := f.s.DB.Exec(`DELETE FROM go_offload_remote_deletions`); err != nil {
				t.Fatal(err)
			}
			request()
			passOffload(t, f.s)
			if r := restore(); r["reindex_pending"] != false || r["reindexed_segments"] != 1.0 || r["reindex_skipped"] != 0.0 {
				t.Fatalf("after the second re-index: %v", r)
			}
		})
	}
}

// A failing destination keeps the re-index pending, but it is retried with
// back-off, not on every pass. A new request starts at once.
func TestReindexBacksOffAfterDestinationError(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	request := func() {
		t.Helper()
		if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{}`); code != http.StatusAccepted {
			t.Fatalf("request: %d %v", code, out)
		}
	}
	requests := func(wantErr bool) int {
		t.Helper()
		before := len(f.s3.Requests())
		if err := f.s.OffloadPass(ctx); (err != nil) != wantErr {
			t.Fatalf("pass: %v", err)
		}
		return len(f.s3.Requests()) - before
	}
	pending := func() string {
		value, err := getMeta(ctx, f.s.DB, "reindex_pending")
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	request()
	f.s3.FailNext(http.MethodGet, http.StatusForbidden, "AccessDenied")
	if n := requests(true); n != 1 || pending() != "1" {
		t.Fatalf("after the error: %d requests, pending=%s", n, pending())
	}
	*f.now = f.now.Add(30 * time.Second)
	if n := requests(false); n != 0 || pending() != "1" {
		t.Fatalf("30 seconds later: %d requests, pending=%s", n, pending())
	}
	request()
	f.s3.FailNext(http.MethodGet, http.StatusForbidden, "AccessDenied")
	if n := requests(true); n != 1 {
		t.Fatalf("a new request did not start at once: %d requests", n)
	}
	*f.now = f.now.Add(5 * time.Minute)
	if n := requests(false); n == 0 || pending() != "0" {
		t.Fatalf("after the back-off: %d requests, pending=%s", n, pending())
	}
}

// failingKeyStore cannot read one object.
type failingKeyStore struct {
	destination.Store
	key string
}

func (s *failingKeyStore) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	if key == s.key {
		return 0, errors.New("synthetic destination outage")
	}
	return s.Store.Get(ctx, key, w)
}

// The first day of a re-index without a requested day follows from the last
// known upload. Segments added by a failed try do not move it.
func TestReindexRetryKeepsItsFirstDay(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	addVerifiedOffloads(t, f.s, 1, f.now.AddDate(0, 0, -20), 1)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET uploaded_at=?`, stamp(f.now.AddDate(0, 0, -10))); err != nil {
		t.Fatal(err)
	}
	data := []byte("audio")
	sum := sha256.Sum256(data)
	var keys []string
	for _, days := range []int{-9, -8} {
		key := offloadKey("radio", f.now.AddDate(0, 0, days), 5*time.Minute, false, hex.EncodeToString(sum[:]), ".mp3")
		f.s3.Put("oasa/"+key, data, "")
		keys = append(keys, key)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{}`); code != http.StatusAccepted {
		t.Fatalf("request: %d %v", code, out)
	}
	store := f.s.Offload.Store
	f.s.Offload.Store = &failingKeyStore{Store: store, key: keys[1]}
	if err := f.s.OffloadPass(ctx); err == nil {
		t.Fatal("the failed readback was not reported")
	}
	f.s.Offload.Store = store
	*f.now = f.now.Add(5 * time.Minute)
	passOffload(t, f.s)
	for _, key := range keys {
		if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE object_key=? AND status='verified'`, key); n != 1 {
			t.Errorf("%s was not re-indexed", key)
		}
	}
	if pending, err := getMeta(ctx, f.s.DB, "reindex_pending"); err != nil || pending != "0" {
		t.Errorf("the re-index did not finish: %q %v", pending, err)
	}
}

// A recording that an administrator deleted, with its remote copy kept (the
// default), does not return to the timeline with a re-index. Recordings that
// an older version deleted automatically still do.
func TestReindexKeepsManuallyDeletedRecordingsOut(t *testing.T) {
	f := offloadServer(t, "s3")
	start := utcMidnight(f.s.clock()).AddDate(0, 0, -1).Add(10 * time.Hour)
	addOffloadSegment(t, f.s, start, []byte("private talk"), false)
	passOffload(t, f.s)
	code, out := f.call(t, "admin", http.MethodPost, "/api/manage/ranges/delete", `{"station_id":1,"start":"`+start.Add(-time.Minute).Format(time.RFC3339)+
		`","end":"`+start.Add(10*time.Minute).Format(time.RFC3339)+`","password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	drainOps(t, f.s)
	if n := count(t, f.s, `SELECT count(*) FROM segments`); n != 0 {
		t.Fatalf("%d segments after the deletion", n)
	}
	if n := count(t, f.s, `SELECT count(*) FROM go_offload_remote_deletions WHERE state='kept' AND reason='manual'`); n != 1 {
		t.Fatalf("%d kept remote copies, want 1", n)
	}
	reindex := func() map[string]any {
		t.Helper()
		if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{}`); code != http.StatusAccepted {
			t.Fatalf("re-index: %d %v", code, out)
		}
		passOffload(t, f.s)
		_, out := f.call(t, "admin", http.MethodGet, "/api/backups", "")
		return out["restore"].(map[string]any)
	}
	if r := reindex(); r["reindex_pending"] != false || r["reindexed_segments"] != 0.0 || r["reindex_skipped"] != 0.0 {
		t.Errorf("after the re-index: %v", r)
	}
	if n := count(t, f.s, `SELECT count(*) FROM segments`); n != 0 {
		t.Errorf("the re-index brought %d deleted recording(s) back", n)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_offload_remote_deletions SET reason='retention'`); err != nil {
		t.Fatal(err)
	}
	if r := reindex(); r["reindexed_segments"] != 1.0 {
		t.Errorf("after an automatic deletion: %v", r)
	}
}

// listHookStore calls hook once, before the first listing.
type listHookStore struct {
	destination.Store
	hook func()
}

func (s *listHookStore) List(ctx context.Context, prefix, after string, limit int) ([]destination.Object, string, error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.Store.List(ctx, prefix, after, limit)
}

// A re-index requested from an earlier day while the automatic one after a
// restore runs is accepted, so it runs after that one.
func TestReindexRequestedDuringReindexRuns(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	_, path := addOffloadSegment(t, f.s, time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC), []byte("january audio"), false)
	passOffload(t, f.s)
	// Only the destination knows the January recording, as after restoring
	// an older database.
	for _, statement := range []string{`DELETE FROM go_segment_offloads`, `DELETE FROM segments`} {
		if _, err := f.s.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := setMeta(ctx, f.s.DB, "reindex_pending", "1", f.s.clock()); err != nil {
		t.Fatal(err)
	}
	asked := false
	f.s.Offload.Store = &listHookStore{f.s.Offload.Store, func() {
		asked = true
		if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{"from_day":"2026-01-01"}`); code != http.StatusAccepted {
			t.Errorf("request during the re-index: %d %v", code, out)
		}
	}}
	state := func() string {
		t.Helper()
		pending, err := getMeta(ctx, f.s.DB, "reindex_pending")
		if err != nil {
			t.Fatal(err)
		}
		day, err := getMeta(ctx, f.s.DB, "reindex_from_day")
		if err != nil {
			t.Fatal(err)
		}
		return pending + " " + day
	}
	passOffload(t, f.s)
	if got := state(); !asked || got != "1 2026-01-01" {
		t.Errorf("after the first re-index: asked %v, pending %q", asked, got)
	}
	passOffload(t, f.s)
	if got := state(); got != "0 " {
		t.Errorf("after the second re-index: pending %q", got)
	}
	if n := count(t, f.s, `SELECT count(*) FROM segments WHERE station_id=1`); n != 1 {
		t.Errorf("the accepted re-index from 2026-01-01 indexed %d segments, want 1", n)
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
	if code != http.StatusOK {
		t.Fatalf("timeline: %d", code)
	}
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

func TestFinishOffloadRemovalsWaitsForRemovalLockBeforeQuery(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := &Server{DB: db}
	m := s.offloadMem()
	if err := m.lockRemoving(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.unlockRemoving()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.finishOffloadRemovals(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("recovery accessed the database before acquiring the removal lock: %v", err)
	}
}

func TestFinishOffloadRemovalsUsesCurrentRemovalMetadata(t *testing.T) {
	f := offloadServer(t, "s3")
	id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removing',
		removal_origin='',removal_previous='' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	m := f.s.offloadMem()
	if err := m.lockRemoving(context.Background()); err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			m.unlockRemoving()
		}
	}()
	started := make(chan struct{})
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		close(started)
		done <- f.s.finishOffloadRemovals(ctx)
	}()
	<-started
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET removal_origin='daily',removal_previous='present'
		WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	before := len(f.s3.Requests())
	m.unlockRemoving()
	locked = false
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, state, _, _ := offloadRowState(t, f.s.DB, id); state != "present" || !exists(path) {
		t.Fatalf("state=%s exists=%t", state, exists(path))
	}
	if len(f.s3.Requests()) != before {
		t.Fatal("automatic recovery contacted the remote store")
	}
}

// heldPutStore stores the first object and then waits for release.
type heldPutStore struct {
	destination.Store
	stored, release chan struct{}
	puts            int
}

func (s *heldPutStore) Put(ctx context.Context, key, path string, want destination.Fingerprint, on func(destination.MultipartState) error) (destination.Receipt, error) {
	receipt, err := s.Store.Put(ctx, key, path, want, on)
	if s.puts++; s.puts == 1 {
		close(s.stored)
		<-s.release
	}
	return receipt, err
}

// An identifier rename moves the station's folder while the offload worker is
// in the middle of a batch. The audio is intact, so nothing may be marked
// "changed or missing" for good.
func TestStationRenameDuringAnOffloadBatchKeepsTheBatch(t *testing.T) {
	ctx := context.Background()
	f := offloadServer(t, "s3")
	held := &heldPutStore{Store: f.s.Destinations["s3"], stored: make(chan struct{}), release: make(chan struct{})}
	f.s.Offload.Store = held
	var ids []int64
	for i := 0; i < 5; i++ {
		id, _ := addOffloadSegment(t, f.s, f.now.Add(time.Duration(i*5-60)*time.Minute), fmt.Appendf(nil, "audio %d", i), false)
		ids = append(ids, id)
	}
	batch := make(chan error, 1)
	go func() { batch <- f.s.OffloadPass(ctx) }()
	<-held.stored
	code, out := f.call(t, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-new"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	managed := make(chan error, 1)
	go func() { managed <- f.s.managementPass(ctx) }()
	// The rename either finishes now or waits for the upload.
	select {
	case err := <-managed:
		managed <- err
	case <-time.After(3 * time.Second):
	}
	close(held.release)
	if err := <-batch; err != nil {
		t.Logf("batch: %v", err)
	}
	if err := <-managed; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		*f.now = f.now.Add(2 * time.Hour)
		if err := f.s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		passOffload(t, f.s)
	}
	if status, _, message := opState(t, f.s, op); status != "completed" {
		t.Fatalf("rename: %s %q", status, message)
	}
	for _, id := range ids {
		var path string
		if err := f.s.DB.QueryRow(`SELECT filepath FROM segments WHERE id=?`, id).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if status, _, _, message := offloadRowState(t, f.s.DB, id); status != "verified" {
			t.Errorf("segment %d (file present: %v) is %s: %q", id, exists(path), status, message)
		}
	}
}

// planQuerier keeps the last single-row query, to ask for its plan.
type planQuerier struct {
	*sql.DB
	query string
	args  []any
}

func (q *planQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	q.query, q.args = query, args
	return q.DB.QueryRowContext(ctx, query, args...)
}

// Kept deletion records are never pruned. Looking one up by its object, for
// every object a re-index lists and for every local removal, must not read
// them all, also in a database of an earlier version.
func TestRemoteDeletionsAreFoundByIndex(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for i, name := range []string{"new database", "database of an earlier version", "opened again"} {
		db, err := OpenDatabase(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		q := &planQuerier{DB: db}
		s := &Server{DB: db, Offload: &OffloadConfig{Destination: "s3"}}
		for lookup, run := range map[string]func() error{
			"re-index": func() error { _, err := s.reindexKnown(ctx, q, "segments/x", 1, "x"); return err },
			"removal":  func() error { _, _, err := offloadDeletionSnapshot(ctx, q, "segments/x"); return err },
		} {
			if err := run(); err != nil {
				t.Fatal(err)
			}
			rows, err := db.Query("EXPLAIN QUERY PLAN "+q.query, q.args...)
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, detail)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				t.Fatal(err)
			}
			if all := strings.Join(plan, "; "); !strings.Contains(all, "idx_go_offload_remote_key (object_key=?") {
				t.Errorf("%s: the %s lookup does not search by object: %s", name, lookup, all)
			}
		}
		if i == 0 {
			if _, err := db.Exec(`DROP INDEX IF EXISTS idx_go_offload_remote_key`); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// While the recordings volume is detached, segments that become due for
// removal turn remote-only. When it is back, their local copies are removed
// like downloaded ones, unless they differ from the remote copy.
func TestOffloadRemovesCopiesThatReturnWithTheirVolume(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			f := offloadServer(t, "s3")
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			id, path := addOffloadSegment(t, f.s, start, []byte("audio"), false)
			changedID, changed := addOffloadSegment(t, f.s, start.Add(5*time.Minute), []byte("other"), false)
			passOffload(t, f.s)
			f.s.Offload.DeleteLocal = true
			aside := f.s.Recordings + "-aside"
			if err := os.Rename(f.s.Recordings, aside); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(f.s.Recordings, 0700); err != nil {
				t.Fatal(err)
			}
			passOffload(t, f.s)
			for _, id := range []int64{id, changedID} {
				if status, local, _, _ := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" {
					t.Fatalf("segment %d without the volume: %s %s", id, status, local)
				}
			}
			if err := os.Remove(f.s.Recordings); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(aside, f.s.Recordings); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(changed, []byte("OTHER"), 0600); err != nil {
				t.Fatal(err)
			}
			if restart {
				f.s.offload = offloadMemory{}
			} else {
				*f.now = f.now.Add(25 * time.Hour)
			}
			passOffload(t, f.s)
			if _, local, _, _ := offloadRowState(t, f.s.DB, id); local != "hydrated" || !exists(path) {
				t.Errorf("with the volume: %s, file exists: %t", local, exists(path))
			}
			*f.now = f.now.Add(2 * time.Hour)
			passOffload(t, f.s)
			if status, local, _, message := offloadRowState(t, f.s.DB, id); status != "verified" || local != "removed" || exists(path) {
				t.Errorf("two hours later: %s %s %q, file exists: %t", status, local, message, exists(path))
			}
			if code, body := rawGet(t, f.s, fmt.Sprintf("/api/timeshift/segment/%d", id), ""); code != http.StatusOK || body != "audio" {
				t.Errorf("the segment does not play: %d %s", code, body)
			}
			if status, local, _, _ := offloadRowState(t, f.s.DB, changedID); status != "verified" || local != "removed" || !exists(changed) {
				t.Errorf("a changed file: %s %s, file exists: %t", status, local, exists(changed))
			}
		})
	}
}

// A pass takes back at most limit copies, because each is evicted with a
// download of its remote copy; the next pass goes on.
func TestOffloadTakesBackCopiesInBatches(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	for i := range 3 {
		addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 5*i, 0, 0, time.UTC), []byte("audio"), false)
	}
	passOffload(t, f.s)
	f.s.offload = offloadMemory{}
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removed'`); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 3} {
		if err := f.s.reclaimLocalCopies(ctx, 2); err != nil {
			t.Fatal(err)
		}
		if n := count(t, f.s, `SELECT count(*) FROM go_segment_offloads WHERE local_state='hydrated'`); n != want {
			t.Fatalf("%d copies taken back, want %d", n, want)
		}
	}
}

// A re-index requested while another one fails does not inherit its
// back-off: it runs in the next pass, from its own first day.
func TestReindexRequestedDuringFailingReindexRunsNext(t *testing.T) {
	f := offloadServer(t, "s3")
	ctx := context.Background()
	if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{"from_day":"2026-02-20"}`); code != http.StatusAccepted {
		t.Fatalf("request: %d %v", code, out)
	}
	f.s.Offload.Store = &listHookStore{f.s.Offload.Store, func() {
		if code, out := f.call(t, "admin", http.MethodPost, "/api/offload/reindex", `{"from_day":"2026-02-01"}`); code != http.StatusAccepted {
			t.Errorf("request during the re-index: %d %v", code, out)
		}
		f.s3.FailNext(http.MethodGet, http.StatusForbidden, "AccessDenied")
	}}
	if err := f.s.OffloadPass(ctx); err == nil {
		t.Fatal("the failed listing was not reported")
	}
	for key, want := range map[string]string{"reindex_pending": "1", "reindex_from_day": "2026-02-01", "reindex_attempts": "0", "reindex_next_at": ""} {
		if got, err := getMeta(ctx, f.s.DB, key); err != nil || got != want {
			t.Errorf("after the failure: %s=%q, want %q: %v", key, got, want, err)
		}
	}
	passOffload(t, f.s)
	if pending, err := getMeta(ctx, f.s.DB, "reindex_pending"); err != nil || pending != "0" {
		t.Errorf("the newer request did not run in the next pass: pending %q %v", pending, err)
	}
}

// lostOffloadedSegment adds a finalized segment that is stored only at the
// offload destination and whose object there is gone.
func lostOffloadedSegment(t *testing.T, f *destFixture) int64 {
	t.Helper()
	id, path := addOffloadSegment(t, f.s, f.now.Add(-3*time.Hour), []byte(strings.Repeat("segment audio ", 100)), false)
	passOffload(t, f.s)
	status, _, key, message := offloadRowState(t, f.s.DB, id)
	if status != "verified" {
		t.Fatalf("fixture: offload %s %s", status, message)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='removed' WHERE segment_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Offload.Store.Delete(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUnreachableOffloadedSegmentDoesNotBlockArchiveQueue(t *testing.T) {
	f := offloadServer(t, "s3")
	fake := newUpdatingArchive()
	f.s.Archive = fake
	lostOffloadedSegment(t, f)
	details := `"title":"t","description":"d","rights_confirmed":true}`
	if code, out := f.call(t, "admin", http.MethodPost, "/api/segments/1/publish", `{"item_id":"item-seg",`+details); code != http.StatusAccepted {
		t.Fatalf("publish segment: %d %v", code, out)
	}
	time.Sleep(5 * time.Millisecond)
	if code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/publish", `{"item_id":"item-clip",`+details); code != http.StatusAccepted {
		t.Fatalf("publish clip: %d %v", code, out)
	}
	*f.now = time.Now().UTC().Add(time.Minute)
	var last error
	for i := 0; i < 60; i++ {
		if err := f.s.processArchiveUpload(context.Background()); err != nil {
			last = err
		}
		*f.now = f.now.Add(time.Minute)
	}
	var segment, message, clip string
	if err := f.s.DB.QueryRow(`SELECT status,error FROM go_archive_segment_jobs`).Scan(&segment, &message); err != nil {
		t.Fatal(err)
	}
	if err := f.s.DB.QueryRow(`SELECT status FROM go_archive_jobs`).Scan(&clip); err != nil {
		t.Fatal(err)
	}
	if clip != "verified" {
		t.Errorf("the clip behind the unreachable segment is %q after an hour (%d uploads); last error: %v", clip, fake.uploadCount(), last)
	}
	if message == "" {
		t.Errorf("the segment job is %q without any message for the operator", segment)
	}
}

func TestUnreachableOffloadedSegmentDoesNotBlockStagedVerification(t *testing.T) {
	f := offloadServer(t, "s3")
	fake := newUpdatingArchive()
	f.s.Archive = fake
	details := `"title":"t","description":"d","rights_confirmed":true}`
	if code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/publish", `{"item_id":"item-clip",`+details); code != http.StatusAccepted {
		t.Fatalf("publish clip: %d %v", code, out)
	}
	if err := f.s.processArchiveUpload(context.Background()); err != nil || fake.uploadCount() != 1 {
		t.Fatalf("fixture: %d uploads, %v", fake.uploadCount(), err)
	}
	lostOffloadedSegment(t, f)
	if code, out := f.call(t, "admin", http.MethodPost, "/api/segments/1/publish", `{"item_id":"item-seg",`+details); code != http.StatusAccepted {
		t.Fatalf("publish segment: %d %v", code, out)
	}
	for i := 0; i < 60; i++ {
		*f.now = f.now.Add(time.Minute)
		_ = f.s.processArchiveUpload(context.Background())
	}
	var clip string
	if err := f.s.DB.QueryRow(`SELECT status FROM go_archive_jobs`).Scan(&clip); err != nil {
		t.Fatal(err)
	}
	if clip != "verified" {
		t.Fatalf("the clip was uploaded, but is still %q after an hour", clip)
	}
}

func TestUnreachableOffloadedSegmentDoesNotBlockPrivateCopies(t *testing.T) {
	f := offloadServer(t, "s3")
	// With the default limits a second copy runs beside the stuck one.
	f.s.Limits = limits.New(limits.Defaults())
	lostOffloadedSegment(t, f)
	if code, out := f.call(t, "admin", http.MethodPost, "/api/segments/1/send", `{"destination":"ftp"}`); code != http.StatusAccepted {
		t.Fatalf("send segment: %d %v", code, out)
	}
	*f.now = f.now.Add(time.Minute)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move clip: %d %v", code, out)
	}
	id := out["id"].(string)
	var last error
	for i := 0; i < 5; i++ {
		if err := f.s.destinationPass(context.Background()); err != nil {
			last = err
		}
		*f.now = f.now.Add(time.Hour)
	}
	var segment, message string
	var attempts int
	if err := f.s.DB.QueryRow(`SELECT status,error,attempts FROM go_destination_uploads WHERE source_kind='segment'`).Scan(&segment, &message, &attempts); err != nil {
		t.Fatal(err)
	}
	status, local, _, _ := copyState(t, f.s.DB, id)
	if status != "verified" || local != "removed" {
		t.Errorf("the clip move is %s with the local file %s after 5 passes; last error: %v", status, local, last)
	}
	if message == "" || attempts == 0 {
		t.Errorf("the segment copy is %q with %d attempts and message %q: it is retried on every pass and never reported", segment, attempts, message)
	}
}

// A queued copy of a segment that can no longer be downloaded from the
// offload destination is reported and retried with a back-off. The other
// copies, and the restore of a moved clip, go on meanwhile.
func TestUndownloadableSegmentCopyIsReportedAndDoesNotHoldRestores(t *testing.T) {
	f := offloadServer(t, "ftp")
	s := f.s
	ctx := context.Background()
	// The clip was moved to S3: only the remote copy is left.
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move clip: %d %v", code, out)
	}
	clip := out["id"].(string)
	for i := 0; i < 3; i++ {
		f.pass(t)
	}
	if status, local, _, message := copyState(t, s.DB, clip); status != "verified" || local != "removed" {
		t.Fatalf("fixture: clip %s %s %s", status, local, message)
	}
	// A segment is stored only at the FTP destination, which is then removed
	// from the settings.
	id, path := addOffloadSegment(t, s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), bytes.Repeat([]byte("audio "), 100), false)
	s.Offload.DeleteLocal = true
	passOffload(t, s)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("fixture: the segment is still local: %v", err)
	}
	s.Offload = nil
	delete(s.Destinations, "ftp")
	if code, out = f.call(t, "admin", http.MethodPost, fmt.Sprintf("/api/segments/%d/send", id), `{"destination":"s3"}`); code != http.StatusAccepted {
		t.Fatalf("send segment: %d %v", code, out)
	}
	segment := out["id"].(string)
	if code, out = f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+clip+"/restore", `{}`); code != http.StatusAccepted {
		t.Fatalf("restore clip: %d %v", code, out)
	}
	var last error
	for i := 0; i < 5; i++ {
		last = s.destinationPass(ctx)
		*f.now = f.now.Add(time.Minute)
	}
	if _, local, _, _ := copyState(t, s.DB, clip); local != "kept" {
		t.Errorf("the clip's local copy is %q after 5 passes; last error: %v", local, last)
	}
	var status, message, next string
	var attempts int
	if err := s.DB.QueryRow(`SELECT status,error,attempts,next_attempt_at FROM go_destination_uploads WHERE id=?`, segment).
		Scan(&status, &message, &attempts, &next); err != nil {
		t.Fatal(err)
	}
	if message == "" || attempts == 0 || next == "" {
		t.Errorf("the segment copy is %q with %d attempts, message %q and next attempt %q", status, attempts, message, next)
	}
	for i := 0; i < 60; i++ {
		_ = s.destinationPass(ctx)
		*f.now = f.now.Add(time.Hour)
	}
	if status, _, _, message := copyState(t, s.DB, segment); status != "failed" || message == "" {
		t.Errorf("after two and a half days the segment copy is %q with message %q", status, message)
	}
}

// A private copy that is given up says why, in Hungarian too, but no longer
// that it is tried again.
func TestPrivateCopyThatIsGivenUpDoesNotPromiseARetry(t *testing.T) {
	f := offloadServer(t, "s3")
	lostOffloadedSegment(t, f)
	if code, out := f.call(t, "admin", http.MethodPost, "/api/segments/1/send", `{"destination":"ftp"}`); code != http.StatusAccepted {
		t.Fatalf("send segment: %d %v", code, out)
	}
	state := func() (status, message string, attempts int) {
		t.Helper()
		if err := f.s.DB.QueryRow(`SELECT status,error,attempts FROM go_destination_uploads WHERE source_kind='segment'`).Scan(&status, &message, &attempts); err != nil {
			t.Fatal(err)
		}
		return
	}
	for i := 0; i < 2*maxCopyAttempts; i++ {
		*f.now = f.now.Add(7 * time.Hour)
		_ = f.s.destinationPass(context.Background())
		status, message, attempts := state()
		if attempts == 0 || message == "" {
			t.Fatalf("pass %d: %s %q after %d attempts", i, status, message, attempts)
		}
		if strings.Contains(message, "retrying") != (status == "pending") {
			t.Errorf("after %d attempts the copy is %s %q", attempts, status, message)
		}
	}
	status, message, _ := state()
	if status != "failed" || i18n.T(i18n.Hungarian, message) == message {
		t.Errorf("at last the copy is %s %q", status, message)
	}
}

// Every message of a destination that promises a retry has a Hungarian form
// without that promise.
func TestGivenUpCopyMessagesAreTranslated(t *testing.T) {
	for message := range i18n.Dictionary(i18n.Hungarian) {
		base, retried := strings.CutSuffix(message, "; retrying")
		if retried && (strings.Contains(message, "FTP") || strings.Contains(message, "storage service")) && i18n.T(i18n.Hungarian, base) == base {
			t.Errorf("no translation of %q", base)
		}
	}
}

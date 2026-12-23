package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
)

var manageNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// manageServer has an admin with adminPassword, a viewer, and two stations
// (1 radio, 2 other) with real recordings and exports folders.
func manageServer(t *testing.T) *Server {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(ctx, db, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES
		(1,'Radio','radio','https://radio.example/live',5,'x'),(2,'Other','other','https://other.example/live',5,'x')`); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := db.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role); err != nil {
		t.Fatal(err)
	}
	s := New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
	for _, d := range []string{s.Recordings, s.Exports} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	s.Now = func() time.Time { return manageNow }
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 99, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s
}

// addSegment writes a 1000-byte segment file and its finalized row.
func addManagedSegment(t *testing.T, s *Server, station int64, slug, run, name string, start time.Time) (int64, string) {
	t.Helper()
	dir := filepath.Join(s.Recordings, slug, run)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.Repeat(name[:1], 1000)), 0600); err != nil {
		t.Fatal(err)
	}
	end := start.Add(5 * time.Minute)
	result, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		VALUES (?,?,?,?,?,300,1000,'completed','x')`, station, name, path, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	info, _ := os.Stat(path)
	if _, err := s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`, id, info.Size(), info.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	return id, path
}

// drainOps runs the management worker until no job is pending; delays are
// skipped.
func drainOps(t *testing.T, s *Server) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if _, err := s.DB.Exec(`UPDATE go_manage_ops SET not_before='' WHERE status='pending'`); err != nil {
			t.Fatal(err)
		}
		if err := s.managementPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		var pending int
		s.DB.QueryRow(`SELECT count(*) FROM go_manage_ops WHERE status IN ('pending','running')`).Scan(&pending)
		if pending == 0 {
			return
		}
	}
	t.Fatal("jobs did not finish")
}

func opState(t *testing.T, s *Server, id string) (string, string, string) {
	t.Helper()
	var status, phase, message string
	if err := s.DB.QueryRow(`SELECT status,phase,error FROM go_manage_ops WHERE id=?`, id).Scan(&status, &phase, &message); err != nil {
		t.Fatal(err)
	}
	return status, phase, message
}

func count(t *testing.T, s *Server, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestManagementColumnsMigrateOldDatabases(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	// Rebuild the two tables as an older release created them.
	for _, statement := range []string{
		`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'R','r','https://r.example','x')`,
		`DROP TABLE go_retention_deletions`,
		`CREATE TABLE go_retention_deletions (id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL, filepath TEXT NOT NULL,
			start_time TEXT NOT NULL, end_time TEXT NOT NULL, size_bytes INTEGER NOT NULL DEFAULT 0, deleted_at TEXT NOT NULL, file_removed INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,deleted_at,file_removed) VALUES(1,'/x','a','b','c',1)`,
		`DROP TABLE go_daily_archive_days`,
		`CREATE TABLE go_daily_archive_days (station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE, day TEXT NOT NULL,
			status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', item_id TEXT NOT NULL DEFAULT '', recorded_seconds REAL NOT NULL DEFAULT 0,
			gap_count INTEGER NOT NULL DEFAULT 0, gap_seconds REAL NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY(station_id,day))`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','verified','x','x')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	db.Close()
	for i := 0; i < 2; i++ {
		db, err = OpenDatabase(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		var reason, op, override, status string
		if err := db.QueryRow(`SELECT reason,op_id FROM go_retention_deletions`).Scan(&reason, &op); err != nil || reason != "retention" || op != "" {
			t.Fatalf("tombstone: %q %q %v", reason, op, err)
		}
		if err := db.QueryRow(`SELECT title_override,status FROM go_daily_archive_days`).Scan(&override, &status); err != nil || override != "" || status != "verified" {
			t.Fatalf("day: %q %q %v", override, status, err)
		}
		for _, table := range []string{"go_manage_ops", "go_station_maintenance", "go_audit_log"} {
			if ok, err := tableExists(ctx, db, table); err != nil || !ok {
				t.Fatalf("%s missing", table)
			}
		}
		db.Close()
	}
}

func TestAuditLogIsAdminOnlyPagedAndRejectsSecrets(t *testing.T) {
	s := manageServer(t)
	ctx := context.Background()
	if err := writeAudit(ctx, s.DB, manageNow, auditEntry{Action: "x", ObjectKind: "y", ObjectID: "1", Outcome: "completed",
		Details: map[string]any{"Password": "x"}}); err == nil {
		t.Fatal("a password key was accepted")
	}
	for i := 0; i < 5; i++ {
		if err := writeAudit(ctx, s.DB, manageNow, auditEntry{Action: "clip.rename", ObjectKind: "clip", ObjectID: "go-x", Outcome: "completed"}); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := epgCall(t, s, "viewer", http.MethodGet, "/api/audit", ""); code != http.StatusForbidden {
		t.Fatalf("viewer: %d", code)
	}
	code, out := epgCall(t, s, "admin", http.MethodGet, "/api/audit?limit=3", "")
	if code != http.StatusOK || len(out["entries"].([]any)) != 3 || out["next_before"] == nil {
		t.Fatalf("first page: %d %v", code, out)
	}
	next := int(out["next_before"].(float64))
	code, out = epgCall(t, s, "admin", http.MethodGet, "/api/audit?limit=3&before="+strconv.Itoa(next), "")
	if code != http.StatusOK || len(out["entries"].([]any)) != 2 || out["next_before"] != nil {
		t.Fatalf("second page: %d %v", code, out)
	}
}

func TestRetentionPassWritesSystemAuditRow(t *testing.T) {
	f := newRetentionFixture(t)
	f.s.RetentionDelete = true
	f.enable(t)
	id, path := f.segment(t, "segment-old.mp3", 40)
	f.verifiedOffload(t, id, path)
	f.pass(t)
	var actor, details string
	if err := f.s.DB.QueryRow(`SELECT actor_kind,details FROM go_audit_log WHERE action='retention.delete'`).Scan(&actor, &details); err != nil {
		t.Fatal(err)
	}
	if actor != "system" || !strings.Contains(details, `"deleted":1`) || !strings.Contains(details, `"local_only":true`) {
		t.Fatalf("audit: %s %s", actor, details)
	}
}

// clipFixture makes a completed clip with a file, an artifact and a share.
func clipFixture(t *testing.T, s *Server, id, status string) string {
	t.Helper()
	path := filepath.Join(s.Exports, id+".mp3")
	if err := os.WriteFile(path, []byte("clip"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		VALUES(?,1,'Morning','2026-12-01T06:00:00Z','2026-12-01T07:00:00Z','mp3',?,'morning.mp3',4,?,'2026-12-01T08:00:00Z')`, id, path, status); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_export_artifacts(job_id,sha256,size_bytes) VALUES(?,'x',4)`, id); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := insertShare(context.Background(), s.DB, "share_tokens", id, time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClipRenameForcesTheExtension(t *testing.T) {
	s := manageServer(t)
	clipFixture(t, s, "go-clip1", "completed")
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/rename", `{"title":"Morning show","filename":"morning-show.ogg"}`)
	if code != http.StatusOK || out["output_filename"] != "morning-show.ogg.mp3" || out["title"] != "Morning show" {
		t.Fatalf("rename: %d %v", code, out)
	}
	code, out = epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/rename", `{"filename":"morning-show"}`)
	if code != http.StatusOK || out["output_filename"] != "morning-show.mp3" {
		t.Fatalf("rename: %d %v", code, out)
	}
	for _, bad := range []string{`{"filename":"a/b"}`, `{"filename":"../x"}`, `{"filename":".hidden"}`, `{"filename":""}`} {
		if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/rename", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/exports/go-clip1/download", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if !strings.Contains(w.Header().Get("Content-Disposition"), "morning-show.mp3") {
		t.Fatalf("download name: %q", w.Header().Get("Content-Disposition"))
	}
	if count(t, s, `SELECT count(*) FROM go_audit_log WHERE action='clip.rename'`) != 2 {
		t.Fatal("rename not audited")
	}
}

func TestClipDeleteNeedsPasswordAndKeepsATombstone(t *testing.T) {
	s := manageServer(t)
	path := clipFixture(t, s, "go-clip1", "completed")
	for _, body := range []string{`{}`, `{"password":"wrong"}`} {
		if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/delete", body); code != http.StatusForbidden {
			t.Fatalf("%s: %d", body, code)
		}
	}
	if !exists(path) {
		t.Fatal("file removed without the password")
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/delete", `{"password":"`+adminPassword+`"}`)
	if code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if exists(path) || count(t, s, `SELECT count(*) FROM share_tokens`) != 0 || count(t, s, `SELECT count(*) FROM go_export_artifacts`) != 0 ||
		count(t, s, `SELECT count(*) FROM export_jobs WHERE id='go-clip1' AND status='deleted' AND file_size=0`) != 1 {
		t.Fatal("clip not deleted completely")
	}
	_, list := epgCall(t, s, "admin", http.MethodGet, "/api/exports", "")
	if len(list["jobs"].([]any)) != 0 {
		t.Fatalf("deleted clip listed: %v", list)
	}
	var outcomes string
	s.DB.QueryRow(`SELECT group_concat(outcome) FROM (SELECT outcome FROM go_audit_log WHERE action='clip.delete' ORDER BY id)`).Scan(&outcomes)
	if outcomes != "requested,confirmed,completed" {
		t.Fatalf("audit: %s", outcomes)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-clip1/delete", `{"password":"`+adminPassword+`"}`); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
}

func TestClipDeleteRefusesBusyClips(t *testing.T) {
	s := manageServer(t)
	clipFixture(t, s, "go-run", "running")
	clipFixture(t, s, "go-staged", "completed")
	if _, err := s.DB.Exec(`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('j1','go-staged','item','f.mp3','t','d','staged','x','x')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"go-run", "go-staged"} {
		if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/exports/"+id+"/delete", `{"password":"`+adminPassword+`"}`); code != http.StatusConflict {
			t.Errorf("%s: %d", id, code)
		}
	}
}

func TestPendingClipDeleteIsNotMadeAndCrashResumes(t *testing.T) {
	s := manageServer(t)
	path := clipFixture(t, s, "go-pend", "pending")
	// The worker is busy: the delete is queued.
	s.opMu.Lock()
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/exports/go-pend/delete", `{"password":"`+adminPassword+`"}`)
	s.opMu.Unlock()
	if code != http.StatusAccepted || out["status"] != "queued" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if err := s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, s, `SELECT count(*) FROM export_jobs WHERE id='go-pend' AND status='deleting'`) != 1 {
		t.Fatal("the export worker claimed a clip being deleted")
	}
	// A crash left the job running: RunManagement resumes it.
	s.DB.Exec(`UPDATE go_manage_ops SET status='running'`)
	ctx, cancel := context.WithCancel(context.Background())
	s.managePoll = 10 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- s.RunManagement(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for count(t, s, `SELECT count(*) FROM export_jobs WHERE status='deleted'`) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if exists(path) || count(t, s, `SELECT count(*) FROM export_jobs WHERE id='go-pend' AND status='deleted'`) != 1 {
		t.Fatal("the resumed job did not delete the clip")
	}
}

func TestRangeDeleteKeepsPartialProtectedAndMissing(t *testing.T) {
	s := manageServer(t)
	base := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	var ids []int64
	var paths []string
	for i := 0; i < 6; i++ {
		id, path := addManagedSegment(t, s, 1, "radio", "run-1", "segment-"+strconv.Itoa(i)+".mp3", base.Add(time.Duration(i)*5*time.Minute))
		ids, paths = append(ids, id), append(paths, path)
	}
	// Segment 1 is published, segment 2 is needed by a pending clip,
	// segment 3 has no file.
	s.DB.Exec(`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('s1',?,'item','f','t','d','verified','x','x')`, ids[1])
	s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-p',1,?,?,'pending','x')`,
		base.Add(11*time.Minute).Format(time.RFC3339), base.Add(12*time.Minute).Format(time.RFC3339))
	os.Remove(paths[3])
	// The range starts inside segment 0 (partial) and ends after segment 4;
	// segment 5 is outside.
	start, end := base.Add(time.Minute).Format(time.RFC3339), base.Add(25*time.Minute).Format(time.RFC3339)
	code, preview := epgCall(t, s, "admin", http.MethodPost, "/api/manage/preview",
		`{"kind":"range-delete","station_id":1,"start":"`+start+`","end":"`+end+`"}`)
	if code != http.StatusOK || preview["candidates"].(float64) != 1 || preview["partial"].(float64) != 1 || preview["missing_files"].(float64) != 1 ||
		preview["protected"].(float64) != 2 {
		t.Fatalf("preview: %d %v", code, preview)
	}
	by := preview["protected_by"].(map[string]any)
	if by["published"].(float64) != 1 || by["export"].(float64) != 1 {
		t.Fatalf("protected by: %v", by)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/delete",
		`{"station_id":1,"start":"`+start+`","end":"`+end+`","password":"wrong"}`); code != http.StatusForbidden {
		t.Fatalf("wrong password: %d", code)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/delete",
		`{"station_id":1,"start":"`+start+`","end":"`+end+`","password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	op := out["op_id"].(string)
	drainOps(t, s)
	if status, _, message := opState(t, s, op); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	for i, want := range []bool{true, true, true, false, false, true} {
		if exists(paths[i]) != want {
			t.Errorf("segment %d exists=%v", i, !want)
		}
	}
	if count(t, s, `SELECT count(*) FROM segments WHERE id=?`, ids[3]) != 1 {
		t.Fatal("a missing file's row was deleted")
	}
	if count(t, s, `SELECT count(*) FROM go_retention_deletions WHERE reason='manual' AND op_id=? AND file_removed=1`, op) != 1 {
		t.Fatal("tombstone")
	}
	// Nothing left: a second request is refused with the preview.
	code, out = epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/delete",
		`{"station_id":1,"start":"`+start+`","end":"`+end+`","password":"`+adminPassword+`"}`)
	if code != http.StatusConflict || out["detail"] != "Nothing in this range can be deleted" {
		t.Fatalf("second: %d %v", code, out)
	}
}

func TestRangeDeleteFinishesAfterACrashBeforeUnlink(t *testing.T) {
	s := manageServer(t)
	base := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	_, path := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", base)
	plan, _, err := s.rangeCandidates(context.Background(), s.DB, 1, base, base.Add(time.Hour), false)
	if err != nil || len(plan.Candidates) != 1 {
		t.Fatal(plan, err)
	}
	// Commit the deletion but fail the removal (a read-only folder).
	os.Chmod(filepath.Dir(path), 0500)
	_, _, err = s.deleteBatch(context.Background(), 1, plan.Candidates, "manual", "op-x")
	os.Chmod(filepath.Dir(path), 0700)
	if os.Geteuid() != 0 && err == nil {
		t.Fatal("removal did not fail")
	}
	if err := s.finishTombstones(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(path) || count(t, s, `SELECT count(*) FROM go_retention_deletions WHERE file_removed=1 AND reason='manual'`) != 1 {
		t.Fatal("finishTombstones did not complete the deletion")
	}
}

func TestReassignMovesFilesRowsAndMetadata(t *testing.T) {
	s := manageServer(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	id0, p0 := addManagedSegment(t, s, 1, "radio", "run-1", "segment-0.mp3", base)
	id1, p1 := addManagedSegment(t, s, 1, "radio", "run-1", "salvaged-1.mp3", base.Add(5*time.Minute))
	s.DB.Exec(`INSERT INTO go_salvaged_segments(segment_id,reason,created_at) VALUES(?,'x','x')`, id1)
	original := filepath.Join(filepath.Dir(p1), "segment-1.mp3")
	os.WriteFile(original, []byte("original"), 0600)
	id2, p2 := addManagedSegment(t, s, 1, "radio", "run-1", "segment-2.mp3", base.Add(10*time.Minute))
	s.DB.Exec(`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('s1',?,'item','f','t','d','verified','x','x')`, id2)
	// Track history: one title inside, one outside; one coverage row spans
	// the whole morning.
	for _, at := range []time.Time{base.Add(time.Minute), base.Add(30 * time.Minute)} {
		s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'t',?,?,'x')`,
			at.Format(time.RFC3339), epochSeconds(at))
	}
	s.DB.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`, epochSeconds(base.Add(-time.Hour)), epochSeconds(base.Add(time.Hour)))
	// Force the copy fallback.
	linkFile = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EXDEV} }
	defer func() { linkFile = os.Link }()
	start, end := base.Format(time.RFC3339), base.Add(15*time.Minute).Format(time.RFC3339)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/reassign",
		`{"station_id":1,"target_station_id":2,"start":"`+start+`","end":"`+end+`","move_metadata":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("reassign: %d %v", code, out)
	}
	op := out["op_id"].(string)
	drainOps(t, s)
	if status, _, message := opState(t, s, op); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	var station int64
	var path string
	s.DB.QueryRow(`SELECT station_id,filepath FROM segments WHERE id=?`, id0).Scan(&station, &path)
	want := filepath.Join(s.Recordings, "other", "moved-"+opShort(op), "run-1", "segment-0.mp3")
	if station != 2 || path != want || exists(p0) || !exists(want) {
		t.Fatalf("segment 0: %d %s", station, path)
	}
	info, _ := os.Stat(want)
	var size, mtime int64
	s.DB.QueryRow(`SELECT size_bytes,mtime_ns FROM go_finalized_segments WHERE segment_id=?`, id0).Scan(&size, &mtime)
	if size != info.Size() || mtime != info.ModTime().UnixNano() {
		t.Fatal("finalized size/mtime not kept")
	}
	if exists(original) || !exists(filepath.Join(filepath.Dir(want), "segment-1.mp3")) || exists(p1) {
		t.Fatal("the salvaged original did not move with its copy")
	}
	if !exists(p2) || count(t, s, `SELECT count(*) FROM segments WHERE id=? AND station_id=1`, id2) != 1 {
		t.Fatal("a published segment was moved")
	}
	if count(t, s, `SELECT count(*) FROM go_retention_deletions WHERE reason='moved' AND file_removed=1`) != 3 {
		t.Fatal("moved tombstones")
	}
	if count(t, s, `SELECT count(*) FROM metadata_logs WHERE station_id=2`) != 1 || count(t, s, `SELECT count(*) FROM metadata_logs WHERE station_id=1`) != 1 {
		t.Fatal("track history not moved for the moved interval only")
	}
	var a, b float64
	s.DB.QueryRow(`SELECT start_epoch,end_epoch FROM go_metadata_coverage WHERE station_id=2`).Scan(&a, &b)
	if a != epochSeconds(base) || b != epochSeconds(base.Add(10*time.Minute)) || count(t, s, `SELECT count(*) FROM go_metadata_coverage WHERE station_id=1`) != 2 {
		t.Fatalf("coverage split: %v %v", a, b)
	}
	// The freed bytes leave out moved files.
	_, report := epgCall(t, s, "admin", http.MethodGet, "/api/retention", "")
	if report["deleted_files"].(float64) != 0 {
		t.Fatalf("retention report counts moves: %v", report["deleted_files"])
	}
	// Running the job again changes nothing.
	s.DB.Exec(`UPDATE go_manage_ops SET status='pending',phase='segments' WHERE id=?`, op)
	drainOps(t, s)
	if count(t, s, `SELECT count(*) FROM segments WHERE station_id=2`) != 2 {
		t.Fatal("repeat changed the result")
	}
	_ = ctx
}

func TestLinkOrCopyRefusesDifferentExistingTarget(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(src, []byte("one"), 0600)
	os.WriteFile(dst, []byte("two"), 0600)
	if err := linkOrCopy(src, dst); err == nil {
		t.Fatal("a different target was accepted")
	}
	if data, _ := os.ReadFile(src); string(data) != "one" {
		t.Fatal("source changed")
	}
}

func TestStationRenameMovesFoldersAndResumes(t *testing.T) {
	for _, crashAfter := range []string{"", "maintenance", "wait", "renaming", "recordings-dir"} {
		t.Run("after "+crashAfter, func(t *testing.T) {
			s := manageServer(t)
			rec := &fakeRecorder{state: "recording"}
			s.Recorders = rec
			_, path := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
			_, sibling := addManagedSegment(t, s, 2, "radio-x", "run-1", "segment-b.mp3", manageNow.Add(-time.Hour))
			daily := filepath.Join(s.Exports, "daily", "radio")
			os.MkdirAll(daily, 0700)
			dayFile := filepath.Join(daily, "radio-20261201.mp3")
			os.WriteFile(dayFile, []byte("day"), 0600)
			s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','local','x','x')`)
			s.DB.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
				VALUES('f1',1,'2026-12-01','audio','radio-20261201.mp3',?,'x',3,'local','x','x')`, dayFile)
			s.DB.Exec(`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,deleted_at,file_removed) VALUES(1,?,'a','b','c',1)`,
				filepath.Join(s.Recordings, "radio", "run-0", "old.mp3"))
			code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"name":"Radio One","slug":"radio-one"}`)
			if code != http.StatusAccepted {
				t.Fatalf("rename: %d %v", code, out)
			}
			op := out["op_id"].(string)
			if crashAfter != "" {
				// The state a crash right after that phase leaves behind.
				s.DB.Exec(`INSERT INTO go_station_maintenance(station_id,op_id,since) VALUES(1,?,'x')`, op)
				s.DB.Exec(`UPDATE go_manage_ops SET status='running',phase=? WHERE id=?`, crashAfter, op)
				if crashAfter == "renaming" || crashAfter == "recordings-dir" {
					if err := os.Rename(filepath.Join(s.Recordings, "radio"), filepath.Join(s.Recordings, "radio-one")); err != nil {
						t.Fatal(err)
					}
				}
				s.DB.Exec(`UPDATE go_manage_ops SET status='pending' WHERE status='running'`)
				// While in maintenance the recorder is not started.
				rec.state = "stopped"
				s.DB.Exec(`INSERT INTO go_station_intents(station_id,desired) VALUES(1,1) ON CONFLICT DO NOTHING`)
				starts := rec.starts
				if err := s.reconcileRecorderIntents(context.Background()); err != nil {
					t.Fatal(err)
				}
				if rec.starts != starts {
					t.Fatal("a station in maintenance was started")
				}
			}
			drainOps(t, s)
			if status, _, message := opState(t, s, op); status != "completed" {
				t.Fatalf("op: %s %s", status, message)
			}
			var name, slug, stored, dayPath, tomb string
			s.DB.QueryRow(`SELECT name,slug FROM stations WHERE id=1`).Scan(&name, &slug)
			s.DB.QueryRow(`SELECT filepath FROM segments WHERE station_id=1`).Scan(&stored)
			s.DB.QueryRow(`SELECT path FROM go_daily_archive_files`).Scan(&dayPath)
			s.DB.QueryRow(`SELECT filepath FROM go_retention_deletions`).Scan(&tomb)
			newPath := filepath.Join(s.Recordings, "radio-one", "run-1", "segment-a.mp3")
			if name != "Radio One" || slug != "radio-one" || stored != newPath || !exists(newPath) || exists(path) ||
				dayPath != filepath.Join(s.Exports, "daily", "radio-one", "radio-20261201.mp3") || !exists(dayPath) ||
				!strings.Contains(tomb, "/radio-one/run-0/") {
				t.Fatalf("after rename: %s %s %s %s %s", name, slug, stored, dayPath, tomb)
			}
			if !exists(sibling) || count(t, s, `SELECT count(*) FROM go_station_maintenance`) != 0 {
				t.Fatal("sibling folder touched or maintenance left")
			}
		})
	}
}

func TestStationRenameRefusals(t *testing.T) {
	s := manageServer(t)
	s.DeclaredSlugs = map[string]bool{"other": true}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/2/rename", `{"slug":"new"}`); code != http.StatusConflict {
		t.Fatalf("declared: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"other"}`); code != http.StatusConflict {
		t.Fatalf("duplicate: %d", code)
	}
	os.MkdirAll(filepath.Join(s.Recordings, "taken"), 0700)
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"taken"}`); code != http.StatusConflict {
		t.Fatalf("folder exists: %d", code)
	}
	s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,status,created_at) VALUES(1,'x','/legacy/radio/x.mp3','2026-01-01T00:00:00Z','completed','x')`)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"free"}`)
	if code != http.StatusConflict || !strings.Contains(out["detail"].(string), "outside the station folder") {
		t.Fatalf("legacy: %d %v", code, out)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"name":"Just a name"}`); code != http.StatusOK {
		t.Fatalf("name only: %d", code)
	}
}

func TestMaintenanceStopsWorkers(t *testing.T) {
	s := manageServer(t)
	s.DB.Exec(`INSERT INTO go_station_maintenance(station_id,op_id,since) VALUES(1,'op-x','x')`)
	s.DB.Exec(`INSERT INTO go_manage_ops(id,kind,station_id,status,actor_kind,actor,phase,created_at,updated_at) VALUES('op-x','station-rename',1,'running','web','a','wait','x','x')`)
	clipFixture(t, s, "go-wait", "pending")
	if err := s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	if count(t, s, `SELECT count(*) FROM export_jobs WHERE status='pending'`) != 1 {
		t.Fatal("an export of a station in maintenance was made")
	}
	s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at) VALUES(1,1,0,'original','2026-01-01','x')`)
	s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','pending','x','x')`)
	if found, err := s.renderNextDay(context.Background()); err != nil || found {
		t.Fatalf("a day of a station in maintenance was rendered: %v %v", found, err)
	}
	plan, err := s.RetentionPlan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, station := range plan {
		if station.StationID == 1 {
			t.Fatal("retention planned a station in maintenance")
		}
	}
}

func TestStationDeleteRemovesEverything(t *testing.T) {
	s := manageServer(t)
	ctx := context.Background()
	// Station 3 is an extra stream of station 1; station 4 'radio-x' only
	// shares the prefix.
	s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(3,'Radio AAC','radio-aac','https://r.example/aac','x'),
		(4,'Radio X','radio-x','https://r.example/x','x')`)
	s.DB.Exec(`INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(3,1,'AAC')`)
	segID, _ := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-2*time.Hour))
	addManagedSegment(t, s, 3, "radio-aac", "run-1", "segment-b.mp3", manageNow.Add(-2*time.Hour))
	_, keep := addManagedSegment(t, s, 4, "radio-x", "run-1", "segment-c.mp3", manageNow.Add(-2*time.Hour))
	s.DB.Exec(`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('s1',?,'radio-item','seg.mp3','t','d','verified','x','x')`, segID)
	clipFixture(t, s, "go-c1", "completed")
	s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'t','x',1,'x')`)
	os.MkdirAll(filepath.Join(s.Exports, "daily", "radio"), 0700)
	code, preview := epgCall(t, s, "admin", http.MethodPost, "/api/manage/preview", `{"kind":"station-delete","station_id":1}`)
	if code != http.StatusOK || preview["segments"].(float64) != 1 || preview["clips"].(float64) != 1 || preview["published_segments"].(float64) != 1 ||
		len(preview["extra_streams"].([]any)) != 1 {
		t.Fatalf("preview: %d %v", code, preview)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"wrong"}`); code != http.StatusBadRequest {
		t.Fatalf("typed slug: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"x","confirm_slug":"radio"}`); code != http.StatusForbidden {
		t.Fatalf("password: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`); code != http.StatusConflict {
		t.Fatalf("extra streams: %d", code)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio","include_streams":true}`)
	if code != http.StatusAccepted || len(out["child_op_ids"].([]any)) != 1 {
		t.Fatalf("delete: %d %v", code, out)
	}
	drainOps(t, s)
	if status, _, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	for _, query := range []string{`SELECT count(*) FROM stations WHERE id IN (1,3)`, `SELECT count(*) FROM segments WHERE station_id IN (1,3)`,
		`SELECT count(*) FROM metadata_logs`, `SELECT count(*) FROM export_jobs`, `SELECT count(*) FROM go_archive_segment_jobs`,
		`SELECT count(*) FROM go_station_maintenance`} {
		if n := count(t, s, query); n != 0 {
			t.Errorf("%s = %d", query, n)
		}
	}
	for _, dir := range []string{filepath.Join(s.Recordings, "radio"), filepath.Join(s.Recordings, "radio-aac"), filepath.Join(s.Exports, "daily", "radio")} {
		if exists(dir) {
			t.Errorf("%s still exists", dir)
		}
	}
	if !exists(keep) {
		t.Fatal("a station with the same prefix lost its files")
	}
	var details string
	s.DB.QueryRow(`SELECT details FROM go_audit_log WHERE object_kind='archive-history' AND object_id='1'`).Scan(&details)
	if !strings.Contains(details, "radio-item/seg.mp3") {
		t.Fatalf("history not audited: %s", details)
	}
	_ = ctx
}

// A database failure while the clips are marked must reach the operation as
// it is, not as "The clip is not marked for deletion".
func TestStationDeleteReportsTheClipDatabaseError(t *testing.T) {
	s := manageServer(t)
	path := clipFixture(t, s, "go-c1", "completed")
	if _, err := s.DB.Exec(`CREATE TRIGGER full_disk BEFORE DELETE ON share_tokens BEGIN SELECT RAISE(ABORT,'database or disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	err := s.deleteStationClips(context.Background(), &manageOp{}, 1)
	if err == nil || !strings.Contains(err.Error(), "database or disk is full") {
		t.Fatalf("error = %v", err)
	}
	if !exists(path) {
		t.Fatal("the clip file is gone although its rows were kept")
	}
	if n := count(t, s, `SELECT count(*) FROM export_jobs WHERE id='go-c1' AND status='completed'`); n != 1 {
		t.Fatal("the clip status was changed by a rolled-back transaction")
	}
}

// Publishing a segment of a station that is being deleted must not make the
// deletion fail for good on the foreign key of the new upload job.
func TestStationDeleteSurvivesPublishingOneOfItsSegments(t *testing.T) {
	s := manageServer(t)
	s.Archive = newUpdatingArchive()
	ctx := context.Background()
	// More segments than one step of the job deletes (20 batches of 500).
	if _, err := s.DB.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10050)
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		SELECT 1,'s'||i||'.mp3',?||'/radio/run-1/s'||i||'.mp3',strftime('%Y-%m-%dT%H:%M:%SZ','2026-10-01',(i*300)||' seconds'),
		strftime('%Y-%m-%dT%H:%M:%SZ','2026-10-01',((i+1)*300)||' seconds'),300,1000,'completed','x' FROM n`, s.Recordings); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) SELECT id,1000,1 FROM segments`); err != nil {
		t.Fatal(err)
	}
	last := count(t, s, `SELECT max(id) FROM segments`)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	op := out["op_id"].(string)
	if _, err := s.runNextOp(ctx); err != nil {
		t.Fatal(err)
	}
	if status, phase, _ := opState(t, s, op); status != "pending" || phase != "archive-history" {
		t.Fatalf("after the first step: %s/%s", status, phase)
	}
	// Refusing this is fine too; the deletion has to finish either way.
	published, _ := epgCall(t, s, "admin", http.MethodPost, "/api/segments/"+stationIDText(int64(last))+"/publish",
		`{"item_id":"radio-item-1","title":"T","description":"D","rights_confirmed":true}`)
	// The same for a clip whose upload was saved while the clip was deleted.
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-late',1,'x','x','deleted','x');
		INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('late','go-late','radio-item-1','late.mp3','t','d','pending','x','x')`); err != nil {
		t.Fatal(err)
	}
	drainOps(t, s)
	if status, _, _ := opState(t, s, op); status == "failed" {
		if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
			t.Fatalf("retry: %d %v", code, out)
		}
		drainOps(t, s)
	}
	if status, phase, message := opState(t, s, op); status != "completed" {
		t.Fatalf("publishing answered %d; the deletion is %s/%s %q even after Retry, with %d segments and the station left", published, status, phase, message,
			count(t, s, `SELECT count(*) FROM segments WHERE station_id=1`))
	}
	if n := count(t, s, `SELECT (SELECT count(*) FROM stations WHERE id=1)+(SELECT count(*) FROM go_station_maintenance)+(SELECT count(*) FROM go_archive_segment_jobs)
		+(SELECT count(*) FROM go_archive_jobs)`); n != 0 {
		t.Fatalf("%d rows of the station are left", n)
	}
}

func TestStationDeleteRefusedWhileUploading(t *testing.T) {
	s := manageServer(t)
	segID, _ := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-2*time.Hour))
	s.DB.Exec(`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('s1',?,'item','f','t','d','uploading','x','x')`, segID)
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`); code != http.StatusConflict {
		t.Fatalf("in-flight: %d", code)
	}
}

func TestOpsListRetryAndCancel(t *testing.T) {
	s := manageServer(t)
	s.DB.Exec(`INSERT INTO go_manage_ops(id,kind,station_id,status,actor_kind,actor,created_at,updated_at) VALUES
		('op-aaaaaaaaaaaaaaaaaaaaaaaa','range-delete',1,'failed','web','a','1','1'),('op-bbbbbbbbbbbbbbbbbbbbbbbb','range-delete',1,'pending','web','a','2','2')`)
	if code, _ := epgCall(t, s, "viewer", http.MethodGet, "/api/manage/ops", ""); code != http.StatusForbidden {
		t.Fatalf("viewer: %d", code)
	}
	code, out := epgCall(t, s, "admin", http.MethodGet, "/api/manage/ops", "")
	if code != http.StatusOK || len(out["ops"].([]any)) != 2 {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/op-aaaaaaaaaaaaaaaaaaaaaaaa/retry", `{}`); code != http.StatusOK {
		t.Fatalf("retry: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/op-bbbbbbbbbbbbbbbbbbbbbbbb/cancel", `{}`); code != http.StatusOK {
		t.Fatalf("cancel: %d", code)
	}
	if status, _, _ := opState(t, s, "op-bbbbbbbbbbbbbbbbbbbbbbbb"); status != "cancelled" {
		t.Fatal(status)
	}
	if _, err := loadOp(context.Background(), s.DB, "op-none"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestRangeOffloadCopiesThenFreesLocal(t *testing.T) {
	f := offloadServer(t, "s3")
	s := f.s
	base := time.Date(2026, 3, 1, 6, 0, 0, 0, time.UTC)
	id1, p1 := addOffloadSegment(t, s, base, []byte(strings.Repeat("a", 500)), false)
	_, p2 := addOffloadSegment(t, s, base.Add(5*time.Minute), []byte(strings.Repeat("b", 500)), false)
	_, outside := addOffloadSegment(t, s, base.Add(time.Hour), []byte(strings.Repeat("c", 500)), false)
	s.Offload.Backfill = false
	start, end := base.Format(time.RFC3339), base.Add(10*time.Minute).Format(time.RFC3339)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/offload",
		`{"station_id":1,"start":"`+start+`","end":"`+end+`","free_local":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("offload: %d %v", code, out)
	}
	op := out["op_id"].(string)
	for i := 0; i < 30; i++ {
		s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
		if err := s.managementPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := opState(t, s, op); status == "completed" || status == "failed" {
			break
		}
		if err := s.uploadPending(context.Background(), 20); err != nil {
			t.Fatal(err)
		}
	}
	if status, _, message := opState(t, s, op); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	if status, local, _, _ := offloadRowState(t, s.DB, id1); status != "verified" || local != "removed" {
		t.Fatalf("segment 1: %s %s", status, local)
	}
	if exists(p1) || exists(p2) || !exists(outside) {
		t.Fatal("local copies not freed inside the range only")
	}
}

// Segments whose local copy offload removed cannot be moved to another
// station and stay. However many of them come first in the range, the local
// segments after them must still be moved.
func TestReassignMovesLocalSegmentsAfterManyRemoteOnlyOnes(t *testing.T) {
	s := manageServer(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const remote, local = 101, 4
	for i := 0; i < remote+local; i++ {
		id, path := addManagedSegment(t, s, 1, "radio", "run-1", fmt.Sprintf("segment-%03d.mp3", i), base.Add(time.Duration(i)*5*time.Minute))
		if i >= remote {
			continue
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,verify_grade,local_state,created_at)
			VALUES(?,'s3','segments/radio/'||?,1000,?,'verified','checksum','removed','x')`, id, id, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/reassign", `{"station_id":1,"target_station_id":2,
		"start":"2026-12-01T00:00:00Z","end":"2026-12-02T00:00:00Z","password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("reassign: %d %v", code, out)
	}
	drainOps(t, s)
	op, err := loadOp(context.Background(), s.DB, out["op_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if moved := count(t, s, `SELECT count(*) FROM segments WHERE station_id=2`); moved != local || op.Progress.Done != local {
		t.Errorf("the job is %s (%q) with %+v, but %d of %d local segments were moved", op.Status, op.Error, op.Progress, moved, local)
	}
	if op.Progress.Skipped != remote {
		t.Errorf("%d segments reported as skipped, not %d", op.Progress.Skipped, remote)
	}
}

// heldGetStore holds every download until resume is closed.
type heldGetStore struct {
	destination.Store
	resume chan struct{}
}

func (s *heldGetStore) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	select {
	case <-s.resume:
		return s.Store.Get(ctx, key, w)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// playDuringStationJob plays three segments that are stored only at the
// offload destination (two downloads run at a time, the third waits for a
// slot), queues a station job meanwhile, and lets everything finish.
func playDuringStationJob(t *testing.T, path, body string) (*Server, []int64) {
	t.Helper()
	s := offloadServer(t, "s3").s
	var ids []int64
	for i := range 3 {
		id, _ := addOffloadSegment(t, s, time.Date(2026, 3, 2, 1, 5*i, 0, 0, time.UTC), []byte(strings.Repeat("a", 1000+i)), false)
		ids = append(ids, id)
	}
	s.Offload.DeleteLocal = true
	passOffload(t, s)
	for _, id := range ids {
		if _, local, _, _ := offloadRowState(t, s.DB, id); local != "removed" {
			t.Fatalf("segment %d is %s", id, local)
		}
	}
	store := &heldGetStore{Store: s.Offload.Store, resume: make(chan struct{})}
	s.Offload.Store = store
	done := make(chan int, len(ids))
	for _, id := range ids {
		go func() {
			code, _ := rawGet(t, s, "/api/timeshift/segment/"+stationIDText(id), "")
			done <- code
		}()
	}
	waitForDownloads(t, s, len(ids))
	time.Sleep(200 * time.Millisecond) // the third waits for a slot now
	code, out := epgCall(t, s, "admin", http.MethodPost, path, body)
	if code != http.StatusAccepted {
		t.Fatalf("%s: %d %v", path, code, out)
	}
	if err := s.managementPass(context.Background()); err != nil {
		t.Error(err)
	}
	close(store.resume)
	for range ids {
		if code := <-done; code != http.StatusOK {
			t.Errorf("playback: %d", code)
		}
	}
	drainOps(t, s)
	if status, phase, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("%s: %s/%s %q", path, status, phase, message)
	}
	if exists(filepath.Join(s.Recordings, "radio")) {
		files, _ := filepath.Glob(filepath.Join(s.Recordings, "radio", "*", "*"))
		t.Errorf("the old folder is back with %v", files)
	}
	return s, ids
}

// A station deletion waits for running downloads for playback, so they do not
// bring the station's folder back.
func TestStationDeleteWaitsForPlaybackDownloads(t *testing.T) {
	playDuringStationJob(t, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`)
}

// So does an identifier rename; it leaves no file the cache cleanup does not
// know.
func TestStationRenameWaitsForPlaybackDownloads(t *testing.T) {
	s, ids := playDuringStationJob(t, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	for _, id := range ids {
		var path string
		if err := s.DB.QueryRow(`SELECT filepath FROM segments WHERE id=?`, id).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if _, local, _, _ := offloadRowState(t, s.DB, id); local != "hydrated" || !exists(path) {
			t.Errorf("segment %d is recorded as %s, but its file exists: %v", id, local, exists(path))
		}
	}
}

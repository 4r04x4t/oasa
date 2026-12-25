package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

type destFixture struct {
	s       *Server
	s3      *destinationtest.FakeS3
	ftp     *destinationtest.FakeFTP
	clip    []byte
	clipKey string
	now     *time.Time
}

// destServer has an admin with adminPassword, a viewer, a station, one
// finished MP3 clip ("go-clip1") and fake S3 and FTP destinations.
func destServer(t *testing.T) *destFixture {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(context.Background(), db, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(1,'Radio','radio','https://radio.example/live',5,'x')`); err != nil {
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
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 99, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	clip := bytes.Repeat([]byte("ID3 clip audio "), 400)
	path := filepath.Join(s.Exports, "go-clip1.mp3")
	if err := os.WriteFile(path, clip, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		VALUES('go-clip1',1,'Clip','2026-03-01T10:00:00Z','2026-03-01T10:05:00Z','mp3',?,'clip.mp3',?,'completed','2026-03-01T11:00:00Z')`,
		path, len(clip)); err != nil {
		t.Fatal(err)
	}
	f := &destFixture{s: s, clip: clip, clipKey: "clips/radio/2026-03-01/go-clip1.mp3", now: &now}
	f.s3, f.ftp = fakeDestinations(t, s, "download")
	return f
}

// fakeDestinations gives s fake S3 (prefix "oasa") and FTPS (base "oasa")
// destinations; ftpVerify is size or download.
func fakeDestinations(t *testing.T, s *Server, ftpVerify string) (*destinationtest.FakeS3, *destinationtest.FakeFTP) {
	t.Helper()
	fakeS3 := destinationtest.NewS3(t, destinationtest.S3Options{})
	o := fakeS3.Options()
	s3, err := destination.NewS3(destination.S3Config{Endpoint: fakeS3.URL, Bucket: o.Bucket, AccessKey: o.AccessKey, SecretKey: o.SecretKey,
		Region: o.Region, Prefix: "oasa", Addressing: "path", HTTPClient: fakeS3.Client()})
	if err != nil {
		t.Fatal(err)
	}
	fakeFTP := destinationtest.NewFTP(t, destinationtest.FTPOptions{TLS: true})
	fo := fakeFTP.Options()
	ftp, err := destination.NewFTP(destination.FTPConfig{URL: "ftp://" + fakeFTP.Addr + "/oasa", User: fo.User, Password: fo.Password,
		TLS: "explicit", RootCAs: fakeFTP.CertPool(), Verify: ftpVerify})
	if err != nil {
		t.Fatal(err)
	}
	s.Destinations = map[string]Destination{"s3": s3, "ftp": ftp}
	return fakeS3, fakeFTP
}

func (f *destFixture) call(t *testing.T, cookie, method, path, body string) (int, map[string]any) {
	t.Helper()
	return roleCall(t, f.s, cookie, method, path, body)
}

func (f *destFixture) pass(t *testing.T) {
	t.Helper()
	if err := f.s.destinationPass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func copyState(t *testing.T, db *sql.DB, id string) (status, local, grade, message string) {
	t.Helper()
	if err := db.QueryRow(`SELECT status,local_state,verify_grade,error FROM go_destination_uploads WHERE id=?`, id).
		Scan(&status, &local, &grade, &message); err != nil {
		t.Fatal(err)
	}
	return
}

func TestDestinationMigrationKeepsRules(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, slug TEXT UNIQUE NOT NULL,
		stream_url TEXT NOT NULL, created_at TEXT NOT NULL);
		INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Old','old','https://o.example/','x');
		CREATE TABLE go_daily_archive_rules (
		  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
		  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), upload INTEGER NOT NULL CHECK(upload IN (0,1)),
		  item_prefix TEXT NOT NULL DEFAULT '', format TEXT NOT NULL CHECK(format IN ('flac','original')),
		  first_day TEXT NOT NULL, delete_after_verify INTEGER NOT NULL DEFAULT 0 CHECK(delete_after_verify IN (0,1)),
		  rights_confirmed_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL);
		INSERT INTO go_daily_archive_rules VALUES(1,1,1,'old-prefix','flac','2026-01-01',1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for i := 0; i < 2; i++ {
		migrated, err := OpenDatabase(context.Background(), dir)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		var prefix, destinations string
		var remove int
		if err := migrated.QueryRow(`SELECT item_prefix,delete_after_verify,destinations FROM go_daily_archive_rules WHERE station_id=1`).
			Scan(&prefix, &remove, &destinations); err != nil || prefix != "old-prefix" || remove != 1 || destinations != "" {
			t.Fatalf("rule after migration %d: %q %d %q %v", i, prefix, remove, destinations, err)
		}
		var n int
		if err := migrated.QueryRow(`SELECT count(*) FROM go_destination_uploads`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("copy table: %d %v", n, err)
		}
		migrated.Close()
	}
}

func TestSendExportCopy(t *testing.T) {
	f := destServer(t)
	if code, _ := f.call(t, "viewer", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`); code != http.StatusForbidden {
		t.Fatalf("viewer send: %d", code)
	}
	r := httptest.NewRequest(http.MethodPost, "http://example.test/api/exports/go-clip1/send", strings.NewReader(`{"destination":"s3"}`))
	r.Header.Set("Origin", "http://evil.example")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	f.s.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin send: %d", w.Code)
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	id := out["id"].(string)
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`); code != http.StatusConflict {
		t.Fatalf("duplicate: %d", code)
	}
	f.pass(t)
	if status, local, grade, message := copyState(t, f.s.DB, id); status != "verified" || local != "kept" || grade != "checksum" {
		t.Fatalf("copy %s %s %s %s", status, local, grade, message)
	}
	if !bytes.Equal(f.s3.Objects()["oasa/"+f.clipKey], f.clip) {
		t.Fatal("the object differs from the clip")
	}
	if _, err := os.Stat(filepath.Join(f.s.Exports, "go-clip1.mp3")); err != nil {
		t.Fatal("a copy removed the local clip")
	}
	code, out = f.call(t, "admin", http.MethodGet, "/api/uploads", "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out["uploads"]), f.clipKey) {
		t.Fatalf("uploads: %d %v", code, out)
	}
	code, out = f.call(t, "viewer", http.MethodGet, "/api/destinations", "")
	if code != http.StatusOK || strings.Contains(fmt.Sprint(out), "label") {
		t.Fatalf("viewer destinations: %v", out)
	}
	code, out = f.call(t, "admin", http.MethodGet, "/api/destinations", "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out), "S3: test-bucket at") {
		t.Fatalf("admin destinations: %v", out)
	}
	// Segment copies need a finalized segment.
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/segments/5/send", `{"destination":"ftp"}`); code != http.StatusNotFound {
		t.Fatalf("missing segment: %d", code)
	}
	code, out = f.call(t, "admin", http.MethodGet, "/api/destinations/s3/objects?prefix=clips/", "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out["objects"]), f.clipKey) {
		t.Fatalf("objects: %d %v", code, out)
	}
	if code, _ := f.call(t, "admin", http.MethodGet, "/api/destinations/s3/objects?prefix=../x", ""); code != http.StatusBadRequest {
		t.Fatalf("bad prefix: %d", code)
	}
}

func TestSendExportMoveNeedsPasswordAndVerifiedCopy(t *testing.T) {
	f := destServer(t)
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true}`); code != http.StatusForbidden {
		t.Fatalf("move without password: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"wrong"}`); code != http.StatusForbidden {
		t.Fatalf("move with a wrong password: %d", code)
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move: %d %v", code, out)
	}
	id := out["id"].(string)
	f.pass(t)
	if status, local, _, message := copyState(t, f.s.DB, id); status != "verified" || local != "removed" {
		t.Fatalf("after move: %s %s %s", status, local, message)
	}
	if _, err := os.Stat(filepath.Join(f.s.Exports, "go-clip1.mp3")); !os.IsNotExist(err) {
		t.Fatal("the moved clip is still here")
	}
	if code, out := f.call(t, "admin", http.MethodGet, "/api/exports/go-clip1/download", ""); code != http.StatusConflict ||
		out["detail"] != storedRemoteDetail {
		t.Fatalf("download of a moved clip: %d %v", code, out)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/share", `{"ttl_seconds":3600}`); code != http.StatusConflict {
		t.Fatalf("share of a moved clip: %d", code)
	}
	code, out = f.call(t, "admin", http.MethodGet, "/api/exports", "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out["jobs"]), "stored_locally:false") {
		t.Fatalf("export list: %v", out)
	}
	// The only copy cannot be deleted without the extra confirmation.
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/delete-remote",
		`{"password":"`+adminPassword+`"}`); code != http.StatusConflict || out["last_copy"] != true {
		t.Fatalf("last copy: %d %v", code, out)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusAccepted {
		t.Fatalf("restore: %d", code)
	}
	f.pass(t)
	if status, local, _, message := copyState(t, f.s.DB, id); status != "verified" || local != "kept" {
		t.Fatalf("after restore: %s %s %s", status, local, message)
	}
	data, err := os.ReadFile(filepath.Join(f.s.Exports, "go-clip1.mp3"))
	if err != nil || !bytes.Equal(data, f.clip) {
		t.Fatalf("restored clip: %v", err)
	}
	if code, _ := f.call(t, "admin", http.MethodGet, "/api/exports/go-clip1/download", ""); code != http.StatusOK {
		t.Fatalf("download after restore: %d", code)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(f.s.Exports, ".restore-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
}

func TestInterruptedUploadIsVerifiedNotReplayed(t *testing.T) {
	f := destServer(t)
	sum := sha256.Sum256(f.clip)
	md5sum, _, _, _ := uploadFingerprint(context.Background(), filepath.Join(f.s.Exports, "go-clip1.mp3"))
	f.s3.Put("oasa/"+f.clipKey, f.clip, hex.EncodeToString(sum[:]))
	if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,sha256,md5,
		size_bytes,status,created_at,updated_at) VALUES('du-a','s3','export','go-clip1',1,?,'x',?,?,?,'uploading','x','x')`,
		f.clipKey, hex.EncodeToString(sum[:]), md5sum, len(f.clip)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.s.RunDestinationUploads(ctx) }()
	for i := 0; i < 200; i++ {
		if status, _, _, _ := copyState(t, f.s.DB, "du-a"); status != "uploading" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := copyState(t, f.s.DB, "du-a"); status != "uncertain" && status != "verified" {
		t.Fatalf("after restart: %s", status)
	}
	f.pass(t)
	if status, _, grade, _ := copyState(t, f.s.DB, "du-a"); status != "verified" || grade != "checksum" {
		t.Fatalf("verified: %s %s", status, grade)
	}
	for _, r := range f.s3.Requests() {
		if strings.HasPrefix(r, "PUT ") {
			t.Fatalf("the interrupted upload was replayed: %s", r)
		}
	}
}

func TestUncertainMissingIsRequeued(t *testing.T) {
	f := destServer(t)
	if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,sha256,md5,
		size_bytes,status,multipart_id,created_at,updated_at) VALUES('du-b','s3','export','go-clip1',1,?,'x','ab','cd',10,'uncertain','upload-9','x','x')`,
		f.clipKey); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	var attempts int
	var next string
	if err := f.s.DB.QueryRow(`SELECT attempts,next_attempt_at FROM go_destination_uploads WHERE id='du-b'`).Scan(&attempts, &next); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := copyState(t, f.s.DB, "du-b"); status != "pending" || attempts != 1 || next != copyStamp(f.now.Add(time.Minute)) {
		t.Fatalf("requeue: %s %d %s", status, attempts, next)
	}
	aborted := false
	for _, r := range f.s3.Requests() {
		aborted = aborted || strings.HasPrefix(r, "DELETE ") && strings.Contains(r, "uploadId=upload-9")
	}
	if !aborted {
		t.Fatal("the stale multipart upload was not aborted")
	}
	*f.now = f.now.Add(2 * time.Minute)
	f.pass(t)
	if status, _, _, _ := copyState(t, f.s.DB, "du-b"); status != "verified" {
		t.Fatalf("after backoff: %s", status)
	}
}

func TestChangedSourceFails(t *testing.T) {
	f := destServer(t)
	path := filepath.Join(f.s.Recordings, "radio", "seg.mp3")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("segment audio"), 0600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if _, err := f.s.DB.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(7,1,'seg.mp3',?,'2026-03-01T10:00:00Z','2026-03-01T10:05:00Z',300,13,'mp3','completed','x');
		INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(7,?,?)`, path, info.Size(), info.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/segments/7/send", `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send segment: %d %v", code, out)
	}
	id := out["id"].(string)
	// A pending copy protects the segment from retention.
	protections, err := loadProtections(context.Background(), f.s.DB, 1, time.Now())
	if err != nil || !protections.published[7] {
		t.Fatalf("protection: %v", err)
	}
	later := info.ModTime().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, id); status != "failed" || message != "The finalized segment has changed" {
		t.Fatalf("changed segment: %s %s", status, message)
	}
	if protections, err := loadProtections(context.Background(), f.s.DB, 1, time.Now()); err != nil || !protections.published[7] {
		t.Fatalf("failed copy did not protect the segment: %v", err)
	}
}

func TestSegmentCopyProtectsFromRetention(t *testing.T) {
	f := destServer(t)
	path := filepath.Join(f.s.Recordings, "radio", "seg.mp3")
	_ = os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.WriteFile(path, []byte("segment audio"), 0600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if _, err := f.s.DB.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(7,1,'seg.mp3',?,'2026-03-01T10:00:00Z','2026-03-01T10:05:00Z',300,13,'mp3','completed','x');
		INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(7,?,?)`, path, info.Size(), info.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/segments/7/send", `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	if p, _ := loadProtections(context.Background(), f.s.DB, 1, time.Now()); !p.published[7] {
		t.Fatal("a pending copy does not protect the segment")
	}
	f.pass(t)
	if status, _, grade, message := copyState(t, f.s.DB, out["id"].(string)); status != "verified" || grade != "download" {
		t.Fatalf("segment copy: %s %s %s", status, grade, message)
	}
	if !bytes.Equal(f.ftp.Files()["oasa/segment-copies/radio/2026-03-01/seg.mp3"], []byte("segment audio")) {
		t.Fatalf("FTP files: %v", f.ftp.Files())
	}
	if p, _ := loadProtections(context.Background(), f.s.DB, 1, time.Now()); p.published[7] {
		t.Fatal("a verified copy still protects the segment")
	}
}

// A moved clip whose local file cannot be deleted does not hold up the other
// copies.
func TestUndeletableMovedClipDoesNotHoldOtherCopies(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may delete from a read-only directory")
	}
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move: %d %v", code, out)
	}
	if err := os.Chmod(f.s.Exports, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.s.Exports, 0700) })
	if err := f.s.destinationPass(context.Background()); err == nil {
		t.Fatal("fixture: the local clip was deleted")
	}
	id, _ := addOffloadSegment(t, f.s, f.now.Add(-3*time.Hour), []byte(strings.Repeat("segment audio ", 100)), false)
	code, out = f.call(t, "admin", http.MethodPost, fmt.Sprintf("/api/segments/%d/send", id), `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send segment: %d %v", code, out)
	}
	err := f.s.destinationPass(context.Background())
	if status, _, _, message := copyState(t, f.s.DB, out["id"].(string)); status != "verified" {
		t.Errorf("the segment copy is %s %q; last error: %v", status, message, err)
	}
	if err == nil {
		t.Error("the failed deletion was not reported")
	}
}

func TestUnconfiguredDestinationWaits(t *testing.T) {
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d", code)
	}
	delete(f.s.Destinations, "ftp")
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured send: %d", code)
	}
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, out["id"].(string)); status != "pending" || message != "The destination ftp is not configured" {
		t.Fatalf("waiting copy: %s %s", status, message)
	}
	if pending, err := DestinationWorkPending(context.Background(), f.s.DB); err != nil || !pending {
		t.Fatal("pending work not reported")
	}
}

func TestRemoteDeleteRequiresPasswordAndLastCopyConfirmation(t *testing.T) {
	f := destServer(t)
	_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	id := out["id"].(string)
	f.pass(t)
	path := "/api/destination-uploads/" + id + "/delete-remote"
	if code, _ := f.call(t, "admin", http.MethodPost, path, `{}`); code != http.StatusForbidden {
		t.Fatalf("no password: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, path, `{"password":"wrong"}`); code != http.StatusForbidden {
		t.Fatalf("wrong password: %d", code)
	}
	// The local clip still exists, so this is not the last copy.
	if code, out := f.call(t, "admin", http.MethodPost, path, `{"password":"`+adminPassword+`"}`); code != http.StatusAccepted || out["status"] != "deleting" {
		t.Fatalf("delete: %d %v", code, out)
	}
	// A crash before the worker ran: a new server finishes the deletion.
	restarted := New(f.s.DB, f.s.Recordings, f.s.Exports, false)
	restarted.Destinations = f.s.Destinations
	restarted.Now = f.s.Now
	if err := restarted.destinationPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := copyState(t, f.s.DB, id); status != "deleted" {
		t.Fatalf("after restart: %s", status)
	}
	if _, ok := f.s3.Objects()["oasa/"+f.clipKey]; ok {
		t.Fatal("the remote object still exists")
	}
	// Without the local file the last copy needs the extra confirmation.
	_, out = f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	second := out["id"].(string)
	f.pass(t)
	if err := os.Remove(filepath.Join(f.s.Exports, "go-clip1.mp3")); err != nil {
		t.Fatal(err)
	}
	path = "/api/destination-uploads/" + second + "/delete-remote"
	if code, out := f.call(t, "admin", http.MethodPost, path, `{"password":"`+adminPassword+`"}`); code != http.StatusConflict || out["last_copy"] != true {
		t.Fatalf("last copy: %d %v", code, out)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, path, `{"password":"`+adminPassword+`","last_copy_confirmed":true}`); code != http.StatusAccepted {
		t.Fatalf("confirmed: %d", code)
	}
}

func TestConcurrentRemoteDeletionsProtectLastCopy(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		source := fmt.Sprintf("missing-export-%d", i)
		ids := []string{fmt.Sprintf("du-%d-a", i), fmt.Sprintf("du-%d-b", i)}
		for j, id := range ids {
			_, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads
				(id,destination,source_kind,source_id,station_id,remote_key,path,status,sha256,size_bytes,verify_grade,created_at,updated_at)
				VALUES(?,?,'export',?,1,?,'','verified',?,1,'checksum','x','x')`, id, []string{"s3", "ftp"}[j], source, id, strings.Repeat("a", 64))
			if err != nil {
				t.Fatal(err)
			}
		}
		type outcome struct {
			last bool
			n    int64
			err  error
		}
		start := make(chan struct{})
		results := make(chan outcome, 2)
		for _, id := range ids {
			go func(id string) {
				<-start
				result, last, err := f.s.requestRemoteCopyDeletion(ctx, id, false, "x")
				var n int64
				if err == nil && !last {
					n, err = result.RowsAffected()
				}
				results <- outcome{last: last, n: n, err: err}
			}(id)
		}
		close(start)
		var deleted, protected int64
		for range ids {
			result := <-results
			if result.err != nil {
				t.Fatal(result.err)
			}
			deleted += result.n
			if result.last {
				protected++
			}
		}
		if deleted != 1 || protected != 1 {
			t.Fatalf("iteration %d: scheduled=%d last-copy conflicts=%d", i, deleted, protected)
		}
	}
}

func TestRemoteDeleteRequiresMatchingCopies(t *testing.T) {
	for _, changed := range []string{"local", "remote", "weak"} {
		t.Run(changed, func(t *testing.T) {
			f := destServer(t)
			_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
			id := out["id"].(string)
			if changed != "local" {
				_, out = f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`)
			}
			f.pass(t)
			if changed != "local" {
				f.pass(t)
				if status, _, _, _ := copyState(t, f.s.DB, out["id"].(string)); status != "verified" {
					t.Fatalf("second copy is %s", status)
				}
			}
			path := filepath.Join(f.s.Exports, "go-clip1.mp3")
			if changed == "local" {
				if err := os.WriteFile(path, bytes.Repeat([]byte("x"), len(f.clip)), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				query := `UPDATE go_destination_uploads SET sha256=? WHERE id=?`
				value := strings.Repeat("0", 64)
				if changed == "weak" {
					query = `UPDATE go_destination_uploads SET verify_grade=? WHERE id=?`
					value = "size"
				}
				if _, err := f.s.DB.Exec(query, value, out["id"].(string)); err != nil {
					t.Fatal(err)
				}
			}
			deletePath := "/api/destination-uploads/" + id + "/delete-remote"
			code, response := f.call(t, "admin", http.MethodPost, deletePath, `{"password":"`+adminPassword+`"}`)
			if code != http.StatusConflict || response["last_copy"] != true {
				t.Fatalf("changed %s: %d %v", changed, code, response)
			}
		})
	}
}

func TestRemoteDeleteRejectsStaleLocalEvidence(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	id := out["id"].(string)
	f.pass(t)
	c, err := scanCopy(f.s.DB.QueryRow(`SELECT `+copyColumns+` FROM go_destination_uploads WHERE id=?`, id))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := f.s.fingerprintLocalCopy(ctx, c)
	if err != nil || evidence == nil {
		t.Fatalf("local evidence: %v %v", evidence, err)
	}
	if err := os.WriteFile(evidence.path, bytes.Repeat([]byte("x"), len(f.clip)), 0600); err != nil {
		t.Fatal(err)
	}
	later := evidence.info.ModTime().Add(time.Second)
	if err := os.Chtimes(evidence.path, later, later); err != nil {
		t.Fatal(err)
	}
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	remains, err := f.s.otherCopyRemains(ctx, tx, c, evidence)
	if err != nil || remains {
		t.Fatalf("changed local file counted as matching: remains=%v err=%v", remains, err)
	}
}

func TestRemoteDeleteRequiresConfirmationForUnknownCopy(t *testing.T) {
	for _, status := range []string{"failed", "uncertain"} {
		for _, noFingerprint := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-missing-fingerprint-%t", status, noFingerprint), func(t *testing.T) {
				f := destServer(t)
				_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
				id := out["id"].(string)
				f.pass(t)
				sha := sha256.Sum256(f.clip)
				fingerprint := hex.EncodeToString(sha[:])
				if noFingerprint {
					fingerprint = ""
					if err := os.Remove(filepath.Join(f.s.Exports, "go-clip1.mp3")); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := f.s.DB.Exec(`UPDATE go_destination_uploads SET status=?,sha256=? WHERE id=?`, status, fingerprint, id); err != nil {
					t.Fatal(err)
				}
				path := "/api/destination-uploads/" + id + "/delete-remote"
				code, response := f.call(t, "admin", http.MethodPost, path, `{"password":"`+adminPassword+`"}`)
				if code != http.StatusConflict || response["last_copy"] != true {
					t.Fatalf("status %s: %d %v", status, code, response)
				}
				code, _ = f.call(t, "admin", http.MethodPost, path, `{"password":"`+adminPassword+`","last_copy_confirmed":true}`)
				if code != http.StatusAccepted {
					t.Fatalf("confirmed %s: %d", status, code)
				}
			})
		}
	}
}

func TestPermanentErrorFailsImmediately(t *testing.T) {
	f := destServer(t)
	_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	id := out["id"].(string)
	f.s3.FailNext("PUT", http.StatusForbidden, "InvalidAccessKeyId")
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, id); status != "failed" || message != "The storage service rejected the credentials" {
		t.Fatalf("permanent: %s %s", status, message)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/retry", `{}`); code != http.StatusConflict {
		t.Fatalf("retry of a pending copy: %d", code)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/cancel", `{}`); code != http.StatusAccepted || out["status"] != "failed" {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if code, _ := f.call(t, "viewer", http.MethodPost, "/api/destination-uploads/"+id+"/retry", `{}`); code != http.StatusForbidden {
		t.Fatalf("viewer retry: %d", code)
	}
}

func TestBackoffAfterTransientError(t *testing.T) {
	f := destServer(t)
	_, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`)
	id := out["id"].(string)
	f.ftp.FailNext("STOR", 451)
	f.pass(t)
	var attempts int
	var next string
	if err := f.s.DB.QueryRow(`SELECT attempts,next_attempt_at FROM go_destination_uploads WHERE id=?`, id).Scan(&attempts, &next); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _ := copyState(t, f.s.DB, id); status != "pending" || attempts != 1 || next != copyStamp(f.now.Add(time.Minute)) {
		t.Fatalf("backoff: %s %d %s", status, attempts, next)
	}
	f.pass(t)
	if status, _, _, _ := copyState(t, f.s.DB, id); status != "pending" {
		t.Fatal("retried before the backoff")
	}
	*f.now = f.now.Add(61 * time.Second)
	f.pass(t)
	if status, _, grade, message := copyState(t, f.s.DB, id); status != "verified" || grade != "download" {
		t.Fatalf("after backoff: %s %s %s", status, grade, message)
	}
	for name := range f.ftp.Files() {
		if strings.Contains(name, ".part") {
			t.Fatalf("partial file left: %s", name)
		}
	}
}

func TestDestinationConnectionTest(t *testing.T) {
	f := destServer(t)
	for _, name := range []string{"s3", "ftp"} {
		code, out := f.call(t, "admin", http.MethodPost, "/api/destinations/"+name+"/test", `{}`)
		if code != http.StatusOK || out["ok"] != true || out["public_read"] != false || len(out["steps"].([]any)) != 5 {
			t.Fatalf("%s test: %d %v", name, code, out)
		}
	}
	if len(f.s3.Objects()) != 0 || len(f.ftp.Files()) != 0 {
		t.Fatal("the probe was not deleted")
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destinations/gcs/test", `{}`); code != http.StatusNotFound {
		t.Fatalf("unknown destination: %d", code)
	}
	// A public bucket is reported, and nothing is changed remotely.
	public := destinationtest.NewS3(t, destinationtest.S3Options{PublicRead: true})
	o := public.Options()
	store, err := destination.NewS3(destination.S3Config{Endpoint: public.URL, Bucket: o.Bucket, AccessKey: o.AccessKey, SecretKey: o.SecretKey,
		Addressing: "path", HTTPClient: public.Client()})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Destinations["s3"] = store
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destinations/s3/test", `{}`); code != http.StatusOK || out["public_read"] != true {
		t.Fatalf("public bucket: %d %v", code, out)
	}
}

// lostLink cuts every open connection once, after left bytes were written
// to a data connection.
type lostLink struct {
	mu    sync.Mutex
	conns []net.Conn
	left  int64
	cut   bool
}

type lostLinkConn struct {
	net.Conn
	link *lostLink
	data bool
}

func (l *lostLink) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// The first connection of the upload is the control connection.
	wrapped := &lostLinkConn{Conn: c, link: l, data: len(l.conns) > 0}
	l.conns = append(l.conns, c)
	return wrapped, nil
}

func (c *lostLinkConn) Write(p []byte) (int, error) {
	c.link.mu.Lock()
	defer c.link.mu.Unlock()
	if c.data && !c.link.cut {
		if c.link.left -= int64(len(p)); c.link.left < 0 {
			c.link.cut = true
			for _, conn := range c.link.conns {
				conn.Close()
			}
			return 0, io.ErrClosedPipe
		}
	}
	return c.Conn.Write(p)
}

func TestFTPPartialUploadIsRemovedAfterLostConnection(t *testing.T) {
	f := destServer(t)
	clip := []byte(strings.Repeat("0123456789abcdef", 64*1024))
	if err := os.WriteFile(filepath.Join(f.s.Exports, "go-clip1.mp3"), clip, 0600); err != nil {
		t.Fatal(err)
	}
	link := &lostLink{left: 300 * 1024}
	o := f.ftp.Options()
	ftp, err := destination.NewFTP(destination.FTPConfig{URL: "ftp://" + f.ftp.Addr + "/oasa", User: o.User, Password: o.Password,
		TLS: "explicit", RootCAs: f.ftp.CertPool(), Verify: "download", Dial: link.dial})
	if err != nil {
		t.Fatal(err)
	}
	f.s.Destinations["ftp"] = ftp
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	id := out["id"].(string)
	parts := func() (list []string) {
		for name := range f.ftp.Files() {
			if strings.HasSuffix(name, ".part") {
				list = append(list, name)
			}
		}
		return list
	}
	f.pass(t)
	// The server stores what it received once it notices the lost link.
	for i := 0; i < 100 && len(parts()) == 0; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if status, _, _, message := copyState(t, f.s.DB, id); status != "pending" || len(parts()) != 1 {
		t.Fatalf("fixture: copy %s %q, partial files %v", status, message, parts())
	}
	for i := 0; i < 3; i++ {
		*f.now = f.now.Add(10 * time.Minute)
		f.pass(t)
	}
	if status, _, _, message := copyState(t, f.s.DB, id); status != "verified" {
		t.Fatalf("the retry did not finish: %s %q", status, message)
	}
	if left := parts(); len(left) != 0 {
		t.Fatalf("the copy is verified, but the partial upload stays on the server: %v", left)
	}
}

// abortStore answers Abort with err while it is set.
type abortStore struct {
	Destination
	err     error
	aborted []string
}

func (d *abortStore) Abort(ctx context.Context, key, id string) error {
	d.aborted = append(d.aborted, id)
	if d.err != nil {
		return d.err
	}
	return d.Destination.Abort(ctx, key, id)
}

// An unfinished upload is forgotten only when it was removed or never can
// be; until then its copy waits.
func TestUnfinishedUploadIsKnownUntilItIsRemoved(t *testing.T) {
	f := destServer(t)
	store := &abortStore{Destination: f.s.Destinations["s3"], err: &destination.Error{Message: "The FTP server cannot be reached; retrying"}}
	f.s.Destinations["s3"] = store
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	id := out["id"].(string)
	left := func(status string) string {
		t.Helper()
		if _, err := f.s.DB.Exec(`UPDATE go_destination_uploads SET multipart_id='upload-1',status=?,next_attempt_at='' WHERE id=?`, status, id); err != nil {
			t.Fatal(err)
		}
		f.pass(t)
		var multipart string
		if err := f.s.DB.QueryRow(`SELECT multipart_id FROM go_destination_uploads WHERE id=?`, id).Scan(&multipart); err != nil {
			t.Fatal(err)
		}
		return multipart
	}
	for _, status := range []string{"pending", "superseded", "deleting"} {
		if got := left(status); got != "upload-1" {
			t.Errorf("%s: the unfinished upload was forgotten", status)
		}
	}
	if len(store.aborted) != 3 || len(f.s3.Objects()) != 0 {
		t.Errorf("%d aborts, %d objects", len(store.aborted), len(f.s3.Objects()))
	}
	store.err = nil
	if got := left("superseded"); got != "" {
		t.Errorf("superseded: the removed upload is still known")
	}
	if got := left("deleting"); got != "" {
		t.Errorf("deleting: the removed upload is still known")
	}
	// Without the right to remove it, the copy goes on.
	store.err = &destination.Error{Permanent: true, Message: "The FTP server did not remove the partial upload"}
	if got := left("pending"); got != "" {
		t.Errorf("pending: the refused upload is still known")
	}
	if status, _, _, message := copyState(t, f.s.DB, id); status != "verified" {
		t.Errorf("the copy is %s %q", status, message)
	}
}

// A clip with a verified private copy survives the loss of the disk: Restore
// brings it back although it was never moved to the destination.
func TestRestoreClipWhoseLocalFileWasLost(t *testing.T) {
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	f.pass(t)
	var id, status string
	if err := f.s.DB.QueryRow(`SELECT id,status FROM go_destination_uploads WHERE source_id='go-clip1'`).Scan(&id, &status); err != nil || status != "verified" {
		t.Fatalf("copy %s: %v", status, err)
	}
	// The disk is lost; the restored database still lists the clip.
	path := filepath.Join(f.s.Exports, "go-clip1.mp3")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, request := range [][3]string{{http.MethodGet, "download", ""}, {http.MethodPost, "share", `{"ttl_seconds":3600}`}} {
		if code, out := f.call(t, "admin", request[0], "/api/exports/go-clip1/"+request[1], request[2]); code != http.StatusConflict || out["detail"] != storedRemoteDetail {
			t.Errorf("%s of the lost clip: %d %v", request[1], code, out)
		}
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`); code != http.StatusNotFound {
		t.Errorf("send of the lost clip: %d %v", code, out)
	}
	listed := func() (bool, string) {
		t.Helper()
		_, out := f.call(t, "admin", http.MethodGet, "/api/exports", "")
		job := out["jobs"].([]any)[0].(map[string]any)
		return job["stored_locally"].(bool), job["copies"].([]any)[0].(map[string]any)["local_state"].(string)
	}
	if stored, local := listed(); stored || local != "removed" {
		t.Errorf("the lost clip is listed with stored_locally %v and the local copy %s", stored, local)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusAccepted {
		t.Fatalf("the verified copy cannot be brought back: %d %v", code, out)
	}
	f.pass(t)
	if data, err := os.ReadFile(path); err != nil || string(data) != string(f.clip) {
		t.Fatalf("the clip was not restored: %v", err)
	}
	if stored, local := listed(); !stored || local != "kept" {
		t.Errorf("the restored clip is listed with stored_locally %v and the local copy %s", stored, local)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusConflict {
		t.Errorf("restore of a clip that is here: %d", code)
	}
}

func TestMovedClipStaysLocalUntilArchiveUploadIsDone(t *testing.T) {
	f := destServer(t)
	fake := newUpdatingArchive()
	f.s.Archive = fake
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/publish", `{"item_id":"item-clip","title":"t","description":"d","rights_confirmed":true}`)
	if code != http.StatusAccepted {
		t.Fatalf("publish: %d %v", code, out)
	}
	code, out = f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move: %d %v", code, out)
	}
	id := out["id"].(string)
	// The private copy is verified while the Archive.org upload still waits.
	f.pass(t)
	for i := 0; i < 5; i++ {
		if err := f.s.processArchiveUpload(context.Background()); err != nil {
			t.Fatal(err)
		}
		*f.now = time.Now().UTC().Add(time.Duration(i+1) * time.Hour)
	}
	var status, message string
	if err := f.s.DB.QueryRow(`SELECT status,error FROM go_archive_jobs`).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 1 || status != "verified" {
		t.Fatalf("the accepted Archive.org upload is %s %q with %d uploads", status, message, fake.uploadCount())
	}
	// The move finishes once nothing needs the local file any more.
	f.pass(t)
	if status, local, _, message := copyState(t, f.s.DB, id); status != "verified" || local != "removed" {
		t.Fatalf("the move did not finish: %s %s %q", status, local, message)
	}
}

func TestMovedClipStaysLocalUntilOtherCopyIsDone(t *testing.T) {
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move: %d %v", code, out)
	}
	move := out["id"].(string)
	*f.now = f.now.Add(time.Second)
	code, out = f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"ftp"}`)
	if code != http.StatusAccepted {
		t.Fatalf("copy: %d %v", code, out)
	}
	other := out["id"].(string)
	for i := 0; i < 4; i++ {
		f.pass(t)
		*f.now = f.now.Add(10 * time.Minute)
	}
	if status, _, _, message := copyState(t, f.s.DB, other); status != "verified" {
		t.Errorf("the accepted FTP copy is %s %q", status, message)
	}
	if status, local, _, message := copyState(t, f.s.DB, move); status != "verified" || local != "removed" {
		t.Errorf("the move is %s %s %q", status, local, message)
	}
}

// A restored clip is here for all of its copies, whichever of them it came
// from: it can be downloaded and shared, and nothing keeps restoring.
func TestRestoredClipWithTwoCopiesIsStoredHere(t *testing.T) {
	send := func(t *testing.T, f *destFixture, dest string, move bool) string {
		t.Helper()
		body := `{"destination":"` + dest + `"}`
		if move {
			body = `{"destination":"` + dest + `","move":true,"password":"` + adminPassword + `"}`
		}
		code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", body)
		if code != http.StatusAccepted {
			t.Fatalf("send to %s: %d %v", dest, code, out)
		}
		return out["id"].(string)
	}
	restore := func(t *testing.T, f *destFixture, id string) {
		t.Helper()
		if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusAccepted {
			t.Fatalf("restore: %d %v", code, out)
		}
		*f.now = f.now.Add(10 * time.Minute)
		f.pass(t)
	}
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, f *destFixture)
	}{
		{"a plain and a moved copy", func(t *testing.T, f *destFixture) {
			plain := send(t, f, "s3", false)
			f.pass(t)
			send(t, f, "ftp", true)
			f.pass(t)
			restore(t, f, plain)
		}},
		{"two plain copies, one of them missing", func(t *testing.T, f *destFixture) {
			missing, other := send(t, f, "s3", false), send(t, f, "ftp", false)
			f.pass(t)
			f.pass(t)
			if err := f.s.Destinations["s3"].Delete(context.Background(), f.clipKey); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(f.s.Exports, "go-clip1.mp3")); err != nil {
				t.Fatal(err)
			}
			restore(t, f, missing)
			if _, _, _, message := copyState(t, f.s.DB, missing); message != "The copy was not found" {
				t.Fatalf("restore of the missing copy: %q", message)
			}
			// The page now offers the other copy.
			_, out := f.call(t, "admin", http.MethodGet, "/api/exports", "")
			if offered := out["jobs"].([]any)[0].(map[string]any)["copies"].([]any)[0].(map[string]any); offered["id"] != other ||
				offered["local_state"] != "removed" {
				t.Errorf("after the failed restore the page offers %v", offered)
			}
			restore(t, f, other)
			if _, _, _, message := copyState(t, f.s.DB, missing); message != "The copy was not found" {
				t.Errorf("the missing copy no longer says so: %q", message)
			}
		}},
		{"a copy left as removed by an earlier version", func(t *testing.T, f *destFixture) {
			first, second := send(t, f, "s3", true), send(t, f, "ftp", true)
			f.pass(t)
			f.pass(t)
			restore(t, f, first)
			if _, err := f.s.DB.Exec(`UPDATE go_destination_uploads SET local_state='removed',delete_local=1 WHERE id=?`, second); err != nil {
				t.Fatal(err)
			}
			restore(t, f, second)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := destServer(t)
			c.setup(t, f)
			// Nothing removes the clip again.
			f.pass(t)
			if data, err := os.ReadFile(filepath.Join(f.s.Exports, "go-clip1.mp3")); err != nil || !bytes.Equal(data, f.clip) {
				t.Fatalf("the clip was not restored: %v", err)
			}
			if n := count(t, f.s, `SELECT count(*) FROM go_destination_uploads WHERE local_state!='kept' OR delete_local!=0`); n != 0 {
				t.Errorf("%d copies still say that the clip is not here", n)
			}
			_, out := f.call(t, "admin", http.MethodGet, "/api/exports", "")
			if job := out["jobs"].([]any)[0].(map[string]any); job["stored_locally"] != true {
				t.Errorf("the restored clip is listed as %v", job)
			}
			if code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/share", `{"ttl_seconds":3600}`); code != http.StatusCreated {
				t.Errorf("share of the restored clip: %d %v", code, out)
			}
		})
	}
}

// A different file at the clip's place is never replaced by a restore.
func TestRestoreKeepsAnotherFileAtTheClipsPlace(t *testing.T) {
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("move: %d %v", code, out)
	}
	id := out["id"].(string)
	f.pass(t)
	path := filepath.Join(f.s.Exports, "go-clip1.mp3")
	if err := os.WriteFile(path, []byte("another file"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusAccepted {
		t.Fatalf("restore: %d", code)
	}
	f.pass(t)
	if data, err := os.ReadFile(path); err != nil || string(data) != "another file" {
		t.Fatalf("the other file was replaced: %q %v", data, err)
	}
	if _, local, _, message := copyState(t, f.s.DB, id); local != "restoring" || message != "A file already exists at the clip's place" {
		t.Errorf("the restore is %s %q", local, message)
	}
}

// A remote deletion that the destination refuses ends as failed, and one
// whose destination was removed from the settings can be cancelled; both used
// to keep the clip and the station from being deleted for ever.
func TestRemoteDeletionCanBeGivenUp(t *testing.T) {
	for _, mode := range []string{"refused", "removed"} {
		t.Run(mode, func(t *testing.T) {
			f := destServer(t)
			code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
			if code != http.StatusAccepted {
				t.Fatalf("send: %d %v", code, out)
			}
			id := out["id"].(string)
			f.pass(t)
			if mode == "refused" {
				// A key without the right to delete.
				f.s3.FailNext("DELETE", 403, "AccessDenied")
			}
			if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/delete-remote",
				`{"password":"`+adminPassword+`","last_copy_confirmed":true}`); code != http.StatusAccepted {
				t.Fatalf("delete-remote: %d %v", code, out)
			}
			if mode == "removed" {
				delete(f.s.Destinations, "s3")
			}
			for range 3 {
				f.pass(t)
				*f.now = f.now.Add(time.Hour)
			}
			status, _, _, message := copyState(t, f.s.DB, id)
			switch mode {
			case "refused":
				if status != "failed" || message != "The storage service refused access" {
					t.Errorf("after the refusal: %s %q", status, message)
				}
				if n := count(t, f.s, `SELECT count(*) FROM go_audit_log WHERE action='copy.delete_remote' AND outcome='failed' AND object_id=?`, id); n != 1 {
					t.Errorf("audit rows of the refusal: %d", n)
				}
			case "removed":
				if status != "deleting" {
					t.Errorf("the deletion does not wait for its destination: %s", status)
				}
				if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/cancel", `{}`); code != http.StatusAccepted || out["status"] != "failed" {
					t.Errorf("cancel: %d %v", code, out)
				}
			}
			if code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/delete", `{"password":"`+adminPassword+`"}`); code/100 != 2 {
				t.Errorf("the clip cannot be deleted: %d %v", code, out)
			}
			if code, out := f.call(t, "admin", http.MethodPost, "/api/stations/1/delete",
				`{"password":"`+adminPassword+`","confirm_slug":"radio"}`); code != http.StatusAccepted {
				t.Errorf("the station cannot be deleted: %d %v", code, out)
			}
		})
	}
}

// When the copy whose deletion is refused is the only one left of a clip, it
// is checked and stays restorable.
func TestRefusedDeletionOfTheOnlyCopyKeepsItRestorable(t *testing.T) {
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send",
		`{"destination":"s3","move":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	id := out["id"].(string)
	f.pass(t)
	if status, local, _, message := copyState(t, f.s.DB, id); status != "verified" || local != "removed" {
		t.Fatalf("the clip was not moved: %s %s %q", status, local, message)
	}
	f.s3.FailNext("DELETE", 403, "AccessDenied")
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/delete-remote",
		`{"password":"`+adminPassword+`","last_copy_confirmed":true}`); code != http.StatusAccepted {
		t.Fatalf("delete-remote: %d %v", code, out)
	}
	for range 3 {
		f.pass(t)
		*f.now = f.now.Add(time.Hour)
	}
	if status, local, _, message := copyState(t, f.s.DB, id); status != "verified" || local != "removed" {
		t.Fatalf("after the refusal: %s %s %q", status, local, message)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/restore", `{}`); code != http.StatusAccepted {
		t.Fatalf("restore: %d %v", code, out)
	}
	f.pass(t)
	if _, local, _, message := copyState(t, f.s.DB, id); local != "kept" {
		t.Fatalf("after the restore: %s %q", local, message)
	}
}

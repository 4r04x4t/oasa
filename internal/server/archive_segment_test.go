package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPublishOnlyAttestedUnchangedSegments(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	recordings := filepath.Join(dir, "recordings")
	if err := os.Mkdir(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(recordings, "segment.mp3")
	if err := os.WriteFile(path, []byte("synthetic original"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','2026-01-01');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(1,1,'segment.mp3',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:01Z','completed','2026-01-01')`, path); err != nil {
		t.Fatal(err)
	}
	s := New(db, recordings, filepath.Join(dir, "exports"), false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	fake := &fakeArchive{}
	s.Archive = fake
	payload := `{"item_id":"example-item","title":"Test","description":"Example","rights_confirmed":true}`
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/segments/1/publish", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		req.Header.Set("Origin", "http://example.test")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	if w := call(payload); w.Code != http.StatusNotFound {
		t.Fatalf("unattested segment accepted: %d", w.Code)
	}
	if _, err := db.Exec("INSERT INTO go_finalized_segments VALUES(1,?,?)", info.Size(), info.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if w := call(strings.Replace(payload, `"rights_confirmed":true`, `"rights_confirmed":false`, 1)); w.Code != http.StatusBadRequest {
		t.Fatalf("missing rights=%d", w.Code)
	}
	if w := call(payload); w.Code != http.StatusAccepted {
		t.Fatalf("publish=%d %s", w.Code, w.Body)
	}
	if w := call(payload); w.Code != http.StatusConflict {
		t.Fatalf("duplicate=%d", w.Code)
	}
	if fake.uploads != 0 {
		t.Fatal("request performed upload")
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM go_archive_segment_jobs").Scan(&status); err != nil || status != "staged" || fake.uploads != 1 {
		t.Fatalf("status=%s uploads=%d err=%v", status, fake.uploads, err)
	}
	fake.verified = true
	if _, err := db.Exec("UPDATE go_archive_segment_jobs SET updated_at='2000-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT status FROM go_archive_segment_jobs").Scan(&status); err != nil || status != "verified" {
		t.Fatalf("verified status=%s err=%v", status, err)
	}
	if _, err := db.Exec("UPDATE go_archive_segment_jobs SET status='uploading'"); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if err := s.RunArchiveUploads(runCtx); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT status FROM go_archive_segment_jobs").Scan(&status); err != nil || status != "uncertain" || fake.uploads != 1 {
		t.Fatalf("restart status=%s uploads=%d err=%v", status, fake.uploads, err)
	}
	if err := os.WriteFile(path, []byte("changed original"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := call(strings.Replace(payload, "example-item", "other-item", 1)); w.Code != http.StatusAccepted {
		t.Fatalf("second queue=%d %s", w.Code, w.Body)
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT status FROM go_archive_segment_jobs WHERE item_id='other-item'").Scan(&status); err != nil || status != "failed" || fake.uploads != 1 {
		t.Fatalf("changed file status=%s uploads=%d err=%v", status, fake.uploads, err)
	}
}

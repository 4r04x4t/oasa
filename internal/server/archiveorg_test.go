package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

type fakeArchive struct {
	archiveExtras
	uploads  int
	verified bool
	options  []internetarchive.UploadOptions
}

// archiveExtras gives test fakes the Archive.org calls they do not care
// about: no item exists, nothing is over the limit, searches find nothing.
type archiveExtras struct{}

func (archiveExtras) ItemMetadata(context.Context, string) (internetarchive.Item, error) {
	return internetarchive.Item{}, nil
}

func (archiveExtras) UpdateMetadata(context.Context, string, internetarchive.Metadata) (string, error) {
	return "", nil
}

func (archiveExtras) CheckLimit(context.Context, string) (bool, error) { return false, nil }

func (archiveExtras) SearchSource(context.Context, string) ([]internetarchive.SearchHit, error) {
	return nil, nil
}

func (f *fakeArchive) UploadWith(ctx context.Context, item, name, path string, m internetarchive.Metadata, opts internetarchive.UploadOptions) error {
	f.options = append(f.options, opts)
	return f.Upload(ctx, item, name, path, m)
}

func (f *fakeArchive) Upload(context.Context, string, string, string, internetarchive.Metadata) error {
	f.uploads++
	return nil
}

func (f *fakeArchive) Verify(context.Context, string, string, string, int64) (bool, error) {
	return f.verified, nil
}

func TestArchivePublishingRequiresRightsAndVerifiesIngestion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	exports := filepath.Join(dir, "exports")
	if err := os.Mkdir(exports, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(exports, "clip.mp3")
	if err := os.WriteFile(path, []byte("local audio fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','2026-01-01');
		INSERT INTO export_jobs(id,station_id,start_time,end_time,format,output_path,status,created_at)
		VALUES('go-test',1,'2026-01-01','2026-01-02','mp3',?,'completed','2026-01-01')`, path); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", exports, false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	fake := &fakeArchive{}
	call := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/exports/go-test/publish", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		req.Header.Set("Origin", "http://example.test")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	payload := `{"item_id":"example-item","title":"Test","description":"Example","rights_confirmed":true}`
	if w := call(payload); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured=%d", w.Code)
	}
	s.Archive = fake
	if w := call(strings.Replace(payload, `"rights_confirmed":true`, `"rights_confirmed":false`, 1)); w.Code != http.StatusBadRequest {
		t.Fatalf("missing rights=%d", w.Code)
	}
	if w := call(strings.Replace(payload, `"example-item"`, `"Example-Item"`, 1)); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "Invalid Archive.org item identifier: 1 to 100 lowercase") {
		t.Fatalf("uppercase identifier=%d %s", w.Code, w.Body)
	}
	if w := call(payload); w.Code != http.StatusAccepted {
		t.Fatalf("publish=%d %s", w.Code, w.Body)
	}
	if w := call(payload); w.Code != http.StatusConflict {
		t.Fatalf("duplicate publication=%d", w.Code)
	}
	if fake.uploads != 0 {
		t.Fatal("web request performed an upload")
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	assertArchiveState(t, db, "staged")
	if fake.uploads != 1 {
		t.Fatalf("upload count=%d", fake.uploads)
	}
	for _, verified := range []bool{false, true} {
		fake.verified = verified
		// Verification backs off per job (next_check_at); the test skips the wait.
		if _, err := db.Exec("UPDATE go_archive_jobs SET updated_at='2000-01-01T00:00:00Z',next_check_at=''"); err != nil {
			t.Fatal(err)
		}
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
		want := "staged"
		if verified {
			want = "verified"
		}
		assertArchiveState(t, db, want)
	}
	if _, err := db.Exec("UPDATE go_archive_jobs SET status='uploading'"); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := s.RunArchiveUploads(runCtx); err != nil {
		t.Fatal(err)
	}
	assertArchiveState(t, db, "uncertain")
	if fake.uploads != 1 {
		t.Fatal("interrupted upload was replayed")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "local audio fixture" {
		t.Fatal("local audio changed or removed")
	}
}

func assertArchiveState(t *testing.T, db *sql.DB, want string) {
	t.Helper()
	var got string
	if err := db.QueryRow("SELECT status FROM go_archive_jobs").Scan(&got); err != nil || got != want {
		t.Fatalf("state=%s want=%s error=%v", got, want, err)
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestQueuedExportAndAuthenticatedDownload(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	recordings, exports := filepath.Join(dir, "recordings"), filepath.Join(dir, "exports")
	if err := os.MkdirAll(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(ctx, db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations (id,name,slug,stream_url,created_at) VALUES (1,'Test','test','https://invalid.example','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		path := filepath.Join(recordings, strconv.Itoa(i)+".wav")
		out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(440+i*440)+":duration=1", "-c:a", "pcm_s16le", path).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v: %s", err, out)
		}
		start := "2026-01-01T00:00:0" + strconv.Itoa(i) + "Z"
		end := "2026-01-01T00:00:0" + strconv.Itoa(i+1) + "Z"
		if _, err := db.Exec(`INSERT INTO segments (station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
			VALUES (1,?,?,?,?,1,'completed',?)`, filepath.Base(path), path, start, end, start); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, recordings, exports, false)
	login := httptest.NewRequest("POST", "http://example.test/api/auth/login", strings.NewReader(`{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`))
	login.Header.Set("Origin", "http://example.test")
	lw := httptest.NewRecorder()
	s.ServeHTTP(lw, login)
	if lw.Code != http.StatusOK {
		t.Fatalf("login: %d", lw.Code)
	}
	cookie := lw.Result().Cookies()[0]
	body := `{"station_id":1,"start_time":"2026-01-01T00:00:00.5Z","end_time":"2026-01-01T00:00:01.5Z","format":"mp3"}`
	req := httptest.NewRequest("POST", "http://example.test/api/exports/slice", strings.NewReader(body))
	req.AddCookie(cookie)
	req.Header.Set("Origin", "http://example.test")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var job struct {
		ID string `json:"id"`
	}
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &job) != nil || job.ID == "" {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	if err := s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM export_jobs WHERE id=?", job.ID).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	download := func(auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://example.test/api/exports/"+job.ID+"/download", nil)
		if auth {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	if got := download(false).Code; got != http.StatusUnauthorized {
		t.Fatalf("public download=%d", got)
	}
	w = download(true)
	if w.Code != http.StatusOK || w.Body.Len() == 0 {
		t.Fatalf("download=%d bytes=%d", w.Code, w.Body.Len())
	}
	shareReq := httptest.NewRequest("POST", "http://example.test/api/exports/"+job.ID+"/share", strings.NewReader(`{"ttl_seconds":60}`))
	shareReq.Header.Set("Origin", "http://example.test")
	shareReq.AddCookie(cookie)
	shareResponse := httptest.NewRecorder()
	s.ServeHTTP(shareResponse, shareReq)
	var share struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	if shareResponse.Code != http.StatusCreated || json.Unmarshal(shareResponse.Body.Bytes(), &share) != nil || share.ID == "" || share.Path == "" {
		t.Fatalf("share=%d %s", shareResponse.Code, shareResponse.Body)
	}
	shared := func() int {
		req := httptest.NewRequest("GET", "http://example.test"+share.Path, nil)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w.Code
	}
	if got := shared(); got != http.StatusOK {
		t.Fatalf("shared download=%d", got)
	}
	var hash string
	if err := db.QueryRow("SELECT token_hash FROM share_tokens WHERE id=?", share.ID).Scan(&hash); err != nil || strings.Contains(share.Path, hash) {
		t.Fatalf("invalid stored share hash: %v", err)
	}
	if _, err := db.Exec("UPDATE share_tokens SET expires_at='2000-01-01T00:00:00Z' WHERE id=?", share.ID); err != nil {
		t.Fatal(err)
	}
	if got := shared(); got != http.StatusNotFound {
		t.Fatalf("expired share=%d", got)
	}
	revoke := httptest.NewRequest("DELETE", "http://example.test/api/shares/"+share.ID, nil)
	revoke.Header.Set("Origin", "http://example.test")
	revoke.AddCookie(cookie)
	revoked := httptest.NewRecorder()
	s.ServeHTTP(revoked, revoke)
	if revoked.Code != http.StatusOK || shared() != http.StatusNotFound {
		t.Fatalf("revoke=%d", revoked.Code)
	}
	output := filepath.Join(exports, job.ID+".mp3")
	probed, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", output).Output()
	if err != nil {
		t.Fatal(err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(probed)), 64)
	if err != nil || duration < 0.95 || duration > 1.1 {
		t.Fatalf("duration=%q err=%v", probed, err)
	}
	before, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE export_jobs SET status='pending' WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	var recoveredSize int64
	if err := db.QueryRow("SELECT status,file_size FROM export_jobs WHERE id=?", job.ID).Scan(&status, &recoveredSize); err != nil ||
		status != "completed" || recoveredSize != int64(len(before)) {
		t.Fatalf("recovered status=%s size=%d err=%v", status, recoveredSize, err)
	}
	after, err := os.ReadFile(output)
	if err != nil || string(after) != string(before) {
		t.Fatal("recovery altered published clip")
	}
	if err := os.WriteFile(output, []byte("unrelated content"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE export_jobs SET status='pending' WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	after, err = os.ReadFile(output)
	if err != nil || string(after) != "unrelated content" {
		t.Fatal("mismatched destination was overwritten")
	}
	if err := db.QueryRow("SELECT status FROM export_jobs WHERE id=?", job.ID).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("mismatched export status=%s err=%v", status, err)
	}
}

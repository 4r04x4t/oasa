package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

// Every clip must be reachable from the clip list: the newest 100 come
// first, the answer says how many there are, and page=N returns the rest.
func TestClipListReachesClipsBeyondTheNewestHundred(t *testing.T) {
	env := newClipTestEnv(t)
	const clips = 103
	for i := 0; i < clips; i++ {
		// All clips are made in the same second: the order must still be fixed.
		at := clipBase.Format(time.RFC3339Nano)
		if _, err := env.db.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at,output_path) VALUES(?,1,?,?,'completed',?,'x.mp3')`,
			fmt.Sprintf("go-%03d", i), at, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.db.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-gone',1,'x','x','deleted','2026-02-01')`); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for page, first := range map[string]string{"": "go-102", "?page=1": "go-102", "?page=2": "go-002", "?page=3": ""} {
		w := env.call(http.MethodGet, "/api/exports"+page, "", "admin")
		var out struct {
			Jobs []struct {
				ID string `json:"id"`
			} `json:"jobs"`
			Total    int `json:"total"`
			PageSize int `json:"page_size"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("page %q: %d %v", page, w.Code, err)
		}
		if out.Total != clips || out.PageSize != 100 {
			t.Errorf("page %q: total %d of %d, pages of %d: the list does not say that it is cut", page, out.Total, clips, out.PageSize)
		}
		if got := append(out.Jobs, struct {
			ID string `json:"id"`
		}{})[0].ID; got != first {
			t.Errorf("page %q starts with %q, not %q", page, got, first)
		}
		for _, job := range out.Jobs {
			seen[job.ID] = true
		}
	}
	if len(seen) != clips {
		t.Errorf("%d of %d clips can be listed", len(seen), clips)
	}
	for _, page := range []string{"0", "-1", "x", "1.5", "99999999999999999999"} {
		if w := env.call(http.MethodGet, "/api/exports?page="+page, "", "admin"); w.Code != http.StatusBadRequest {
			t.Errorf("page=%s: %d", page, w.Code)
		}
	}
}

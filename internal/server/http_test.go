package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuthenticatedTimelineAndRanges(t *testing.T) {
	dir := t.TempDir()
	recordings := filepath.Join(dir, "recordings")
	if err := os.MkdirAll(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations (id,name,slug,stream_url,created_at) VALUES (1,'Test','test','https://invalid.example','2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(recordings, "part.mp3")
	if err := os.WriteFile(file, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO segments (id,station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
		VALUES (1,1,'part.mp3',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:02Z',2,'completed','2026-01-01T00:00:00Z')`, file); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO metadata_logs (station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES (1,'Example','Track','Example - Track','2026-01-01T00:00:00.5Z',1767225600.5,0,'2026-01-01T00:00:00.5Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,1767225600,1767225601.5)`); err != nil {
		t.Fatal(err)
	}
	s := New(db, recordings, filepath.Join(dir, "exports"), false)
	request := func(method, path, body string, cookie *http.Cookie, origin, byteRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	for _, path := range []string{"/api/stations", "/api/timeshift/timeline?station_id=1", "/api/timeshift/resolve?station_id=1", "/api/timeshift/segment/1"} {
		if got := request("GET", path, "", nil, "", "").Code; got != http.StatusUnauthorized {
			t.Fatalf("%s without login: %d", path, got)
		}
	}
	login := `{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`
	if got := request("POST", "/api/auth/login", login, nil, "http://attacker.test", "").Code; got != http.StatusForbidden {
		t.Fatalf("cross-origin login=%d", got)
	}
	response := request("POST", "/api/auth/login", login, nil, "http://example.test", "")
	if response.Code != http.StatusOK || len(response.Result().Cookies()) != 1 {
		t.Fatalf("login=%d %s", response.Code, response.Body)
	}
	cookie := response.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("insecure session cookie")
	}
	response = request("GET", "/api/timeshift/segment/1", "", cookie, "", "bytes=2-5")
	if response.Code != http.StatusPartialContent || response.Body.String() != "2345" {
		t.Fatalf("range=%d body=%q", response.Code, response.Body)
	}
	response = request("GET", "/api/timeshift/segment/1", "", cookie, "", "bytes=99-100")
	if response.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range=%d", response.Code)
	}
	response = request("GET", "/api/timeshift/resolve?station_id=1&target_time=2026-01-01T00:00:01Z", "", cookie, "", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"offset_seconds":1`) ||
		!strings.Contains(response.Body.String(), `"track_status":"observed"`) || !strings.Contains(response.Body.String(), `"title":"Track"`) {
		t.Fatalf("resolve=%d %s", response.Code, response.Body)
	}
	response = request("GET", "/api/timeshift/resolve?station_id=1&target_time=2026-01-01T00:00:01.8Z", "", cookie, "", "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"track_status":"unknown"`) {
		t.Fatalf("metadata coverage gap=%d %s", response.Code, response.Body)
	}
	response = request("GET", "/api/timeshift/resolve?station_id=1&target_time=2026-01-01T00:00:03Z", "", cookie, "", "")
	if response.Code != http.StatusNotFound {
		t.Fatalf("gap=%d", response.Code)
	}
	outside := filepath.Join(dir, "private.txt")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE segments SET filepath=? WHERE id=1", outside); err != nil {
		t.Fatal(err)
	}
	if got := request("GET", "/api/timeshift/segment/1", "", cookie, "", "").Code; got != http.StatusNotFound {
		t.Fatalf("outside path=%d", got)
	}
	if got := request("POST", "/api/auth/logout", "", cookie, "http://attacker.test", "").Code; got != http.StatusForbidden {
		t.Fatalf("cross-origin logout=%d", got)
	}
	if got := request("POST", "/api/auth/logout", "", cookie, "http://example.test", "").Code; got != http.StatusOK {
		t.Fatalf("logout=%d", got)
	}
	if got := request("GET", "/api/auth/me", "", cookie, "", "").Code; got != http.StatusUnauthorized {
		t.Fatalf("revoked session=%d", got)
	}
}

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestHealthRequiresLoginAndReportsMissingTools(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, dir, dir, false)
	s.sessions["user"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s.FFmpeg, s.FFprobe = binary, binary
	call := func(authorized bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/health", nil)
		if authorized {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "user"})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := call(false); w.Code != http.StatusUnauthorized {
		t.Fatalf("public health=%d", w.Code)
	}
	if w := call(true); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"storage_status":`) {
		t.Fatalf("health=%d %s", w.Code, w.Body)
	}
	s.FFprobe = "/nonexistent/oasa-test-ffprobe"
	if w := call(true); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing media tool=%d", w.Code)
	}
}

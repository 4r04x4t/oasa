package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEditStationKeepsIdentityAndRequiresAdmin(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'Old','old','https://invalid.example',0,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	body := `{"name":"New","slug":"old","stream_url":"https://example.test/stream","description":"test","mode":"transcode","transcode_codec":"mp3","bitrate":"128k","segment_minutes":15,"auto_start":false,"retention_days":30}`
	request := func(token, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/stations/1/settings", strings.NewReader(payload))
		req.Header.Set("Origin", "http://example.test")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	if w := request("viewer", body); w.Code != http.StatusForbidden {
		t.Fatalf("viewer update=%d", w.Code)
	}
	if w := request("admin", strings.Replace(body, `"slug":"old"`, `"slug":"new"`, 1)); w.Code != http.StatusNotFound {
		t.Fatalf("slug change=%d", w.Code)
	}
	if w := request("admin", strings.Replace(body, "https://example.test/stream", "file:///etc/passwd", 1)); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid URL=%d", w.Code)
	}
	if w := request("admin", body); w.Code != http.StatusOK {
		t.Fatalf("edit=%d %s", w.Code, w.Body)
	}
	var name, slug string
	if err := db.QueryRow("SELECT name,slug FROM stations WHERE id=1").Scan(&name, &slug); err != nil || name != "New" || slug != "old" {
		t.Fatalf("name=%q slug=%q err=%v", name, slug, err)
	}
}

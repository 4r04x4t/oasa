package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCreateStationRequiresAdminAndValidSettings(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	body := `{"name":"Local","slug":"local","stream_url":"http://127.0.0.1:8000/stream","description":"","mode":"bypass","transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":false,"retention_days":30}`
	request := func(token, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/stations", strings.NewReader(payload))
		req.Header.Set("Origin", "http://example.test")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	if w := request("", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous creation=%d", w.Code)
	}
	if w := request("viewer", body); w.Code != http.StatusForbidden {
		t.Fatalf("viewer creation=%d", w.Code)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"local"`, `"../outside"`, 1),
		strings.Replace(body, "http://127.0.0.1:8000/stream", "http://user:password@localhost/stream", 1),
		strings.Replace(body, `"segment_minutes":5`, `"segment_minutes":0`, 1),
		strings.Replace(body, `"transcode_codec":"opus"`, `"transcode_codec":"unknown"`, 1),
	} {
		if w := request("admin", invalid); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid station accepted: %d %s", w.Code, w.Body)
		}
	}
	if w := request("admin", body); w.Code != http.StatusCreated {
		t.Fatalf("valid station=%d %s", w.Code, w.Body)
	}
	if w := request("admin", body); w.Code != http.StatusConflict {
		t.Fatalf("duplicate slug=%d", w.Code)
	}
	var count, autoStart, recording int
	if err := db.QueryRow("SELECT count(*),auto_start,is_recording FROM stations WHERE slug='local'").Scan(&count, &autoStart, &recording); err != nil ||
		count != 1 || autoStart != 0 || recording != 0 {
		t.Fatalf("station count=%d autostart=%d recording=%d err=%v", count, autoStart, recording, err)
	}
}

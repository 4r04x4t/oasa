package server

import (
	"context"
	"database/sql"
	"fmt"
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

// declareStations applies station specifications the way OASA_STATIONS and
// the configuration import do: one with a long retention period and one with
// an ignore pattern that only RE2 accepts.
func declareStations(t *testing.T, db *sql.DB) {
	t.Helper()
	specs, err := ParseStationSpecs(`[{"slug":"long","name":"Long","url":"https://invalid.example/long","retention":{"days":1000,"enabled":false}},
		{"slug":"jingles","name":"Jingles","url":"https://invalid.example/jingles","title_ignore":["(?i)jingle"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncStations(t.Context(), db, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// The settings API must take back the retention period it reports for a
// station that was declared with more than 365 days, up to the 3650 days
// that a declaration allows.
func TestStationSettingsAcceptADeclaredRetentionPeriod(t *testing.T) {
	s := streamTestServer(t)
	declareStations(t, s.DB)
	var id int64
	if err := s.DB.QueryRow(`SELECT id FROM stations WHERE slug='long' AND retention_days=1000`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for days, want := range map[int]int{1000: http.StatusOK, 3650: http.StatusOK, 3651: http.StatusBadRequest} {
		code, out := adminCall(t, s, "POST", fmt.Sprintf("/api/stations/%d/settings", id), fmt.Sprintf(`{"name":"Long","slug":"long",
			"stream_url":"https://invalid.example/long","description":"new text","mode":"bypass","transcode_codec":"mp3","bitrate":"128k",
			"segment_minutes":5,"retention_days":%d,"auto_start":false,"retention_enabled":false}`, days))
		if code != want {
			t.Errorf("description change with %d days retention: %d %v, want %d", days, code, out, want)
		}
	}
}

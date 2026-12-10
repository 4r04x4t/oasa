package server

import (
	"context"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTrackExportIsPrivateAndEscapesSpreadsheetFormulas(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','2026-01-01');
		INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES(1,'=formula','ti'||char(10)||'tle','line1'||char(10)||'line2','2026-01-01T00:00:00Z',1767225600,0,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["user"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	call := func(format string, authorized bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/timeshift/tracks/export?station_id=1&date=2026-01-01&format="+format, nil)
		if authorized {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "user"})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := call("csv", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("public export=%d", w.Code)
	}
	w := call("csv", true)
	records, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if w.Code != http.StatusOK || err != nil || len(records) != 2 || records[1][1] != "'=formula" || records[1][3] != "line1\nline2" {
		t.Fatalf("CSV=%d records=%v error=%v", w.Code, records, err)
	}
	w = call("txt", true)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "=formula - ti tle\n") {
		t.Fatalf("text export=%d %q", w.Code, w.Body)
	}
}

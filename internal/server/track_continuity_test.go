package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHistoricalTitleContinuesAcrossSegmentsButNotGaps(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at)
		VALUES(1,'Test','test','https://invalid.example','2026-01-01');
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at) VALUES
		(1,'a','a','2026-01-01T00:00:00Z','2026-01-01T00:00:02Z','completed','2026-01-01'),
		(1,'b','b','2026-01-01T00:00:02Z','2026-01-01T00:00:04Z','completed','2026-01-01'),
		(1,'c','c','2026-01-01T00:00:05Z','2026-01-01T00:00:07Z','completed','2026-01-01');
		INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at)
		VALUES(1,'Same title','2026-01-01T00:00:01Z',1767225601,'2026-01-01');
		INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,1767225600,1767225607)`)
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	check := func(at, expected string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://example.test/api/timeshift/resolve?station_id=1&target_time="+at, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), expected) {
			t.Fatalf("resolve %s: %d %s", at, w.Code, w.Body)
		}
	}
	check("2026-01-01T00:00:03Z", `"raw_text":"Same title"`)
	check("2026-01-01T00:00:06Z", `"track_status":"unknown"`)
}

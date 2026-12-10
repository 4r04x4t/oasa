package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

var timelineDay = time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)

// timelineServer seeds one station (segment_minutes=5) with four segments
// on 2026-12-09: 00:00–00:05, 00:05–00:10, a 2-minute gap, 00:12–00:15
// (salvaged) and 00:15–00:20; metadata coverage from 23:50 the day before
// to 00:30, and titles at 23:55 the day before and at 00:10.
func timelineServer(t *testing.T) (*Server, *sql.DB) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	at := func(d time.Duration) string { return timelineDay.Add(d).Format(time.RFC3339Nano) }
	epoch := func(d time.Duration) float64 { return epochSeconds(timelineDay.Add(d)) }
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at)
		VALUES(1,'Test','test','https://invalid.example',5,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	for i, span := range [][2]time.Duration{{0, 5 * time.Minute}, {5 * time.Minute, 10 * time.Minute},
		{12 * time.Minute, 15 * time.Minute}, {15 * time.Minute, 20 * time.Minute}} {
		if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
			VALUES(?,1,'a.mp3','/nonexistent/a.mp3',?,?,'completed','2026-01-01')`, i+1, at(span[0]), at(span[1])); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO go_salvaged_segments VALUES(3,'partial segment of an interrupted run','2026-01-01');
		INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?);
		INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES(1,'','Before','Before',?,?,0,'2026-01-01'),(1,'','Inside','Inside',?,?,0,'2026-01-01')`,
		epoch(-10*time.Minute), epoch(30*time.Minute), at(-5*time.Minute), epoch(-5*time.Minute), at(10*time.Minute), epoch(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s, db
}

func timelineGet(t *testing.T, s *Server, query string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/timeshift/timeline?"+query, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: %v %s", query, err, w.Body)
	}
	return w.Code, body
}

func timelineStamp(d time.Duration) string { return timelineDay.Add(d).Format(time.RFC3339Nano) }

func TestTimelineWindowFields(t *testing.T) {
	s, _ := timelineServer(t)
	code, body := timelineGet(t, s, "station_id=1&date=2026-12-09")
	if code != http.StatusOK {
		t.Fatalf("status %d %v", code, body)
	}
	want := map[string]any{"start": timelineStamp(0), "end": timelineStamp(24 * time.Hour)}
	if !reflect.DeepEqual(body["window"], want) {
		t.Fatalf("window %v", body["window"])
	}
	wantBands := []any{
		map[string]any{"start": timelineStamp(0), "end": timelineStamp(10 * time.Minute), "kind": "recorded"},
		map[string]any{"start": timelineStamp(12 * time.Minute), "end": timelineStamp(15 * time.Minute), "kind": "salvaged"},
		map[string]any{"start": timelineStamp(15 * time.Minute), "end": timelineStamp(20 * time.Minute), "kind": "recorded"},
	}
	if !reflect.DeepEqual(body["bands"], wantBands) {
		t.Fatalf("bands %v", body["bands"])
	}
	wantGaps := []any{
		map[string]any{"start": timelineStamp(10 * time.Minute), "end": timelineStamp(12 * time.Minute)},
		map[string]any{"start": timelineStamp(20 * time.Minute), "end": timelineStamp(24 * time.Hour)},
	}
	if !reflect.DeepEqual(body["gaps"], wantGaps) {
		t.Fatalf("gaps %v", body["gaps"])
	}
	if body["recorded_sec"] != float64(18*60) {
		t.Fatalf("recorded_sec %v", body["recorded_sec"])
	}
	coverage := []any{map[string]any{"start": timelineStamp(0), "end": timelineStamp(30 * time.Minute)}}
	if !reflect.DeepEqual(body["metadata_coverage"], coverage) || body["metadata_coverage_truncated"] != false {
		t.Fatalf("coverage %v %v", body["metadata_coverage"], body["metadata_coverage_truncated"])
	}
	before, _ := body["track_before"].(map[string]any)
	if before == nil || before["raw_text"] != "Before" {
		t.Fatalf("track_before %v", body["track_before"])
	}
	tracks, _ := body["tracks"].([]any)
	if len(tracks) != 1 || tracks[0].(map[string]any)["raw_text"] != "Inside" {
		t.Fatalf("tracks %v", body["tracks"])
	}
	if body["recording"] != false || body["pending"] != nil {
		t.Fatalf("recording %v pending %v", body["recording"], body["pending"])
	}
	if _, ok := body["now"].(string); !ok {
		t.Fatalf("now %v", body["now"])
	}
	if segments, _ := body["segments"].([]any); len(segments) != 4 {
		t.Fatalf("segments %v", body["segments"])
	}
}

func TestTimelineFromTo(t *testing.T) {
	s, _ := timelineServer(t)
	_, day := timelineGet(t, s, "station_id=1&date=2026-12-09")
	query := url.Values{"station_id": {"1"}, "from": {timelineStamp(0)}, "to": {timelineStamp(24 * time.Hour)}}
	code, body := timelineGet(t, s, query.Encode())
	if code != http.StatusOK || !reflect.DeepEqual(body["bands"], day["bands"]) || !reflect.DeepEqual(body["window"], day["window"]) {
		t.Fatalf("from/to differs from date: %d %v", code, body)
	}
	// A window with an offset is echoed in UTC.
	query = url.Values{"station_id": {"1"}, "from": {"2026-12-09T01:00:00+01:00"}, "to": {"2026-12-09T00:11:00Z"}}
	code, body = timelineGet(t, s, query.Encode())
	if code != http.StatusOK || !reflect.DeepEqual(body["window"], map[string]any{"start": timelineStamp(0), "end": timelineStamp(11 * time.Minute)}) {
		t.Fatalf("offset window: %d %v", code, body["window"])
	}
	if gaps := body["gaps"].([]any); len(gaps) != 1 || gaps[0].(map[string]any)["end"] != timelineStamp(11*time.Minute) {
		t.Fatalf("clipped gaps %v", gaps)
	}
	query = url.Values{"station_id": {"1"}, "from": {timelineStamp(0)}, "to": {timelineStamp(25 * time.Hour)}}
	if code, body := timelineGet(t, s, query.Encode()); code != http.StatusOK {
		t.Fatalf("25 h: %d %v", code, body)
	}
	query = url.Values{"station_id": {"1"}, "from": {timelineStamp(0)}, "to": {timelineStamp(50 * time.Hour)}}
	if code, body := timelineGet(t, s, query.Encode()); code != http.StatusBadRequest || body["detail"] != "The time range can be at most 49 hours" {
		t.Fatalf("50 h: %d %v", code, body)
	}
	for _, bad := range []url.Values{
		{"station_id": {"1"}, "from": {timelineStamp(0)}},
		{"station_id": {"1"}, "to": {timelineStamp(0)}},
		{"station_id": {"1"}, "from": {timelineStamp(time.Hour)}, "to": {timelineStamp(time.Hour)}},
		{"station_id": {"1"}, "from": {timelineStamp(time.Hour)}, "to": {timelineStamp(0)}},
		{"station_id": {"1"}, "from": {"yesterday"}, "to": {timelineStamp(0)}},
		{"station_id": {"1"}, "date": {"2026-12-09"}, "from": {timelineStamp(0)}, "to": {timelineStamp(time.Hour)}},
	} {
		if code, body := timelineGet(t, s, bad.Encode()); code != http.StatusBadRequest || body["detail"] != "Invalid time range" {
			t.Errorf("%v: %d %v", bad, code, body)
		}
	}
	if code, body := timelineGet(t, s, "station_id=1&date=2026-12-9"); code != http.StatusBadRequest || body["detail"] != "Invalid date" {
		t.Fatalf("bad date: %d %v", code, body)
	}
}

func TestTimelineLegacyShapeWithoutWindow(t *testing.T) {
	s, _ := timelineServer(t)
	code, body := timelineGet(t, s, "station_id=1")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, key := range []string{"window", "bands", "gaps", "pending", "now", "recording", "recorded_sec", "metadata_coverage",
		"metadata_coverage_truncated", "track_before"} {
		if _, ok := body[key]; ok {
			t.Errorf("legacy response has %q", key)
		}
	}
	for _, key := range []string{"station", "segments", "tracks", "tracks_truncated", "earliest_time", "latest_time",
		"total_segments", "total_duration_sec"} {
		if _, ok := body[key]; !ok {
			t.Errorf("legacy response lacks %q", key)
		}
	}
	if tracks := body["tracks"].([]any); len(tracks) != 2 {
		t.Fatalf("legacy tracks %v", tracks)
	}
}

func TestTimelinePendingTail(t *testing.T) {
	s, db := timelineServer(t)
	s.Recorders = stateRecorder{1: "recording"}
	// The last segment ends at 00:20; make it end at 00:14:30 instead.
	if _, err := db.Exec(`DELETE FROM segments WHERE id=4; UPDATE segments SET end_time=? WHERE id=3`, timelineStamp(14*time.Minute+30*time.Second)); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return timelineDay.Add(20 * time.Minute) }
	_, body := timelineGet(t, s, "station_id=1&date=2026-12-09")
	want := map[string]any{"start": timelineStamp(14*time.Minute + 30*time.Second), "end": timelineStamp(20 * time.Minute)}
	if body["recording"] != true || !reflect.DeepEqual(body["pending"], want) {
		t.Fatalf("pending %v recording %v", body["pending"], body["recording"])
	}
	if body["now"] != timelineStamp(20*time.Minute) {
		t.Fatalf("now %v", body["now"])
	}
	// A long outage before now is a gap, not a part in progress.
	if _, err := db.Exec(`DELETE FROM segments; INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(1,'a.mp3','/nonexistent/a.mp3',?,?,'completed','2026-01-01')`, timelineStamp(-2*time.Hour), timelineStamp(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, body = timelineGet(t, s, "station_id=1&date=2026-12-09")
	want = map[string]any{"start": timelineStamp(10 * time.Minute), "end": timelineStamp(20 * time.Minute)}
	if !reflect.DeepEqual(body["pending"], want) {
		t.Fatalf("pending after an outage %v", body["pending"])
	}
	// A past day has no pending part.
	_, body = timelineGet(t, s, "station_id=1&date=2026-12-08")
	if body["pending"] != nil {
		t.Fatalf("past day pending %v", body["pending"])
	}
	if !strings.HasPrefix(body["window"].(map[string]any)["start"].(string), "2026-12-08") {
		t.Fatalf("window %v", body["window"])
	}
}

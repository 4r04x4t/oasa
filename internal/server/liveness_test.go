package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

type stateRecorder map[int64]string

func (r stateRecorder) Start(int64) error                 { return errors.New("not used") }
func (r stateRecorder) Stop(context.Context, int64) error { return errors.New("not used") }
func (r stateRecorder) Snapshot(id int64) (string, string, string) {
	if state, ok := r[id]; ok {
		return state, "", ""
	}
	return "stopped", "", ""
}
func (r stateRecorder) CurrentTrack(int64) (string, *metadata.Track, string) {
	return "stopped", nil, ""
}
func (r stateRecorder) SetProfile(context.Context, int64, string) error { return nil }

type recordedNotifier struct {
	messages []string
	fail     bool
}

func (n *recordedNotifier) Notify(_ context.Context, text string) error {
	n.messages = append(n.messages, text)
	if n.fail {
		return errors.New("delivery uncertain")
	}
	return nil
}

func livenessServer(t *testing.T) (*Server, *time.Time) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, "", "", false)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	return s, &now
}

func addSegment(t *testing.T, s *Server, station int64, createdAt string) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
		VALUES(?,'a.mp3','/nonexistent/a.mp3',?,?,60,'completed',?)`, station, createdAt, createdAt, createdAt); err != nil {
		t.Fatal(err)
	}
}

func livenessByID(t *testing.T, s *Server) map[int64]StationLiveness {
	t.Helper()
	stations, err := s.RecordingLiveness(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	result := make(map[int64]StationLiveness)
	for _, station := range stations {
		result[station.ID] = station
	}
	return result
}

func TestRecordingLivenessStates(t *testing.T) {
	s, now := livenessServer(t)
	// 1: intent to record; 2: autostarted (no intent) but failed;
	// 3: intent to stop although the recorder still runs; 4: never started.
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES
		(1,'One','one','https://invalid.example',5,'2026-01-01'),
		(2,'Two','two','https://invalid.example',1,'2026-01-01'),
		(3,'Three','three','https://invalid.example',5,'2026-01-01'),
		(4,'Four','four','https://invalid.example',5,'2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1),(3,0)`); err != nil {
		t.Fatal(err)
	}
	s.Recorders = stateRecorder{1: "recording", 2: "failed", 3: "recording"}
	// A legacy Python segment from long ago must not count as progress.
	addSegment(t, s, 1, "2025-10-12T03:22:11.123456+00:00")

	got := livenessByID(t, s)
	if got[1].State != "waiting" || got[2].State != "waiting" || got[3].State != "idle" || got[4].State != "idle" {
		t.Fatalf("initial states: %+v", got)
	}
	if got[1].LastSegmentAt == nil || got[1].LastSegmentAt.Year() != 2025 {
		t.Fatalf("legacy timestamp not parsed: %+v", got[1])
	}
	if got[1].StaleAfterSeconds != 12*60 || got[2].StaleAfterSeconds != 4*60 {
		t.Fatalf("thresholds: %d %d", got[1].StaleAfterSeconds, got[2].StaleAfterSeconds)
	}

	*now = now.Add(5 * time.Minute)
	got = livenessByID(t, s)
	if got[1].State != "waiting" || got[2].State != "stale" {
		t.Fatalf("after 5 minutes: %+v", got)
	}

	*now = now.Add(8 * time.Minute)
	got = livenessByID(t, s)
	if got[1].State != "stale" {
		t.Fatalf("station 1 after 13 minutes: %+v", got[1])
	}

	addSegment(t, s, 1, now.Add(-time.Minute).Format(time.RFC3339Nano))
	got = livenessByID(t, s)
	if got[1].State != "ok" {
		t.Fatalf("fresh segment not recognised: %+v", got[1])
	}

	// Stopping the intent forgets the watch; a new start gets a new grace period.
	if _, err := s.DB.Exec("UPDATE go_station_intents SET desired=0 WHERE station_id=1"); err != nil {
		t.Fatal(err)
	}
	if got = livenessByID(t, s); got[1].State != "idle" {
		t.Fatalf("stopped station: %+v", got[1])
	}
	*now = now.Add(time.Hour)
	if _, err := s.DB.Exec("UPDATE go_station_intents SET desired=1 WHERE station_id=1"); err != nil {
		t.Fatal(err)
	}
	if got = livenessByID(t, s); got[1].State != "waiting" {
		t.Fatalf("restarted station: %+v", got[1])
	}
}

func TestRecordingLivenessWithoutRecorderManager(t *testing.T) {
	s, now := livenessServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'One','one','https://invalid.example','2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	livenessByID(t, s)
	*now = now.Add(time.Hour)
	if got := livenessByID(t, s); got[1].State != "stale" || got[1].RecorderState != "unavailable" {
		t.Fatalf("missing manager: %+v", got[1])
	}
}

func TestSummarizeLiveness(t *testing.T) {
	for _, test := range []struct {
		states []string
		want   string
	}{
		{nil, "idle"},
		{[]string{"idle"}, "idle"},
		{[]string{"ok", "idle"}, "ok"},
		{[]string{"ok", "waiting"}, "starting"},
		{[]string{"waiting", "stale", "ok"}, "degraded"},
	} {
		var stations []StationLiveness
		for _, state := range test.states {
			stations = append(stations, StationLiveness{State: state})
		}
		if got := summarizeLiveness(stations); got != test.want {
			t.Errorf("%v => %s, want %s", test.states, got, test.want)
		}
	}
}

func TestLivenessAlertsOncePerTransition(t *testing.T) {
	s, now := livenessServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at)
		VALUES(1,'Night  Radio','one','https://secret-token@invalid.example/stream',1,'2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	s.Recorders = stateRecorder{1: "backoff"}
	notifier := &recordedNotifier{fail: true}
	alerted := make(map[int64]bool)
	ctx := context.Background()

	s.checkLiveness(ctx, notifier, alerted)
	if len(notifier.messages) != 0 {
		t.Fatalf("alert during grace period: %q", notifier.messages)
	}
	*now = now.Add(5 * time.Minute)
	s.checkLiveness(ctx, notifier, alerted)
	*now = now.Add(time.Minute)
	s.checkLiveness(ctx, notifier, alerted)
	if len(notifier.messages) != 1 {
		t.Fatalf("stale alerts (failed delivery must not repeat): %q", notifier.messages)
	}
	message := notifier.messages[0]
	if !strings.Contains(message, "1: Night Radio") || !strings.Contains(message, "backoff") ||
		strings.Contains(message, "secret-token") || strings.Contains(message, "invalid.example") {
		t.Fatalf("stale alert: %q", message)
	}

	addSegment(t, s, 1, now.Format(time.RFC3339Nano))
	s.checkLiveness(ctx, notifier, alerted)
	s.checkLiveness(ctx, notifier, alerted)
	if len(notifier.messages) != 2 || !strings.Contains(notifier.messages[1], "recovered") {
		t.Fatalf("recovery alerts: %q", notifier.messages)
	}

	// A station that goes stale and is then stopped by an operator is not
	// reported as recovered.
	*now = now.Add(10 * time.Minute)
	s.checkLiveness(ctx, notifier, alerted)
	if _, err := s.DB.Exec("UPDATE go_station_intents SET desired=0 WHERE station_id=1"); err != nil {
		t.Fatal(err)
	}
	s.checkLiveness(ctx, notifier, alerted)
	if len(notifier.messages) != 3 || len(alerted) != 0 {
		t.Fatalf("stop after stale: %q %v", notifier.messages, alerted)
	}

	// Without a notifier, transitions are only logged.
	if _, err := s.DB.Exec("UPDATE go_station_intents SET desired=1 WHERE station_id=1"); err != nil {
		t.Fatal(err)
	}
	s.checkLiveness(ctx, nil, alerted)
	*now = now.Add(time.Hour)
	s.checkLiveness(ctx, nil, alerted)
	if !alerted[1] {
		t.Fatal("stale transition not tracked without notifier")
	}
}

func TestLivenessMessageTruncatesLongNames(t *testing.T) {
	message := livenessMessage("en", StationLiveness{ID: 7, Name: strings.Repeat("é", 500), StaleAfterSeconds: 720}, false)
	if len([]rune(message)) > 300 || !strings.Contains(message, "…") || !strings.Contains(message, "12 minutes") {
		t.Fatalf("message: %q", message)
	}
	hungarian := livenessMessage("hu", StationLiveness{ID: 7, Name: "Rádió", StaleAfterSeconds: 720}, false)
	if !strings.HasPrefix(hungarian, "Rögzítési figyelmeztetés – 7: Rádió: 12 perce") || !strings.Contains(hungarian, "nincs ismert lezárt szegmens") {
		t.Fatalf("Hungarian message: %q", hungarian)
	}
}

func TestHealthReportsRecordingLiveness(t *testing.T) {
	s, now := livenessServer(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s.FFmpeg, s.FFprobe = binary, binary
	s.sessions["user"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at)
		VALUES(1,'One','one','https://secret-token@invalid.example/stream','2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	s.Recorders = stateRecorder{1: "recording"}
	call := func() map[string]any {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/health", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "user"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("health=%d %s", w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "secret-token") {
			t.Fatal("health exposes the stream URL")
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if body := call(); body["recording_status"] != "starting" {
		t.Fatalf("initial health: %v", body)
	}
	*now = now.Add(time.Hour)
	body := call()
	stations, _ := body["stations"].([]any)
	if body["recording_status"] != "degraded" || len(stations) != 1 {
		t.Fatalf("stale health: %v", body)
	}
	if station := stations[0].(map[string]any); station["state"] != "stale" || station["name"] != "One" {
		t.Fatalf("station: %v", station)
	}
}

func TestRecordingLivenessIgnoresSalvagedSegments(t *testing.T) {
	s, now := livenessServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at)
		VALUES(1,'One','one','https://invalid.example',1,'2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	s.Recorders = stateRecorder{1: "backoff"}
	livenessByID(t, s)
	*now = now.Add(time.Hour)
	// Recovery of an interrupted run indexes its tail now, although the
	// recorder itself produces nothing.
	addSegment(t, s, 1, now.Format(time.RFC3339Nano))
	if _, err := s.DB.Exec(`INSERT INTO go_salvaged_segments(segment_id,reason,created_at)
		SELECT id,'partial segment of an interrupted run','x' FROM segments`); err != nil {
		t.Fatal(err)
	}
	if got := livenessByID(t, s); got[1].State != "stale" || got[1].LastSegmentAt != nil {
		t.Fatalf("salvaged segment counted as progress: %+v", got[1])
	}
	addSegment(t, s, 1, now.Format(time.RFC3339Nano))
	if got := livenessByID(t, s); got[1].State != "ok" {
		t.Fatalf("recorded segment not counted: %+v", got[1])
	}
}

// Every open page asks for the health report every 10 seconds, so finding a
// station's newest segment must not sort all segments the station ever
// recorded; databases of earlier releases get the index too.
func TestLivenessDoesNotSortEverySegment(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_segments_station`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = OpenDatabase(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`EXPLAIN QUERY PLAN ` + livenessQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(step, "TEMP B-TREE") {
			t.Errorf("the liveness check sorts all segments of a station: %s", step)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

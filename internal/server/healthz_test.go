package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHealthzAnswersWithoutALogin(t *testing.T) {
	s, now := livenessServer(t)
	s.FFmpeg, s.FFprobe = "true", "true"
	ask := func() (int, string) {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.com/healthz", nil))
		return w.Code, w.Body.String()
	}
	want := func(step string, code int, body string) {
		t.Helper()
		if gotCode, gotBody := ask(); gotCode != code || gotBody != body {
			t.Fatalf("%s: %d %q, want %d %q", step, gotCode, gotBody, code, body)
		}
	}
	want("an idle server", http.StatusOK, "ok\n")

	// A recording that should run and delivers nothing.
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at)
		VALUES(1,'One','one','https://invalid.example/stream',1,'2026-01-01');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1)`); err != nil {
		t.Fatal(err)
	}
	s.Recorders = stateRecorder{1: "backoff"}
	// The answer is reused for a while.
	want("right away", http.StatusOK, "ok\n")
	*now = now.Add(10 * time.Minute)
	s.RecordingLiveness(t.Context())
	*now = now.Add(10 * time.Minute)
	want("a silent recording", http.StatusServiceUnavailable, "unhealthy\n")

	if _, err := s.DB.Exec(`UPDATE go_station_intents SET desired=0`); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)
	want("the recording is stopped", http.StatusOK, "ok\n")

	s.DB.Close()
	*now = now.Add(time.Minute)
	want("no database", http.StatusServiceUnavailable, "unhealthy\n")
}

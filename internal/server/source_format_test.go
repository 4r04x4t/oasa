package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStationsReportSourceFormatAndTimelineMarksSalvage(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES
		(1,'Probed','probed','https://invalid.example','2026-01-01'),(2,'New','new','https://invalid.example','2026-01-01');
		INSERT INTO go_station_sources(station_id,codec,bit_rate,channels,sample_rate,decision,probed_at)
		VALUES(1,'mp3',320000,2,44100,'opus 128k (compacted high-rate source)','2026-01-01T00:00:00Z');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at) VALUES
		(1,1,'a.mp3','/nonexistent/a.mp3','2026-01-01T00:00:00Z','2026-01-01T00:01:00Z','completed','2026-01-01'),
		(2,1,'b.mp3','/nonexistent/b.mp3','2026-01-01T00:01:00Z','2026-01-01T00:01:20Z','completed','2026-01-01');
		INSERT INTO go_finalized_segments VALUES(1,1,1);
		INSERT INTO go_salvaged_segments VALUES(2,'partial segment of an interrupted run','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	get := func(path string, dest any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s=%d %s", path, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
			t.Fatal(err)
		}
	}
	var stations struct {
		Stations []struct {
			ID     int64          `json:"id"`
			Source map[string]any `json:"source"`
		} `json:"stations"`
	}
	get("/api/stations", &stations)
	sources := map[int64]map[string]any{}
	for _, station := range stations.Stations {
		sources[station.ID] = station.Source
	}
	if source := sources[1]; source == nil || source["codec"] != "mp3" || source["bit_rate"] != float64(320000) ||
		source["decision"] != "opus 128k (compacted high-rate source)" {
		t.Fatalf("probed source: %v", source)
	}
	if sources[2] != nil {
		t.Fatalf("unprobed station reports a source: %v", sources[2])
	}
	var timeline struct {
		Segments []struct {
			ID          int64 `json:"id"`
			Publishable bool  `json:"publishable"`
			Salvaged    bool  `json:"salvaged"`
		} `json:"segments"`
	}
	get("/api/timeshift/timeline?station_id=1", &timeline)
	if len(timeline.Segments) != 2 {
		t.Fatalf("segments: %+v", timeline.Segments)
	}
	for _, segment := range timeline.Segments {
		want := segment.ID == 2
		if segment.Salvaged != want || segment.Publishable == want {
			t.Fatalf("segment %d: %+v", segment.ID, segment)
		}
	}
	var day struct {
		Bands []struct {
			Start string `json:"start"`
			End   string `json:"end"`
			Kind  string `json:"kind"`
		} `json:"bands"`
	}
	get("/api/timeshift/timeline?station_id=1&date=2026-01-01", &day)
	if len(day.Bands) != 2 || day.Bands[1].Kind != "salvaged" || day.Bands[1].Start != "2026-01-01T00:01:00Z" ||
		day.Bands[1].End != "2026-01-01T00:01:20Z" || day.Bands[0].Kind != "recorded" {
		t.Fatalf("bands: %+v", day.Bands)
	}
}

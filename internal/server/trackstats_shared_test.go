package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestTrackStatsIgnoreLists: the statistics keep their own ignore list
// (track_stats_ignore) and also leave out titles matching the station's
// title ignore list or stored as ignored or "no title", also for a
// metadata-only station. Saving one list never changes the other.
func TestTrackStatsIgnoreLists(t *testing.T) {
	s, call := trackStatsServer(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now');
		UPDATE go_station_options SET capture='metadata',title_ignore='["^other"]' WHERE station_id=1`); err != nil {
		t.Fatal(err)
	}
	// A stale title_ignore in the request (an old page) is not saved.
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true,"ignore":["^jingle"],"title_ignore":["^x"]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	titles, err := loadTitleOptions(ctx, s.DB, 1)
	if err != nil || len(titles.TitleIgnore) != 1 || titles.TitleIgnore[0] != "^other" || titles.Capture != "metadata" {
		t.Fatalf("title options changed by the statistics form: %+v %v", titles, err)
	}
	// The station form edits the title list; the statistics list stays.
	titles.TitleIgnore = []string{"^other", "^news"}
	if err := setTitleOptions(ctx, s.DB, 1, titles, time.Now()); err != nil {
		t.Fatal(err)
	}
	stats, err := loadTrackStatsOptions(ctx, s.DB, 1)
	if err != nil || len(stats.Ignore) != 1 || stats.Ignore[0] != "^jingle" || len(stats.TitleIgnore) != 2 || !stats.Enabled {
		t.Fatalf("stats options %+v %v", stats, err)
	}
	// The recorder's markers: "Artist - B" was stored as ignored.
	if _, err := s.DB.Exec(`UPDATE metadata_logs SET ignored=1 WHERE raw_text='Artist - B'`); err != nil {
		t.Fatal(err)
	}
	w := call(http.MethodGet, "/api/stations/1/track-stats?period=all", "viewer", "")
	var report struct {
		Tracks []struct {
			Key string `json:"key"`
		} `json:"tracks"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &report) != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	for _, track := range report.Tracks {
		if track.Key == "artist - b" || track.Key == "other - c" || track.Key == "jingle 1" {
			t.Fatalf("ignored track counted: %s", w.Body)
		}
	}
	if len(report.Tracks) == 0 {
		t.Fatalf("no tracks for a metadata-only station: %s", w.Body)
	}
}

// TestTrackStatsIgnoreSurvivesDeclaredStation: OASA_STATIONS resets the
// title options of a declared station at every start, but not the
// statistics' own ignore list.
func TestTrackStatsIgnoreSurvivesDeclaredStation(t *testing.T) {
	s, call := trackStatsServer(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now')`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true,"ignore":["^Station ID"]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	specs, err := ParseStationSpecs(`[{"slug":"one","name":"One","url":"https://invalid.example"}]`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := SyncStations(ctx, s.DB, specs, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var declared int64
	if err := s.DB.QueryRow(`SELECT id FROM stations WHERE slug='one'`).Scan(&declared); err != nil || declared != 1 {
		t.Fatalf("declared station %d %v", declared, err)
	}
	stats, err := loadTrackStatsOptions(ctx, s.DB, 1)
	if err != nil || len(stats.Ignore) != 1 || stats.Ignore[0] != "^Station ID" || !stats.Enabled {
		t.Fatalf("statistics ignore list lost at start: %+v %v", stats, err)
	}
}

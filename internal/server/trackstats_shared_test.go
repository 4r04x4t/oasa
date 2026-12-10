package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestTrackStatsShareTitleIgnoreList: the statistics' ignore list is the
// station's title ignore list, and rows the recorder marked as ignored or
// "no title" are not counted, also for a metadata-only station.
func TestTrackStatsShareTitleIgnoreList(t *testing.T) {
	s, call := trackStatsServer(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now');
		UPDATE go_station_options SET capture='metadata' WHERE station_id=1`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true,"ignore":["^jingle"]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	titles, err := loadTitleOptions(ctx, s.DB, 1)
	if err != nil || len(titles.TitleIgnore) != 1 || titles.TitleIgnore[0] != "^jingle" || titles.Capture != "metadata" {
		t.Fatalf("title options %+v %v", titles, err)
	}
	// Edited as title options, seen by the statistics.
	titles.TitleIgnore = []string{"^other"}
	if err := setTitleOptions(ctx, s.DB, 1, titles, time.Now()); err != nil {
		t.Fatal(err)
	}
	stats, err := loadTrackStatsOptions(ctx, s.DB, 1)
	if err != nil || len(stats.Ignore) != 1 || stats.Ignore[0] != "^other" || !stats.Enabled {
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
		if track.Key == "artist - b" || track.Key == "other - c" {
			t.Fatalf("ignored track counted: %s", w.Body)
		}
	}
	if len(report.Tracks) == 0 {
		t.Fatalf("no tracks for a metadata-only station: %s", w.Body)
	}
}

// TestMigrateTrackStatsIgnore: a statistics ignore list from before the
// lists were shared is merged into the title ignore list once.
func TestMigrateTrackStatsIgnore(t *testing.T) {
	s, _ := trackStatsServer(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`UPDATE go_station_options SET title_ignore='["^news"]',track_stats_ignore='["^news","^jingle"]' WHERE station_id=1;
		INSERT INTO go_station_options(station_id,track_stats_ignore,updated_at) VALUES(2,'["^ad"]','x')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := migrateTrackStatsIgnore(ctx, s.DB); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[int64]string{1: `["^news","^jingle"]`, 2: `["^ad"]`} {
		var titles, stats string
		if err := s.DB.QueryRow(`SELECT title_ignore,track_stats_ignore FROM go_station_options WHERE station_id=?`, id).Scan(&titles, &stats); err != nil {
			t.Fatal(err)
		}
		if titles != want || stats != "[]" {
			t.Fatalf("station %d: %s %s", id, titles, stats)
		}
	}
}

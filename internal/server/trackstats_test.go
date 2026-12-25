package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/telegram"
)

func trackStatsServer(t *testing.T) (*Server, func(method, path, role, body string) *httptest.ResponseRecorder) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'One','one','https://invalid.example','2026-01-01'),
		(2,'Two','two','https://invalid.example','2026-01-01');
		INSERT INTO go_station_options(station_id,timezone,updated_at) VALUES(1,'Europe/Budapest','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	for i, raw := range []string{"Artist - A", "Artist - B", "artist – a (Radio Edit)", "Jingle 1", "Other - C", "Artist - A", ""} {
		at := day.Add(10*time.Hour + time.Duration(i)*5*time.Minute)
		if _, err := db.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,?,?,?,?)`,
			raw, at.Format(time.RFC3339), at.Unix(), at.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, "", "", false)
	s.Now = func() time.Time { return day.Add(48 * time.Hour) }
	s.Settings = &SettingsHooks{Env: func(string) string { return "" }}
	s.sessions["admin"] = session{user: User{ID: 1, Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 2, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s, func(method, path, role, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://example.test")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: role})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
}

func cacheRows(t *testing.T, s *Server) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT (SELECT count(*) FROM go_track_stats_daily)+(SELECT count(*) FROM go_track_stats_days)`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func telegramReply(t *testing.T, s *Server, command, argument string) string {
	t.Helper()
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	reply, err := (&TelegramCommands{}).Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: command, Argument: argument})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestTrackStatsDisabledComputesNothing(t *testing.T) {
	s, call := trackStatsServer(t)
	trackStatsNow = func() time.Time { return s.clock() }
	t.Cleanup(func() { trackStatsNow = time.Now })
	// The station is switched on, but the global setting is off.
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true,"strip_qualifiers":true,"min_seconds":60,"ignore":[]}`); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"/api/stations/1/track-stats?period=all", "/api/stations/1/track-stats/plays?key=artist+-+a&period=all"} {
		if w := call(http.MethodGet, path, "viewer", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), trackStatsOff) {
			t.Fatalf("%s with the setting off: %d %s", path, w.Code, w.Body)
		}
	}
	if reply := telegramReply(t, s, "top", "1"); !strings.Contains(reply, "track statistics are off") {
		t.Fatalf("telegram: %q", reply)
	}
	var list struct {
		Global bool `json:"global_enabled"`
	}
	if w := call(http.MethodGet, "/api/track-stats/settings", "viewer", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || list.Global {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	// Global on, station 2 off.
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now')`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodGet, "/api/stations/2/track-stats", "viewer", ""); w.Code != http.StatusConflict {
		t.Fatalf("station off: %d", w.Code)
	}
	if n := cacheRows(t, s); n != 0 {
		t.Fatalf("%d cache rows written while off", n)
	}
	// Switching a station off drops what was cached.
	if w := call(http.MethodGet, "/api/stations/1/track-stats?period=all", "viewer", ""); w.Code != http.StatusOK || cacheRows(t, s) == 0 {
		t.Fatalf("on: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":false,"strip_qualifiers":true,"min_seconds":60,"ignore":[]}`); w.Code != http.StatusOK {
		t.Fatalf("switch off: %d", w.Code)
	}
	if n := cacheRows(t, s); n != 0 {
		t.Fatalf("cache kept after switching off: %d", n)
	}
}

func TestTrackStatsAPIAndTelegram(t *testing.T) {
	s, call := trackStatsServer(t)
	trackStatsNow = func() time.Time { return s.clock() }
	t.Cleanup(func() { trackStatsNow = time.Now })
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now')`); err != nil {
		t.Fatal(err)
	}
	for body, want := range map[string]int{
		`{"enabled":true,"strip_qualifiers":true,"min_seconds":60,"ignore":["("]}`:       http.StatusBadRequest,
		`{"enabled":true,"strip_qualifiers":true,"min_seconds":3601,"ignore":[]}`:        http.StatusBadRequest,
		`{"enabled":true,"strip_qualifiers":true,"min_seconds":60,"ignore":["^jingle"]}`: http.StatusOK,
	} {
		if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", body); w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "viewer", `{"enabled":false}`); w.Code != http.StatusForbidden {
		t.Fatalf("viewer changed settings: %d", w.Code)
	}
	var list struct {
		Global   bool `json:"global_enabled"`
		CanEdit  bool `json:"can_edit"`
		Stations []struct {
			ID     int64    `json:"id"`
			Ignore []string `json:"ignore"`
		} `json:"stations"`
	}
	if w := call(http.MethodGet, "/api/track-stats/settings", "viewer", ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil ||
		!list.Global || list.CanEdit || len(list.Stations) != 1 || list.Stations[0].ID != 1 || list.Stations[0].Ignore[0] != "^jingle" {
		t.Fatalf("viewer sees only enabled stations: %s", w.Body)
	}
	w := call(http.MethodGet, "/api/stations/1/track-stats?from=2026-03-01&to=2026-03-01&limit=5", "viewer", "")
	var report struct {
		Plays  int `json:"plays"`
		Unique int `json:"unique_tracks"`
		Tracks []struct {
			Key        string  `json:"key"`
			Artist     string  `json:"artist"`
			Title      string  `json:"title"`
			Plays      int     `json:"plays"`
			LastPlayed string  `json:"last_played"`
			AverageGap float64 `json:"average_gap_sec"`
		} `json:"tracks"`
		Artists []struct {
			Artist string `json:"artist"`
			Plays  int    `json:"plays"`
		} `json:"artists"`
		Hours   [24]int `json:"hours"`
		Station struct {
			TimeZone string `json:"timezone"`
		} `json:"station"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &report) != nil {
		t.Fatalf("report: %d %s", w.Code, w.Body)
	}
	// A, B, A (radio edit), jingle (ignored), C, A: four plays of three
	// tracks... the last A ends at the blank entry.
	if report.Plays != 5 || report.Unique != 3 || report.Tracks[0].Key != "artist - a" || report.Tracks[0].Plays != 3 ||
		report.Tracks[0].AverageGap != 750 || report.Tracks[0].LastPlayed != "2026-03-01T10:25:00Z" ||
		report.Artists[0].Artist != "Artist" || report.Artists[0].Plays != 4 || report.Hours[11] != 5 || report.Station.TimeZone != "Europe/Budapest" {
		t.Fatalf("report: %s", w.Body)
	}
	w = call(http.MethodGet, "/api/stations/1/track-stats?period=all&format=csv", "viewer", "")
	records, err := csv.NewReader(strings.NewReader(w.Body.String())).ReadAll()
	if w.Code != http.StatusOK || err != nil || len(records) != 4 || records[1][4] != "3" || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv: %d %v %v", w.Code, records, err)
	}
	if w := call(http.MethodGet, "/api/stations/1/track-stats?period=all&format=json&download=1", "viewer", ""); w.Code != http.StatusOK ||
		!strings.Contains(w.Header().Get("Content-Disposition"), ".json") {
		t.Fatalf("json download: %d", w.Code)
	}
	var plays struct {
		Plays []struct {
			Start string `json:"start"`
			Raw   string `json:"raw_text"`
		} `json:"plays"`
	}
	w = call(http.MethodGet, "/api/stations/1/track-stats/plays?period=all&key=artist+-+a", "viewer", "")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &plays) != nil || len(plays.Plays) != 3 ||
		plays.Plays[0].Start != "2026-03-01T10:25:00Z" || plays.Plays[1].Raw != "artist – a (Radio Edit)" {
		t.Fatalf("plays: %d %s", w.Code, w.Body)
	}
	for path, want := range map[string]int{
		"/api/stations/1/track-stats?period=1y":                     http.StatusBadRequest,
		"/api/stations/1/track-stats?from=2026-03-02&to=2026-03-01": http.StatusBadRequest,
		"/api/stations/1/track-stats?from=1990-01-01":               http.StatusBadRequest,
		"/api/stations/1/track-stats?limit=1000":                    http.StatusBadRequest,
		"/api/stations/1/track-stats/plays?period=all":              http.StatusBadRequest,
		"/api/stations/9/track-stats":                               http.StatusNotFound,
		"/api/stations/01/track-stats":                              http.StatusBadRequest,
		"/api/stations/1/track-stats/other":                         http.StatusNotFound,
	} {
		if w := call(http.MethodGet, path, "viewer", ""); w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
	if w := call(http.MethodGet, "/api/stations/1/track-stats", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	// Telegram: /top shows the period's most played tracks, /plays when a
	// track was played, in station time.
	s.Now = func() time.Time { return time.Date(2026, 3, 1, 23, 0, 0, 0, time.UTC) }
	reply := telegramReply(t, s, "top", "1 24h")
	if !strings.Contains(reply, "One - top tracks (24h)") || !strings.Contains(reply, "1. Artist - A – 3 plays") || !strings.Contains(reply, "5 plays of 3 different tracks.") {
		t.Fatalf("/top: %q", reply)
	}
	reply = telegramReply(t, s, "plays", "1 ARTIST – A")
	if !strings.Contains(reply, "One - plays of Artist - A (last 3)") || !strings.Contains(reply, "2026-03-01 11:25 UTC+01:00") {
		t.Fatalf("/plays: %q", reply)
	}
	if reply := telegramReply(t, s, "plays", "1 nothing like this"); !strings.Contains(reply, "no matching track") {
		t.Fatalf("/plays without a match: %q", reply)
	}
	if reply := telegramReply(t, s, "top", "9"); reply != "Station not found." {
		t.Fatalf("/top unknown: %q", reply)
	}
}

func TestTrackStatsSettingsPartialAndIgnoreSize(t *testing.T) {
	s, call := trackStatsServer(t)
	// Station 2 has no options row: missing fields keep the defaults.
	if w := call(http.MethodPost, "/api/stations/2/track-stats/settings", "admin", `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("partial save: %d %s", w.Code, w.Body)
	}
	options, err := loadTrackStatsOptions(context.Background(), s.DB, 2)
	if err != nil || !options.Enabled || !options.StripQualifiers || options.MinSeconds != 60 {
		t.Fatalf("defaults lost: %v %+v", err, options)
	}
	// And a later partial save keeps the saved values.
	if w := call(http.MethodPost, "/api/stations/2/track-stats/settings", "admin", `{"min_seconds":30,"ignore":["^news"]}`); w.Code != http.StatusOK {
		t.Fatalf("second save: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPost, "/api/stations/2/track-stats/settings", "admin", `{"strip_qualifiers":false}`); w.Code != http.StatusOK {
		t.Fatalf("third save: %d %s", w.Code, w.Body)
	}
	options, err = loadTrackStatsOptions(context.Background(), s.DB, 2)
	if err != nil || !options.Enabled || options.StripQualifiers || options.MinSeconds != 30 || len(options.Ignore) != 1 {
		t.Fatalf("saved values lost: %v %+v", err, options)
	}
	// HTML characters are stored as they are, so 20 patterns of 200 of
	// them fit; patterns whose stored form is too long are a 400, not a 500.
	many := func(pattern string) string {
		list := make([]string, 20)
		for i := range list {
			list[i] = pattern
		}
		body, _ := json.Marshal(map[string]any{"ignore": list})
		return string(body)
	}
	if w := call(http.MethodPost, "/api/stations/2/track-stats/settings", "admin", many(strings.Repeat("<", 200))); w.Code != http.StatusOK {
		t.Fatalf("HTML characters: %d %s", w.Code, w.Body)
	}
	if w := call(http.MethodPost, "/api/stations/2/track-stats/settings", "admin", many(strings.Repeat("\x01", 200))); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), invalidTrackStats) {
		t.Fatalf("too long when stored: %d %s", w.Code, w.Body)
	}
	options, err = loadTrackStatsOptions(context.Background(), s.DB, 2)
	if err != nil || len(options.Ignore) != 20 || options.Ignore[0] != strings.Repeat("<", 200) {
		t.Fatalf("stored list: %v %d", err, len(options.Ignore))
	}
}

// One stray old change (epoch 0) must not make "all" invalid on the web or
// wedge Telegram; Telegram writes nothing and holds no write lock.
func TestTrackStatsLongHistoryAndTelegramLimits(t *testing.T) {
	s, call := trackStatsServer(t)
	trackStatsNow = func() time.Time { return s.clock() }
	t.Cleanup(func() { trackStatsNow = time.Now })
	if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now');
		INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Ancient - Song','1970-01-01T00:00:00Z',0,'1970-01-01')`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	var report struct {
		From  string `json:"from"`
		Plays int    `json:"plays"`
	}
	w := call(http.MethodGet, "/api/stations/1/track-stats?period=all", "viewer", "")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &report) != nil || report.Plays != 6 || !strings.HasPrefix(report.From, "2016-") {
		t.Fatalf("all with a 1970 change: %d %s", w.Code, w.Body)
	}
	if _, err := s.DB.Exec(`DELETE FROM go_track_stats_daily; DELETE FROM go_track_stats_days`); err != nil {
		t.Fatal(err)
	}
	// A long history is answered without writing cache rows (the
	// dispatcher path is covered by TestTelegramTrackStatsDoNotBlockWriters).
	if reply := telegramReply(t, s, "plays", "1 artist - a"); !strings.Contains(reply, "plays of Artist - A (last 3)") {
		t.Fatalf("/plays: %q", reply)
	}
	if n := cacheRows(t, s); n != 0 {
		t.Fatalf("Telegram wrote %d cache rows", n)
	}
	// Past its time budget Telegram answers instead of failing, so the
	// update is not retried for ever.
	trackStatsTelegramBudget = -time.Second
	t.Cleanup(func() { trackStatsTelegramBudget = 2 * time.Second })
	for command, argument := range map[string]string{"plays": "1 artist - a", "top": "1 30d"} {
		if reply := telegramReply(t, s, command, argument); !strings.Contains(reply, "take too long") {
			t.Fatalf("/%s over budget: %q", command, reply)
		}
	}
}

// A play ends at a gap in the title connection: a title seen for 10 seconds
// before the connection was lost for five hours is no play of five hours.
func TestTrackStatsPlayEndsAtAGapInTheTitleConnection(t *testing.T) {
	s, call := trackStatsServer(t)
	if _, err := s.DB.Exec(`DELETE FROM metadata_logs; INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TRACK_STATS','true','now')`); err != nil {
		t.Fatal(err)
	}
	if w := call(http.MethodPost, "/api/stations/1/track-stats/settings", "admin", `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	ctx := context.Background()
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	o := &metadata.Observer{DB: s.DB, Station: 1}
	connect := func(from, to time.Duration, titles map[time.Duration]string) {
		t.Helper()
		id, err := metadata.StartCoverage(ctx, s.DB, 1, start.Add(from))
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Begin(ctx, id, start.Add(from)); err != nil {
			t.Fatal(err)
		}
		for at := from; at <= to; at += time.Second {
			if title := titles[at]; title != "" {
				if _, _, err := o.Observe(ctx, metadata.Observation{At: start.Add(at), Raw: title, Source: metadata.SourceICY}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := metadata.ExtendCoverage(ctx, s.DB, id, start.Add(to)); err != nil {
			t.Fatal(err)
		}
	}
	connect(0, 5*time.Minute, map[time.Duration]string{0: "Artist - Whole", 4*time.Minute + 50*time.Second: "Artist - Ten Seconds"})
	// The next connection brings another title, which then plays on.
	connect(5*time.Hour, 5*time.Hour+4*time.Minute, map[time.Duration]string{5 * time.Hour: "Artist - After The Gap"})

	var report struct {
		Plays  int `json:"plays"`
		Tracks []struct {
			Title string `json:"title"`
		} `json:"tracks"`
	}
	w := call(http.MethodGet, "/api/stations/1/track-stats?period=all", "viewer", "")
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatalf("%v %s", err, w.Body)
	}
	if report.Plays != 2 {
		t.Errorf("%d plays counted, want 2 (a title seen for 10 s is below the 60 s minimum): %+v", report.Plays, report.Tracks)
	}
	w = call(http.MethodGet, "/api/stations/1/track-stats/plays?period=all&key=artist+-+ten+seconds", "viewer", "")
	t.Logf("plays of the 10 s title: %s", w.Body)
	// The station stopped at the end of the second connection: its last
	// title does not play on until now (two days later).
	w = call(http.MethodGet, "/api/stations/1/track-stats/plays?period=all&key=artist+-+after+the+gap", "viewer", "")
	var last struct {
		Plays []struct {
			DurationSec float64 `json:"duration_sec"`
		} `json:"plays"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &last); err != nil || len(last.Plays) != 1 {
		t.Fatalf("%v %s", err, w.Body)
	}
	if last.Plays[0].DurationSec != 240 {
		t.Errorf("the last title was verified for 240 s, its play lasts %v s", last.Plays[0].DurationSec)
	}
}

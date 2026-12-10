package server

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

func storedPlace(t *testing.T, db *sql.DB, id int64) (zone string, location stationLocation) {
	t.Helper()
	var err error
	if zone, _, err = loadStationZone(context.Background(), db, id); err != nil {
		t.Fatal(err)
	}
	if location, err = loadStationLocation(context.Background(), db, id); err != nil {
		t.Fatal(err)
	}
	return zone, location
}

func TestStationTimeZoneAndLocationAPI(t *testing.T) {
	s := userAgentServer(t)
	place := `,"timezone":"Europe/Budapest","location":{"name":" Budapest, Hungary ","country":"hu","lat":47.4979,"lon":19.0402}`
	code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("radio", place))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	id := int64(out["id"].(float64))
	// Every logged-in user sees the zone and the location; neither is secret.
	got := listedStations(t, s, "viewer")["radio"]
	location, _ := got["location"].(map[string]any)
	if got["timezone"] != "Europe/Budapest" || location["name"] != "Budapest, Hungary" || location["country"] != "HU" ||
		location["lat"] != 47.4979 || location["lon"] != 19.0402 {
		t.Fatalf("listed: %v", got)
	}
	// Invalid values are refused with their own message and change nothing.
	for body, detail := range map[string]string{
		stationBody("bad1", `,"timezone":"Nowhere/Town"`):                          invalidTimeZone,
		stationBody("bad2", `,"timezone":"Local"`):                                 invalidTimeZone,
		stationBody("bad3", `,"location":{"country":"XX"}`):                        invalidLocation,
		stationBody("bad4", `,"location":{"lat":47.5}`):                            invalidLocation,
		stationBody("bad5", `,"location":{"lat":91,"lon":0}`):                      invalidLocation,
		stationBody("bad6", `,"location":{"name":"a\u0007b"}`):                     invalidLocation,
		stationBody("bad7", `,"location":{"name":"`+strings.Repeat("é", 201)+`"}`): invalidLocation,
	} {
		if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", body); code != http.StatusBadRequest || out["detail"] != detail {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	var stations int
	_ = s.DB.QueryRow(`SELECT count(*) FROM stations`).Scan(&stations)
	if stations != 1 {
		t.Fatalf("rejected stations were created: %d", stations)
	}
	// Without the fields: UTC and no location.
	code, out = roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("plain", ""))
	if code != http.StatusCreated {
		t.Fatal(code)
	}
	plain := listedStations(t, s, "admin")["plain"]
	if plain["timezone"] != "UTC" || plain["location"].(map[string]any)["lat"] != nil || plain["location"].(map[string]any)["name"] != "" {
		t.Fatalf("defaults: %v", plain)
	}
	settings := fmt.Sprintf("/api/stations/%d/settings", id)
	// Omitted fields keep the current values.
	if code, out := roleCall(t, s, "admin", http.MethodPost, settings, stationBody("radio", "")); code != http.StatusOK {
		t.Fatalf("update: %d %v", code, out)
	}
	if zone, location := storedPlace(t, s.DB, id); zone != "Europe/Budapest" || location.coverage() != "Budapest, Hungary, HU" {
		t.Fatalf("omitted fields changed: %s %+v", zone, location)
	}
	// Viewers and cross-origin requests cannot change them.
	if code, _ := roleCall(t, s, "viewer", http.MethodPost, settings, stationBody("radio", `,"timezone":"UTC"`)); code != http.StatusForbidden {
		t.Fatalf("viewer update: %d", code)
	}
	r := httptest.NewRequest(http.MethodPost, "http://example.test"+settings, strings.NewReader(stationBody("radio", `,"timezone":"UTC"`)))
	r.Header.Set("Origin", "http://evil.example")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code == http.StatusOK {
		t.Fatal("cross-origin update accepted")
	}
	if zone, _ := storedPlace(t, s.DB, id); zone != "Europe/Budapest" {
		t.Fatalf("rejected update changed the zone: %s", zone)
	}
	// "UTC" and an empty location clear them.
	if code, out := roleCall(t, s, "admin", http.MethodPost, settings, stationBody("radio", `,"timezone":"UTC","location":{}`)); code != http.StatusOK {
		t.Fatalf("clear: %d %v", code, out)
	}
	if zone, location := storedPlace(t, s.DB, id); zone != "UTC" || !location.empty() {
		t.Fatalf("not cleared: %s %+v", zone, location)
	}
	var row string
	if err := s.DB.QueryRow(`SELECT timezone||'|'||location||'|'||country||'|'||COALESCE(latitude,'') FROM go_station_options WHERE station_id=?`, id).
		Scan(&row); err != nil || row != "|||" {
		t.Fatalf("cleared row: %q %v", row, err)
	}
}

func TestExtraStreamFollowsStationPlace(t *testing.T) {
	s := streamTestServer(t)
	settings := `{"name":"Radio","slug":"radio","stream_url":"https://radio.example/mp3","description":"Main","mode":"bypass",
		"transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":true,"retention_days":14%s}`
	if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/settings",
		fmt.Sprintf(settings, `,"timezone":"Europe/Budapest","location":{"name":"Budapest","country":"HU"}`)); code != http.StatusOK {
		t.Fatalf("parent: %d %v", code, out)
	}
	code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", `{"label":"AAC","stream_url":"https://radio.example/aac"}`)
	if code != http.StatusCreated {
		t.Fatalf("stream: %d %v", code, out)
	}
	child := int64(out["id"].(float64))
	if zone, location := storedPlace(t, s.DB, child); zone != "Europe/Budapest" || location.coverage() != "Budapest, HU" {
		t.Fatalf("inherited: %s %+v", zone, location)
	}
	// A new zone on the station applies to its streams (the same station);
	// the location was copied at creation only.
	if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", fmt.Sprintf(settings, `,"timezone":"Asia/Tokyo","location":{}`)); code != http.StatusOK {
		t.Fatalf("parent update: %d %v", code, out)
	}
	if zone, location := storedPlace(t, s.DB, child); zone != "Asia/Tokyo" || location.coverage() != "Budapest, HU" {
		t.Fatalf("after parent update: %s %+v", zone, location)
	}
}

func TestStationPlaceFromOASAStations(t *testing.T) {
	if _, err := ParseStationSpecs(`[{"slug":"a","name":"A","url":"https://a.example/","timezone":"Mars/Olympus"}]`); err == nil ||
		!strings.Contains(err.Error(), "timezone must be an IANA time zone name") {
		t.Fatalf("invalid timezone: %v", err)
	}
	for _, location := range []string{`{"country":"Hungary"}`, `{"lat":1}`, `{"lat":1,"lon":200}`, `{"unknown":1}`} {
		if _, err := ParseStationSpecs(`[{"slug":"a","name":"A","url":"https://a.example/","location":` + location + `}]`); err == nil {
			t.Errorf("accepted location %s", location)
		}
	}
	specs, err := ParseStationSpecs(`[{"slug":"bud","name":"Bud","url":"https://b.example/","timezone":"Europe/Budapest",
		"location":{"name":"Budapest","country":"hu","lat":47.5,"lon":19.04}}]`)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	if err := SyncStations(context.Background(), db, specs, now); err != nil {
		t.Fatal(err)
	}
	var id int64
	_ = db.QueryRow(`SELECT id FROM stations WHERE slug='bud'`).Scan(&id)
	if zone, location := storedPlace(t, db, id); zone != "Europe/Budapest" || location.coverage() != "Budapest, HU" ||
		location.coordinates() != "47.5, 19.04" {
		t.Fatalf("declared: %s %+v", zone, location)
	}
	// Declarative: omitted fields reset to UTC and no location at the next
	// start.
	specs[0].TimeZone, specs[0].Location = "", nil
	if err := SyncStations(context.Background(), db, specs, now.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if zone, location := storedPlace(t, db, id); zone != "UTC" || !location.empty() {
		t.Fatalf("not reset: %s %+v", zone, location)
	}
}

func TestStationOptionColumnsAddedToExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	// The table as the User-Agent release created it, with a row.
	if _, err := db.Exec(`DROP TABLE go_station_options;
		CREATE TABLE go_station_options (
		  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
		  user_agent TEXT NOT NULL DEFAULT '' CHECK(length(user_agent)<=256),
		  updated_at TEXT NOT NULL);
		INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Old','old','https://o.example/','x');
		INSERT INTO go_station_options(station_id,user_agent,updated_at) VALUES(1,'Old/1','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 {
		migrated, err := OpenDatabase(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if zone, location := storedPlace(t, migrated, 1); zone != "UTC" || !location.empty() {
			t.Fatalf("migrated defaults: %s %+v", zone, location)
		}
		if ua, _ := storedUserAgent(t, migrated, 1); ua != "Old/1" {
			t.Fatalf("user agent lost: %q", ua)
		}
		// The constraints hold on the added columns.
		if _, err := migrated.Exec(`UPDATE go_station_options SET latitude=1 WHERE station_id=1`); err == nil {
			t.Fatal("latitude without longitude accepted")
		}
		if _, err := migrated.Exec(`UPDATE go_station_options SET country='hu' WHERE station_id=1`); err == nil {
			t.Fatal("lowercase country accepted")
		}
		migrated.Close()
	}
}

func TestLocationCoordinatesAndMetadata(t *testing.T) {
	lat, lon := 47.4979, 19.0402
	l, err := stationLocation{Name: "Budapest", Country: "hu", Lat: &lat, Lon: &lon}.normalize()
	if err != nil {
		t.Fatal(err)
	}
	if l.notesLine() != "Location: Budapest, HU (47.4979, 19.0402)." {
		t.Fatalf("notes line: %q", l.notesLine())
	}
	m := l.archiveMetadata()
	if m["coverage"] != "Budapest, HU" || m["station-location"] != "Budapest" || m["station-country"] != "HU" ||
		m["station-latitude"] != "47.4979" || m["station-longitude"] != "19.0402" || len(m) != 5 {
		t.Fatalf("metadata: %v", m)
	}
	if (stationLocation{}).archiveMetadata() != nil || (stationLocation{}).notesLine() != "" {
		t.Fatal("an empty location must add nothing")
	}
	if m := (stationLocation{Country: "AT"}).archiveMetadata(); m["coverage"] != "AT" || len(m) != 2 {
		t.Fatalf("country only: %v", m)
	}
	if len(isoCountries) != 250 {
		t.Fatalf("%d country codes", len(isoCountries))
	}
}

func TestTimelineAndTrackExportInStationTime(t *testing.T) {
	s := userAgentServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','x');
		INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,created_at)
		VALUES(1,'Artist','Song','Artist - Song','2026-03-01T13:00:05Z',?,'x')`,
		float64(time.Date(2026, 3, 1, 13, 0, 5, 0, time.UTC).Unix())); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	export := "/api/timeshift/tracks/export?station_id=1&date=2026-03-01&format="
	if body := get(export + "txt").Body.String(); body != "2026-03-01 13:00:05 UTC Artist - Song\n" {
		t.Fatalf("UTC text: %q", body)
	}
	if err := setStationTimeZone(context.Background(), s.DB, 1, "Europe/Budapest", time.Now()); err != nil {
		t.Fatal(err)
	}
	if body := get(export + "txt").Body.String(); body != "2026-03-01 14:00:05 UTC+01:00 (13:00:05 UTC) Artist - Song\n" {
		t.Fatalf("station text: %q", body)
	}
	records, err := csv.NewReader(strings.NewReader(get(export + "csv").Body.String())).ReadAll()
	if err != nil || len(records) != 2 ||
		// metadata-dynamics appended end_time, duration_sec and flags.
		strings.Join(records[0], ",") != "timestamp,artist,title,raw_text,local_time,time_zone,end_time,duration_sec,flags" ||
		strings.Join(records[1], ",") != "2026-03-01T13:00:05Z,Artist,Song,Artist - Song,2026-03-01T14:00:05+01:00,Europe/Budapest,,," {
		t.Fatalf("CSV: %v %v", records, err)
	}
	code, out := roleCall(t, s, "viewer", http.MethodGet, "/api/timeshift/timeline?station_id=1&date=2026-03-01", "")
	if station, _ := out["station"].(map[string]any); code != http.StatusOK || station["timezone"] != "Europe/Budapest" {
		t.Fatalf("timeline: %d %v", code, out["station"])
	}
	tracks, _ := out["tracks"].([]any)
	if len(tracks) != 1 || tracks[0].(map[string]any)["timestamp"] != "2026-03-01T13:00:05Z" {
		t.Fatalf("timeline times must stay UTC: %v", tracks)
	}
}

type trackRecorder struct{ fakeRecorder }

func (r *trackRecorder) CurrentTrack(int64) (string, *metadata.Track, string) {
	return "connected", &metadata.Track{Raw: "Artist - Now"}, ""
}

func telegramPlaceFixture(t *testing.T) (*sql.DB, func(command, argument string) string) {
	t.Helper()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	at := time.Date(2026, 3, 1, 13, 3, 5, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Bud','bud','https://b.example','x'),
		(2,'Plain','plain','https://p.example','x');
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at) VALUES
		(1,'a.mp3','a.mp3','2026-03-01T13:00:00Z','2026-03-01T13:05:00Z','completed','x'),
		(2,'b.mp3','b.mp3','2026-03-01T13:00:00Z','2026-03-01T13:05:00Z','completed','x');
		INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES
		(1,'Artist - Now','2026-03-01T13:03:05Z',?,'x'),(2,'Artist - Now','2026-03-01T13:03:05Z',?,'x')`,
		float64(at.Unix()), float64(at.Unix())); err != nil {
		t.Fatal(err)
	}
	if err := setStationTimeZone(ctx, db, 1, "Europe/Budapest", at); err != nil {
		t.Fatal(err)
	}
	if err := setStationLocation(ctx, db, 1, stationLocation{Name: "Budapest", Country: "HU"}, at); err != nil {
		t.Fatal(err)
	}
	h := &TelegramCommands{Recorders: &trackRecorder{fakeRecorder{state: "recording"}}}
	return db, func(command, argument string) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		reply, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: command, Argument: argument})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
}

func TestTelegramRepliesInStationTime(t *testing.T) {
	_, handle := telegramPlaceFixture(t)
	for _, test := range []struct{ command, argument, want string }{
		{"history", "1", "2026-03-01 14:03:05 UTC+01:00 (13:03:05 UTC) Artist - Now"},
		{"history", "2", "2026-03-01 13:03:05 UTC Artist - Now"},
		{"archives", "1", "2026-03-01 14:00:00 – 14:05:00 UTC+01:00 (13:00:00 – 13:05:00 UTC)"},
		{"archives", "2", "2026-03-01 13:00:00 – 13:05:00 UTC"},
		{"now", "1", "Artist - Now\nSince 2026-03-01 14:03 UTC+01:00 (13:03 UTC)"},
		{"now", "2", "Artist - Now\nSince 2026-03-01 13:03 UTC"},
		{"stations", "", "1: Bud – Budapest, HU (recording)"},
		{"stations", "", "2: Plain (recording)"},
	} {
		if reply := handle(test.command, test.argument); !strings.Contains(reply, test.want) {
			t.Errorf("/%s %s: %q lacks %q", test.command, test.argument, reply, test.want)
		}
	}
}

func TestTelegramClipInStationTime(t *testing.T) {
	db, _ := telegramPlaceFixture(t)
	exports := t.TempDir()
	h := &TelegramCommands{Exports: exports}
	run := func(argument string) string {
		t.Helper()
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		reply, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: "clip", Argument: argument})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	reply := run("1 2026-03-01T14:00 2026-03-01T14:04")
	if !strings.Contains(reply, "Time range: 2026-03-01 14:00:00 – 14:04:00 UTC+01:00 (13:00:00 – 13:04:00 UTC)") {
		t.Fatalf("clip reply: %q", reply)
	}
	var start, end string
	if err := db.QueryRow(`SELECT start_time,end_time FROM export_jobs`).Scan(&start, &end); err != nil ||
		start != "2026-03-01T13:00:00Z" || end != "2026-03-01T13:04:00Z" {
		t.Fatalf("queued: %s %s %v", start, end, err)
	}
	for argument, want := range map[string]string{
		"1 2026-03-29T02:30 2026-03-29T03:30": "2026-03-29T02:30 does not exist in the station's time zone Europe/Budapest (clock change).",
		"1 2026-10-25T02:30 2026-10-25T02:45": "2026-10-25T02:30 occurs twice in the station's time zone Europe/Budapest (clock change); use 2026-10-25T02:30:00+02:00 or 2026-10-25T02:30:00+01:00.",
		// Wall 11h30 but 12h30 real across the autumn change: too long.
		"1 2026-10-24T20:00 2026-10-25T07:30": "Invalid station or time range.",
		// Wall 12h30 but 11h30 real across the spring change: allowed, but
		// not recorded.
		"1 2026-03-28T20:00 2026-03-29T08:30": "The selected time range is incomplete or has too many segments.",
	} {
		if reply := run(argument); reply != want {
			t.Errorf("%s: %q, want %q", argument, reply, want)
		}
	}
	var jobs int
	_ = db.QueryRow(`SELECT count(*) FROM export_jobs`).Scan(&jobs)
	if jobs != 1 {
		t.Fatalf("%d export jobs", jobs)
	}
	// Hungarian replies keep the values.
	h.Language = "hu"
	if reply := run("1 2026-03-29T02:30 2026-03-29T03:30"); !strings.Contains(reply, "2026-03-29T02:30") || !strings.Contains(reply, "óraátállítás") {
		t.Fatalf("Hungarian: %q", reply)
	}
}

func TestTelegramTranscribeInStationTime(t *testing.T) {
	s, origin := transcriptServer(t)
	if err := setStationTimeZone(context.Background(), s.DB, 1, "Europe/Budapest", origin); err != nil {
		t.Fatal(err)
	}
	h := &TelegramCommands{Transcribers: map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}}
	run := func(argument string) string {
		t.Helper()
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		reply, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: "transcribe", Argument: argument})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := run("1 2026-10-25T02:30 2026-10-25T02:45"); !strings.Contains(reply, "occurs twice") {
		t.Fatalf("ambiguous: %q", reply)
	}
	if reply := run("1 2026-03-29T02:30 2026-03-29T03:30"); !strings.Contains(reply, "does not exist") {
		t.Fatalf("nonexistent: %q", reply)
	}
	// origin is 12:00 UTC, 13:00 in Budapest.
	if reply := run("1 2026-01-01T13:00:00 2026-01-01T13:00:02"); !strings.Contains(reply, "The transcript has been queued") {
		t.Fatalf("queued: %q", reply)
	}
	var start string
	if err := s.DB.QueryRow(`SELECT start_time FROM go_transcript_jobs`).Scan(&start); err != nil {
		t.Fatal(err)
	}
	if parsed, err := time.Parse(time.RFC3339Nano, start); err != nil || !parsed.Equal(origin) {
		t.Fatalf("start %q %v", start, err)
	}
}

// Station-time notes for a non-UTC station; the UTC layout is guarded by
// TestDailyNotesUTCAreUnchanged.
func TestDailyNotesAcrossDST(t *testing.T) {
	day := time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC)
	loc := mustZone(t, "Europe/Budapest")
	d := dayInfo{station: "Bud", day: "2026-03-29", start: day, format: "original", ext: ".mp3", notesName: "bud-notes.txt",
		zone: "Europe/Budapest", loc: loc,
		tracks: []dayTrack{{at: day.Add(30 * time.Minute), title: "Before"}, {at: day.Add(90 * time.Minute), title: "After"},
			{at: day.Add(23 * time.Hour), title: "Late"}}}
	notes := d.notes()
	for _, want := range []string{
		"Station time zone: Europe/Budapest. This UTC day is 2026-03-29 01:00 UTC+01:00 – 2026-03-30 02:00 UTC+02:00 station time.",
		"01:30:00+01:00          00:30:00  not recorded  Before",
		"03:30:00+02:00          01:30:00  not recorded  After",
		"01:00:00+02:00 +1d      23:00:00  not recorded  Late",
		"+1d/-1d marks a station time on the next/previous calendar day.",
		"TRACKS (station time, UTC, position in the file, title as sent by the station)",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	description := d.description()
	for _, want := range []string{"station time (Europe/Budapest)", "<li>01:30+01:00 / 00:30 UTC [not recorded] Before</li>",
		"<li>01:00+02:00 +1d / 23:00 UTC [not recorded] Late</li>"} {
		if !strings.Contains(description, want) {
			t.Errorf("description lacks %q:\n%s", want, description)
		}
	}
}

func TestDailyArchiveNotesInStationTime(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	lat, lon := 47.5, 19.04
	if err := setStationTimeZone(ctx, s.DB, 1, "Europe/Budapest", s.clock()); err != nil {
		t.Fatal(err)
	}
	if err := setStationLocation(ctx, s.DB, 1, stationLocation{Name: "Budapest", Country: "HU", Lat: &lat, Lon: &lon}, s.clock()); err != nil {
		t.Fatal(err)
	}
	publisher := &recordingArchive{}
	s.Archive = publisher
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
		delete_after_verify,rights_confirmed_at,updated_at) VALUES(1,1,1,'testradio','original','2026-03-01',0,'x','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	var recorded float64
	var gaps int
	var day, title, description string
	if err := s.DB.QueryRow(`SELECT d.recorded_seconds,d.gap_count,f.day,f.title,f.description FROM go_daily_archive_days d
		JOIN go_daily_archive_files f ON f.station_id=d.station_id AND f.day=d.day WHERE f.kind='audio'`).
		Scan(&recorded, &gaps, &day, &title, &description); err != nil {
		t.Fatal(err)
	}
	if recorded != 10 || gaps != 2 || day != "2026-03-01" || title != "Test Radio – 2026-03-01 (UTC)" {
		t.Fatalf("day: %.0f %d %s %q", recorded, gaps, day, title)
	}
	if !strings.Contains(description, "station time (Europe/Budapest)") || !strings.Contains(description, "Location: Budapest, HU (47.5, 19.04).") {
		t.Fatalf("description: %s", description)
	}
	var notesPath string
	_ = s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='notes'`).Scan(&notesPath)
	notes := readFile(t, notesPath)
	for _, want := range []string{
		"Station time zone: Europe/Budapest",
		"Location: Budapest, HU (47.5, 19.04).",
		"01:00:01+01:00          00:00:01  00:00:01      Artist - First <song>",
		"01:00:06+01:00          00:00:06 – 00:00:10  00:00:04  at 00:00:06",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(publisher.metadata) != 2 {
		t.Fatalf("uploads: %v", publisher.uploads)
	}
	for _, m := range publisher.metadata {
		if m.Extra["coverage"] != "Budapest, HU" || m.Extra["station-latitude"] != "47.5" || m.Date != "2026-03-01" {
			t.Fatalf("metadata: %+v", m)
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

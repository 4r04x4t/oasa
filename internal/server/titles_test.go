package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/telegram"
)

// titleFixture is a station with a day of titles: a song, a blank, the
// song again after 2 s (one play in a track list), a slogan (ignored), a
// flapping pair and a song still playing at midnight.
func titleFixture(t *testing.T) *Server {
	t.Helper()
	s := userAgentServer(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	at := func(h, m, sec int) float64 {
		return epochSeconds(day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(sec)*time.Second))
	}
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test Radio','test','https://user:pw@radio.example/live?key=1','x')`); err != nil {
		t.Fatal(err)
	}
	rows := []struct {
		at                     float64
		raw                    string
		noTitle, ignored, flap int
	}{
		{at(-1, 58, 0), "Night - Song", 0, 0, 0},
		{at(8, 15, 3), "Artist - Title", 0, 0, 0},
		{at(8, 18, 0), "", 1, 0, 0},
		{at(8, 18, 2), "Artist - Title", 0, 0, 0},
		{at(8, 20, 0), "Hudba na maximum", 0, 1, 0},
		{at(8, 21, 0), "Other - Song", 0, 0, 0},
		{at(8, 24, 0), "Flap", 0, 0, 1},
		{at(8, 24, 1), "Other - Song", 0, 0, 1},
	}
	for _, r := range rows {
		stamp := epochTime(r.at).Format(time.RFC3339Nano)
		if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at,no_title,ignored,flap)
			VALUES(1,?,?,?,'x',?,?,?)`, r.raw, stamp, r.at, r.noTitle, r.ignored, r.flap); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`, at(-2, 0, 0), at(9, 0, 0)); err != nil {
		t.Fatal(err)
	}
	return s
}

func getRaw(t *testing.T, s *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestMetadataLogDownload(t *testing.T) {
	s := titleFixture(t)
	w := getRaw(t, s, "/api/stations/1/metadata-log?date=2026-12-10")
	header := "# OASA title log: Test Radio\n# Stream: https://radio.example/live?…\n# Times are UTC (RFC 3339). Format: with timestamps\n" +
		"# Playing at 2026-12-10T00:00:00Z: Night - Song (since 2026-12-09T23:58:00Z)\n"
	want := header + "2026-12-10T08:15:03Z\tArtist - Title\n2026-12-10T08:18:00Z\t-\n2026-12-10T08:18:02Z\tArtist - Title\n" +
		"2026-12-10T08:21:00Z\tOther - Song\n2026-12-10T08:24:00Z\tFlap\n2026-12-10T08:24:01Z\tOther - Song\n"
	if w.Code != http.StatusOK || w.Body.String() != want {
		t.Fatalf("timestamps %d:\n%s", w.Code, w.Body)
	}
	if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="test-2026-12-10-timestamps.txt"` {
		t.Fatalf("headers %v", w.Header())
	}
	w = getRaw(t, s, "/api/stations/1/metadata-log?date=2026-12-10&format=tracklist&bom=1")
	if !strings.HasPrefix(w.Body.String(), "\xef\xbb\xbf# OASA title log") || !strings.HasSuffix(w.Body.String(), "Format: track list\n"+
		"# Playing at 2026-12-10T00:00:00Z: Night - Song (since 2026-12-09T23:58:00Z)\nArtist - Title\nOther - Song\n") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "test-2026-12-10-tracklist.txt") {
		t.Fatalf("track list:\n%q", w.Body)
	}
	// The station's choice is the default.
	if err := setTitleOptions(context.Background(), s.DB, 1, titleOptions{MetadataLog: "tracklist"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if w = getRaw(t, s, "/api/stations/1/metadata-log?date=2026-12-10"); !strings.Contains(w.Header().Get("Content-Disposition"), "tracklist") {
		t.Fatalf("default format: %v", w.Header())
	}
	for path, code := range map[string]int{
		"/api/stations/1/metadata-log":                             http.StatusBadRequest,
		"/api/stations/1/metadata-log?date=2026-13-01":             http.StatusBadRequest,
		"/api/stations/1/metadata-log?date=2026-12-10&format=html": http.StatusBadRequest,
		"/api/stations/9/metadata-log?date=2026-12-10":             http.StatusNotFound,
		"/api/stations/x/metadata-log?date=2026-12-10":             http.StatusBadRequest,
	} {
		if w := getRaw(t, s, path); w.Code != code {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/stations/1/metadata-log?date=2026-12-10", nil)
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous download: %d", w.Code)
	}
}

func TestTrackExportJSONAndEnds(t *testing.T) {
	s := titleFixture(t)
	w := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&date=2026-12-10&format=json")
	var out struct {
		Tracks []map[string]any `json:"tracks"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Tracks) != 7 {
		t.Fatalf("json %d %s", w.Code, w.Body)
	}
	first := out.Tracks[0]
	if first["raw_text"] != "Artist - Title" || first["end_time"] != "2026-12-10T08:18:00Z" || first["duration_sec"] != 177.0 {
		t.Fatalf("first %v", first)
	}
	if out.Tracks[1]["no_title"] != true || out.Tracks[3]["ignored"] != true {
		t.Fatalf("flags %v", out.Tracks)
	}
	// The last title ends with the coverage (09:00), not open-ended.
	if last := out.Tracks[6]; last["end_time"] != "2026-12-10T09:00:00Z" {
		t.Fatalf("last %v", last)
	}
	// Without a date the export covers every title, including the one from the
	// previous day (the open end once
	// overflowed and matched nothing).
	all := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&format=json")
	out.Tracks = nil
	if all.Code != http.StatusOK || json.Unmarshal(all.Body.Bytes(), &out) != nil || len(out.Tracks) != 8 {
		t.Fatalf("undated json %d %s", all.Code, all.Body)
	}
	text := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&date=2026-12-10&format=txt").Body.String()
	if strings.Contains(text, "Hudba") || !strings.Contains(text, "08:18:00 UTC -\n") {
		t.Fatalf("text export:\n%s", text)
	}
}

func TestStationTitleOptionsAPI(t *testing.T) {
	s := userAgentServer(t)
	body := `{"name":"T","slug":"t","stream_url":"https://radio.example/s","mode":"bypass","transcode_codec":"opus","bitrate":"96k",
		"segment_minutes":5,"retention_days":30,"capture":"metadata","metadata_log":"tracklist","title_order":"auto","title_ignore":[" ^www\\. ",""]}`
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", body); code != http.StatusCreated {
		t.Fatalf("create %d %v", code, out)
	}
	code, out := roleCall(t, s, "viewer", http.MethodGet, "/api/stations", "")
	stations, _ := out["stations"].([]any)
	if code != http.StatusOK || len(stations) != 1 {
		t.Fatalf("list %d %v", code, out)
	}
	station := stations[0].(map[string]any)
	if station["capture"] != "metadata" || station["metadata_log"] != "tracklist" || station["title_order"] != "auto" ||
		len(station["title_ignore"].([]any)) != 1 || station["title_ignore"].([]any)[0] != `^www\.` || station["current_track"] != nil {
		t.Fatalf("station %v", station)
	}
	// Omitted options are kept; invalid ones are refused.
	edit := `{"name":"T","slug":"t","stream_url":"https://radio.example/s","mode":"bypass","transcode_codec":"opus","bitrate":"96k",
		"segment_minutes":5,"retention_days":30,"capture":"audio"}`
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations/1/settings", edit); code != http.StatusOK {
		t.Fatalf("edit %d %v", code, out)
	}
	options, err := loadTitleOptions(context.Background(), s.DB, 1)
	if err != nil || options.Capture != "audio" || options.MetadataLog != "tracklist" || len(options.TitleIgnore) != 1 {
		t.Fatalf("options %+v %v", options, err)
	}
	for _, bad := range []string{`"capture":"video"`, `"metadata_log":"csv"`, `"title_order":"random"`, `"title_ignore":["("]`} {
		request := strings.Replace(edit, `"capture":"audio"`, bad, 1)
		if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations/1/settings", request); code != http.StatusBadRequest ||
			out["detail"] != invalidTitleOptions && out["error"] != invalidTitleOptions {
			t.Errorf("%s: %d %v", bad, code, out)
		}
	}
	if code, _ := roleCall(t, s, "viewer", http.MethodPost, "/api/stations/1/settings", edit); code != http.StatusForbidden {
		t.Fatalf("viewer edit: %d", code)
	}
}

func TestStationSpecsDeclareTitleCapture(t *testing.T) {
	specs, err := ParseStationSpecs(`[{"slug":"t","name":"T","url":"https://radio.example/s","capture":"metadata","metadata_log":"tracklist"}]`)
	if err != nil || specs[0].Capture != "metadata" || specs[0].TitleOrder != "artist-title" {
		t.Fatalf("specs %+v %v", specs, err)
	}
	if _, err := ParseStationSpecs(`[{"slug":"t","name":"T","url":"https://radio.example/s","capture":"video"}]`); err == nil {
		t.Fatal("unknown capture accepted")
	}
	if _, err := ParseStationSpecs(`[{"slug":"t","name":"T","url":"https://radio.example/s","title_ignore":["("]}]`); err == nil {
		t.Fatal("invalid ignore pattern accepted")
	}
	s := userAgentServer(t)
	if err := SyncStations(context.Background(), s.DB, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	options, err := loadTitleOptions(context.Background(), s.DB, 1)
	if err != nil || options.Capture != "metadata" || options.MetadataLog != "tracklist" {
		t.Fatalf("synced %+v %v", options, err)
	}
}

func TestTelegramMetalog(t *testing.T) {
	s := titleFixture(t)
	initTelegramInbox(t, s.DB, "users")
	h := &TelegramCommands{Exports: t.TempDir(), Downloads: "users", Now: func() time.Time { return time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC) }}
	reply := handleReply(t, s.DB, h, as(viewer, "metalog", "1:2026-12-10:tracklist"), nil)
	if len(reply.Documents) != 1 || reply.Documents[0].Name != "test-2026-12-10-tracklist.txt" || !strings.Contains(reply.Text, "Test Radio") {
		t.Fatalf("reply %+v", reply)
	}
	content, err := os.ReadFile(reply.Documents[0].Path)
	if err != nil || !strings.HasSuffix(string(content), "\nArtist - Title\nOther - Song\n") ||
		filepath.Dir(reply.Documents[0].Path) != filepath.Join(h.Exports, "metalog") {
		t.Fatalf("document %q %v", content, err)
	}
	h.Downloads = "off"
	if reply := handleReply(t, s.DB, h, as(viewer, "metalog", "1:2026-12-10"), nil); len(reply.Documents) != 0 {
		t.Fatalf("policy off: %+v", reply)
	}
	for _, text := range []string{"/metalog 1 2026-12-10", "/metalog 1 2026-12-10 timestamps"} {
		u, ok := telegramParse(text)
		if !ok || u != "metalog" {
			t.Errorf("%s not accepted", text)
		}
	}
	if _, ok := telegramParse("/metalog 1 2026-12-10 csv"); ok {
		t.Error("unknown format accepted")
	}
}

// telegramParse checks the command parser through ParseMetalog.
func telegramParse(text string) (string, bool) {
	fields := strings.Fields(text)
	if len(fields) < 3 || fields[0] != "/metalog" {
		return "", false
	}
	_, _, _, ok := telegram.ParseMetalog(strings.Join(fields[1:], ":"))
	return "metalog", ok
}

func TestTitlesOnlyLivenessReportsTracker(t *testing.T) {
	s := userAgentServer(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'T','t','https://radio.example/s','x');
		INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(1,1,0,'')`); err != nil {
		t.Fatal(err)
	}
	if err := setTitleOptions(context.Background(), s.DB, 1, titleOptions{Capture: "metadata"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`,
		epochSeconds(now.Add(-time.Hour)), epochSeconds(now.Add(-10*time.Second))); err != nil {
		t.Fatal(err)
	}
	s.Recorders = &fakeRecorder{state: "tracking"}
	stations, err := s.RecordingLiveness(context.Background())
	if err != nil || len(stations) != 1 || stations[0].State != "ok" || stations[0].Capture != "metadata" || stations[0].LastMetadataAt == nil {
		t.Fatalf("liveness %+v %v", stations, err)
	}
	if message := livenessMessage("en", StationLiveness{ID: 1, Name: "T", Capture: "metadata", StaleAfterSeconds: 240, RecorderState: "tracking"}, false); !strings.Contains(message, "no title connection") || strings.Contains(message, "segment") {
		t.Fatalf("message %q", message)
	}
}

func TestRetentionPreservesUnverifiedTitleLogs(t *testing.T) {
	root := t.TempDir()
	s := userAgentServer(t)
	s.Recordings = root
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,retention_days,created_at) VALUES(1,'T','t','https://radio.example/s',7,'x')`); err != nil {
		t.Fatal(err)
	}
	if err := setRetentionPolicy(context.Background(), s.DB, 1, true, now); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "t", "metadata")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"2026-11-01.txt", "2026-12-09.txt", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RetentionPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-11-01.txt")); err != nil {
		t.Fatal("deleted without OASA_RETENTION_DELETE")
	}
	s.RetentionDelete = true
	if _, err := s.RetentionPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-11-01.txt")); err != nil {
		t.Fatal("old title log was deleted without copy verification")
	}
	for _, name := range []string{"2026-12-09.txt", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s removed", name)
		}
	}
}

func TestDailyArchiveOfTitlesOnlyDay(t *testing.T) {
	s := titleFixture(t)
	s.Exports = t.TempDir()
	if err := setTitleOptions(context.Background(), s.DB, 1, titleOptions{Capture: "metadata"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,delete_after_verify,
		rights_confirmed_at,updated_at,delete_recordings) VALUES(1,1,0,'','auto','2026-12-10',0,'','x',0);
		INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-10','pending','x','x')`); err != nil {
		t.Fatal(err)
	}
	status, err := s.renderDay(context.Background(), 1, "2026-12-10")
	if err != nil || status != "local" {
		t.Fatalf("render %q %v", status, err)
	}
	var kinds, path string
	if err := s.DB.QueryRow(`SELECT group_concat(kind),max(path) FROM go_daily_archive_files WHERE station_id=1`).Scan(&kinds, &path); err != nil || kinds != "notes" {
		t.Fatalf("files %q %v", kinds, err)
	}
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "2026-12-10T08:15:03Z\tArtist - Title\n") || strings.Contains(string(content), "Hudba") {
		t.Fatalf("day file %q %v", content, err)
	}
	if !strings.Contains(string(content), metadata.LogHeader("Test Radio", "https://radio.example/live", metadata.FormatTimestamps)[:30]) {
		t.Fatalf("day file header %q", content)
	}
}

func TestSegmentTitlesCoverChangesInsideSegments(t *testing.T) {
	s := titleFixture(t)
	day := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	rows, _, err := loadTracks(context.Background(), s.DB, 1, day, day.Add(24*time.Hour), 100)
	if err == nil {
		err = fillTrackEnds(context.Background(), s.DB, 1, rows, day.Add(24*time.Hour))
	}
	if err != nil {
		t.Fatal(err)
	}
	segments := []archive.Segment{
		{Start: day.Add(8*time.Hour + 16*time.Minute), End: day.Add(8*time.Hour + 22*time.Minute)},
		{Start: day.Add(8*time.Hour + 22*time.Minute), End: day.Add(8*time.Hour + 23*time.Minute)},
	}
	result := []map[string]any{{}, {}}
	segmentTitles(result, segments, rows)
	first := result[0]["titles"].([]map[string]any)
	second := result[1]["titles"].([]map[string]any)
	if len(first) != 3 || first[0]["continued"] != true || first[0]["end_time"] != "2026-12-10T08:18:00Z" ||
		first[1]["continued"] != false || first[2]["raw_text"] != "Other - Song" {
		t.Fatalf("first segment %v", first)
	}
	// The title spanning the boundary is continued in the next segment,
	// not a new entry.
	if len(second) != 1 || second[0]["raw_text"] != "Other - Song" || second[0]["continued"] != true {
		t.Fatalf("second segment %v", second)
	}
}

// The track export names files <slug>-<day>-<format>, adds a BOM only on
// ?bom=1, serves the tracklist and timestamps formats of the title log, and
// writes one line per title even for older rows with control characters.
func TestTrackExportNamesFormatsAndCleansOldRows(t *testing.T) {
	s := titleFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at)
		VALUES(1,?,'2026-12-10T08:30:00Z',?,'x')`, "Old\tRow\r\nWith\x00Controls", epochSeconds(time.Date(2026, 12, 10, 8, 30, 0, 0, time.UTC))); err != nil {
		t.Fatal(err)
	}
	w := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&date=2026-12-10&format=txt")
	if w.Header().Get("Content-Disposition") != `attachment; filename=test-2026-12-10-tracks.txt` ||
		strings.HasPrefix(w.Body.String(), "\xef\xbb\xbf") || !strings.Contains(w.Body.String(), " Old Row  WithControls\n") {
		t.Fatalf("txt %v\n%q", w.Header(), w.Body)
	}
	w = getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&format=csv&bom=1")
	if w.Header().Get("Content-Disposition") != `attachment; filename=test-all-tracks.csv` || !strings.HasPrefix(w.Body.String(), "\xef\xbb\xbftimestamp,") {
		t.Fatalf("csv %v\n%q", w.Header(), w.Body)
	}
	w = getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&date=2026-12-10&format=tracklist&bom=1")
	if w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != `attachment; filename=test-2026-12-10-tracklist.txt` ||
		w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || !strings.HasPrefix(w.Body.String(), "\xef\xbb\xbf# OASA title log") ||
		!strings.HasSuffix(w.Body.String(), "Artist - Title\nOther - Song\nOld Row  WithControls\n") {
		t.Fatalf("tracklist %d %v\n%q", w.Code, w.Header(), w.Body)
	}
	w = getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&date=2026-12-10&format=timestamps")
	if !strings.Contains(w.Body.String(), "2026-12-10T08:18:00Z\t-\n") || !strings.Contains(w.Header().Get("Content-Disposition"), "test-2026-12-10-timestamps.txt") {
		t.Fatalf("timestamps %v\n%s", w.Header(), w.Body)
	}
	if w := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&format=tracklist"); w.Code != http.StatusBadRequest {
		t.Fatalf("tracklist without a day: %d", w.Code)
	}
}

// A title that two connections confirmed as still playing keeps its real end
// when a connection between them dropped before it showed any title.
func TestTitleEndSurvivesAReconnectWithoutTitles(t *testing.T) {
	s := userAgentServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://radio.example/live','x')`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := time.Date(2026, 12, 9, 23, 50, 0, 0, time.UTC)
	s.Now = func() time.Time { return start.Add(3 * time.Hour) }
	o := &metadata.Observer{DB: s.DB, Station: 1}
	connect := func(from, to time.Duration, titles ...string) {
		t.Helper()
		id, err := metadata.StartCoverage(ctx, s.DB, 1, start.Add(from))
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Begin(ctx, id, start.Add(from)); err != nil {
			t.Fatal(err)
		}
		for i, title := range titles {
			// The first title at once, the next one an hour after the start.
			at := start.Add(from)
			if i > 0 {
				at = start.Add(time.Hour)
			}
			if _, _, err := o.Observe(ctx, metadata.Observation{At: at, Raw: title, Source: metadata.SourceICY}); err != nil {
				t.Fatal(err)
			}
		}
		if err := metadata.ExtendCoverage(ctx, s.DB, id, start.Add(to)); err != nil {
			t.Fatal(err)
		}
	}
	connect(0, 5*time.Minute, "Artist - Long Mix")
	connect(5*time.Minute+time.Second, 5*time.Minute+2*time.Second) // dropped before a title
	connect(5*time.Minute+4*time.Second, 65*time.Minute, "Artist - Long Mix", "Next - Song")

	var out struct {
		Tracks []struct {
			Raw string `json:"raw_text"`
			End string `json:"end_time"`
		} `json:"tracks"`
	}
	w := getRaw(t, s, "/api/timeshift/tracks/export?station_id=1&format=json")
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Tracks) != 2 {
		t.Fatalf("%v %s", err, w.Body)
	}
	if out.Tracks[0].End != "2026-12-10T00:50:00Z" {
		t.Errorf("%q ends at %s, but it played until 2026-12-10T00:50:00Z", out.Tracks[0].Raw, out.Tracks[0].End)
	}
	log := getRaw(t, s, "/api/stations/1/metadata-log?date=2026-12-10").Body.String()
	if !strings.Contains(log, "# Playing at 2026-12-10T00:00:00Z: Artist - Long Mix") {
		t.Errorf("the title on air at midnight is missing:\n%s", log)
	}
}

// A connection that dropped without a title does not bridge a real gap: a
// title no later connection confirmed still ends where it was last verified.
func TestTitleEndStopsAtAGapWithoutConfirmation(t *testing.T) {
	s := userAgentServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://radio.example/live','x');
		INSERT INTO metadata_logs(id,station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,1,'A - One','x',1000,'x'),(2,1,'B - Two','x',5000,'x');
		INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,1000,1100),(1,1200,1201),(1,5000,5100)`); err != nil {
		t.Fatal(err)
	}
	rows := []trackRow{{ID: 1, Epoch: 1000, Raw: "A - One"}, {ID: 2, Epoch: 5000, Raw: "B - Two"}}
	if err := fillTrackEnds(context.Background(), s.DB, 1, rows, epochTime(9000)); err != nil {
		t.Fatal(err)
	}
	if rows[0].End != 1100 {
		t.Errorf("the title ends at %v, want 1100", rows[0].End)
	}
}

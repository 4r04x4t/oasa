package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
)

func userAgentServer(t *testing.T) *Server {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s
}

func roleCall(t *testing.T, s *Server, cookie, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func storedUserAgent(t *testing.T, db *sql.DB, id int64) (string, bool) {
	t.Helper()
	var ua string
	err := db.QueryRow(`SELECT user_agent FROM go_station_options WHERE station_id=?`, id).Scan(&ua)
	if err == sql.ErrNoRows {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return ua, true
}

func listedStations(t *testing.T, s *Server, cookie string) map[string]map[string]any {
	t.Helper()
	code, out := roleCall(t, s, cookie, http.MethodGet, "/api/stations", "")
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, out)
	}
	stations := map[string]map[string]any{}
	for _, item := range out["stations"].([]any) {
		station := item.(map[string]any)
		stations[station["slug"].(string)] = station
	}
	return stations
}

func stationBody(slug, extra string) string {
	return fmt.Sprintf(`{"name":"Radio","slug":%q,"stream_url":"https://radio.example/mp3","description":"","mode":"bypass",
		"transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":false,"retention_days":30%s}`, slug, extra)
}

func TestStationUserAgentAPI(t *testing.T) {
	s := userAgentServer(t)
	code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("radio", `,"user_agent":"  VLC/3.0.20 LibVLC/3.0.20 "`))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	id := int64(out["id"].(float64))
	if ua, ok := storedUserAgent(t, s.DB, id); !ok || ua != "VLC/3.0.20 LibVLC/3.0.20" {
		t.Fatalf("stored: %q %v", ua, ok)
	}
	if got := listedStations(t, s, "admin")["radio"]; got["user_agent"] != "VLC/3.0.20 LibVLC/3.0.20" || got["declared"] != false {
		t.Fatalf("admin view: %v", got)
	}
	if got := listedStations(t, s, "viewer")["radio"]; got == nil || got["user_agent"] != nil {
		t.Fatalf("viewer sees the User-Agent: %v", got)
	} else if _, present := got["user_agent"]; present {
		t.Fatal("the user_agent key must be absent for viewers")
	}
	settings := fmt.Sprintf("/api/stations/%d/settings", id)
	// Omitted: unchanged.
	if code, out := roleCall(t, s, "admin", http.MethodPost, settings, stationBody("radio", "")); code != http.StatusOK {
		t.Fatalf("update without the field: %d %v", code, out)
	}
	if ua, _ := storedUserAgent(t, s.DB, id); ua != "VLC/3.0.20 LibVLC/3.0.20" {
		t.Fatalf("omitted field changed the value: %q", ua)
	}
	// Invalid: rejected with the specific message, nothing changes.
	for _, bad := range []string{`"a\r\nb"`, `"Böngésző/1.0"`, `"` + strings.Repeat("a", 257) + `"`} {
		code, out := roleCall(t, s, "admin", http.MethodPost, settings,
			strings.Replace(stationBody("radio", `,"user_agent":`+bad), `"name":"Radio"`, `"name":"Renamed"`, 1))
		if code != http.StatusBadRequest || out["detail"] != invalidUserAgent {
			t.Fatalf("invalid %s: %d %v", bad, code, out)
		}
	}
	var name string
	_ = s.DB.QueryRow(`SELECT name FROM stations WHERE id=?`, id).Scan(&name)
	if ua, _ := storedUserAgent(t, s.DB, id); ua != "VLC/3.0.20 LibVLC/3.0.20" || name != "Radio" {
		t.Fatalf("rejected update changed the station: %q %q", ua, name)
	}
	// A new value replaces it.
	if code, out := roleCall(t, s, "admin", http.MethodPost, settings, stationBody("radio", `,"user_agent":"Winamp/5.9"`)); code != http.StatusOK {
		t.Fatalf("set: %d %v", code, out)
	}
	if ua, _ := storedUserAgent(t, s.DB, id); ua != "Winamp/5.9" {
		t.Fatalf("set: %q", ua)
	}
	// "" returns to the defaults.
	if code, out := roleCall(t, s, "admin", http.MethodPost, settings, stationBody("radio", `,"user_agent":""`)); code != http.StatusOK {
		t.Fatalf("clear: %d %v", code, out)
	}
	if ua, _ := storedUserAgent(t, s.DB, id); ua != "" {
		t.Fatalf("not cleared: %q", ua)
	}
	if got := listedStations(t, s, "admin")["radio"]; got["user_agent"] != "" {
		t.Fatalf("after clearing: %v", got["user_agent"])
	}
	// Create: invalid gives the specific message and saves nothing; an
	// empty value stores no row.
	code, out = roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("other", `,"user_agent":"a\nb"`))
	if code != http.StatusBadRequest || out["detail"] != invalidUserAgent {
		t.Fatalf("invalid create: %d %v", code, out)
	}
	if _, ok := listedStations(t, s, "admin")["other"]; ok {
		t.Fatal("station saved despite the invalid User-Agent")
	}
	code, out = roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("plain", `,"user_agent":"   "`))
	if code != http.StatusCreated {
		t.Fatalf("create with empty: %d %v", code, out)
	}
	if _, ok := storedUserAgent(t, s.DB, int64(out["id"].(float64))); ok {
		t.Fatal("an empty User-Agent created a row")
	}
	// Viewers cannot change it.
	if code, _ := roleCall(t, s, "viewer", http.MethodPost, settings, stationBody("radio", `,"user_agent":"X/1"`)); code != http.StatusForbidden {
		t.Fatalf("viewer update: %d", code)
	}
	if code, _ := roleCall(t, s, "viewer", http.MethodPost, "/api/stations", stationBody("viewer", `,"user_agent":"X/1"`)); code != http.StatusForbidden {
		t.Fatalf("viewer create: %d", code)
	}
}

func TestStationsListMarksDeclaredStations(t *testing.T) {
	s := userAgentServer(t)
	specs, err := ParseStationSpecs(`[{"slug":"cloud","name":"Cloud","url":"https://c.example/"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncStations(context.Background(), s.DB, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, _ := roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("manual", "")); code != http.StatusCreated {
		t.Fatal(code)
	}
	s.DeclaredSlugs = map[string]bool{"cloud": true}
	stations := listedStations(t, s, "viewer")
	if stations["cloud"]["declared"] != true || stations["manual"]["declared"] != false {
		t.Fatalf("declared: %v %v", stations["cloud"]["declared"], stations["manual"]["declared"])
	}
}

func TestExtraStreamInheritsUserAgent(t *testing.T) {
	s := userAgentServer(t)
	code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("radio", `,"user_agent":"Parent/1"`))
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	parent := int64(out["id"].(float64))
	add := func(body string) (int, map[string]any) {
		return roleCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/stations/%d/streams", parent), body)
	}
	for _, tc := range []struct {
		body, want string
		row        bool
	}{
		{`{"label":"Inherit","stream_url":"https://radio.example/a"}`, "Parent/1", true},
		{`{"label":"Default","stream_url":"https://radio.example/b","user_agent":""}`, "", false},
		{`{"label":"Own","stream_url":"https://radio.example/c","user_agent":" X/1 "}`, "X/1", true},
	} {
		code, out := add(tc.body)
		if code != http.StatusCreated {
			t.Fatalf("%s: %d %v", tc.body, code, out)
		}
		ua, ok := storedUserAgent(t, s.DB, int64(out["id"].(float64)))
		if ua != tc.want || ok != tc.row {
			t.Errorf("%s: %q %v", tc.body, ua, ok)
		}
	}
	var before int
	_ = s.DB.QueryRow(`SELECT count(*) FROM stations`).Scan(&before)
	if code, out := add(`{"label":"Bad","stream_url":"https://radio.example/d","user_agent":"a\r\nb"}`); code != http.StatusBadRequest || out["detail"] != "Invalid stream details" {
		t.Fatalf("invalid: %d %v", code, out)
	}
	var after int
	_ = s.DB.QueryRow(`SELECT count(*) FROM stations`).Scan(&after)
	if after != before {
		t.Fatalf("stations %d -> %d after a rejected stream", before, after)
	}
	// A parent without a custom value gives its streams none either.
	code, out = roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("plain", ""))
	if code != http.StatusCreated {
		t.Fatal(code)
	}
	plain := int64(out["id"].(float64))
	code, out = roleCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/stations/%d/streams", plain), `{"label":"Copy","stream_url":"https://radio.example/e"}`)
	if code != http.StatusCreated {
		t.Fatalf("plain stream: %d %v", code, out)
	}
	if _, ok := storedUserAgent(t, s.DB, int64(out["id"].(float64))); ok {
		t.Fatal("a stream of a default station got a row")
	}
}

func TestUserAgentTableAddedToExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	start := strings.Index(schema, "CREATE TABLE IF NOT EXISTS go_station_options")
	if start < 0 {
		t.Fatal("go_station_options not in the schema")
	}
	end := start + strings.Index(schema[start:], ");") + 2
	legacy := schema[:start] + schema[end:]
	db, err := sql.Open("sqlite3", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Old','old','https://o.example/','2026-01-01');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,created_at)
			VALUES(1,1,'a.mp3','old/a.mp3','2026-01-01T00:00:00Z','2026-01-01T00:05:00Z',300,1234,'mp3','x')`); err != nil {
		t.Fatal(err)
	}
	var table int
	_ = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='go_station_options'`).Scan(&table)
	db.Close()
	if table != 0 {
		t.Fatal("the legacy fixture already has the table")
	}
	for range 2 {
		migrated, err := OpenDatabase(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		var name, path string
		var size int64
		if err := migrated.QueryRow(`SELECT s.name,g.filepath,g.size_bytes FROM stations s JOIN segments g ON g.station_id=s.id`).
			Scan(&name, &path, &size); err != nil || name != "Old" || path != "old/a.mp3" || size != 1234 {
			t.Fatalf("legacy data changed: %q %q %d %v", name, path, size, err)
		}
		var rows int
		if err := migrated.QueryRow(`SELECT count(*) FROM go_station_options`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("options table: %d %v", rows, err)
		}
		s := New(migrated, "", "", false)
		s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
		if got := listedStations(t, s, "admin")["old"]; got["user_agent"] != "" {
			t.Fatalf("legacy station: %v", got)
		}
		options, err := loadStationOptions(context.Background(), migrated, 1)
		if err != nil || options.UserAgent != "" {
			t.Fatalf("legacy options: %+v %v", options, err)
		}
		migrated.Close()
	}
}

func TestStationDeleteCascadesUserAgent(t *testing.T) {
	s := userAgentServer(t)
	code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stations", stationBody("radio", `,"user_agent":"X/1"`))
	if code != http.StatusCreated {
		t.Fatal(code)
	}
	id := int64(out["id"].(float64))
	if _, err := s.DB.Exec(`DELETE FROM stations WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, ok := storedUserAgent(t, s.DB, id); ok {
		t.Fatal("the option row outlived its station")
	}
}

func TestStreamFinderUserAgent(t *testing.T) {
	s := userAgentServer(t)
	var mu sync.Mutex
	var agents []string
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.UserAgent())
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><title>Test</title><body>No player here</body></html>")
	}))
	defer page.Close()
	s.StreamFinder = streamfind.NewFinder(streamfind.NewFetcher(true), "ffprobe", nil)
	body := func(ua string) string {
		return fmt.Sprintf(`{"page_url":%q,"user_agent":%q}`, page.URL+"/", ua)
	}
	code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stream-finder", body("a\r\nb"))
	if code != http.StatusBadRequest || out["detail"] != invalidUserAgent || s.finderBusy.Load() {
		t.Fatalf("invalid: %d %v busy=%v", code, out, s.finderBusy.Load())
	}
	if len(agents) != 0 {
		t.Fatal("the page was read despite the invalid User-Agent")
	}
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stream-finder", body(" Mozilla/5.0 (X11; Linux x86_64) ")); code != http.StatusOK {
		t.Fatalf("scan: %d %v", code, out)
	}
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/stream-finder", fmt.Sprintf(`{"page_url":%q}`, page.URL+"/")); code != http.StatusOK {
		t.Fatalf("scan without: %d %v", code, out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(agents) != 2 || agents[0] != "Mozilla/5.0 (X11; Linux x86_64)" || agents[1] != "oasa-stream-finder/1.0" {
		t.Fatalf("page requests: %q", agents)
	}
}

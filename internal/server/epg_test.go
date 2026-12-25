package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/epg"
	"onlineaudiostreamarchiver/internal/streamfind"
)

// epgDay is the UTC day of the EPG fixtures.
var epgDay = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// guideServer serves programme guide fixtures and counts requests.
type guideServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string]string
	etags  map[string]string
	hits   map[string]int
	agents map[string]string
	notMod map[string]int
}

func newGuideServer(t *testing.T) *guideServer {
	g := &guideServer{bodies: map[string]string{}, etags: map[string]string{}, hits: map[string]int{}, agents: map[string]string{}, notMod: map[string]int{}}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.hits[r.URL.Path]++
		g.agents[r.URL.Path] = r.Header.Get("User-Agent")
		body, ok := g.bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if tag := g.etags[r.URL.Path]; tag != "" {
			if r.Header.Get("If-None-Match") == tag {
				g.notMod[r.URL.Path]++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", tag)
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *guideServer) set(path, body, etag string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bodies[path], g.etags[path] = body, etag
}

func (g *guideServer) count(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.hits[path]
}

const adminPassword = "correct horse battery staple"

// epgServer has station 1 ("Radio"), an admin with a real password, a
// viewer and an EPG fetcher that may reach the test servers.
func epgServer(t *testing.T) (*Server, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(context.Background(), db, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(1,'Radio','radio','https://radio.example/live',5,'x')`); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := db.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role); err != nil {
		t.Fatal(err)
	}
	s := New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
	files := filepath.Join(dir, "epg")
	if err := os.MkdirAll(files, 0700); err != nil {
		t.Fatal(err)
	}
	fetcher := streamfind.NewFetcher(true)
	fetcher.UserAgent = "oasa-epg/1.0"
	s.EPG = &EPGConfig{Fetcher: fetcher, Refresh: 6 * time.Hour, DaysAhead: 2, FilesDir: files}
	now := epgDay.Add(4 * time.Hour)
	s.Now = func() time.Time { return now }
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 99, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s, &now
}

func epgCall(t *testing.T, s *Server, cookie, method, path, body string) (int, map[string]any) {
	t.Helper()
	return roleCall(t, s, cookie, method, path, body)
}

func createSource(t *testing.T, s *Server, body string) int64 {
	t.Helper()
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources", body)
	if code != http.StatusCreated {
		t.Fatalf("create %s: %d %v", body, code, out)
	}
	return int64(out["id"].(float64))
}

func guideXML(programmes ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><tv><channel id="radiox"><display-name>Radio X</display-name></channel>`)
	for _, p := range programmes {
		b.WriteString(p)
	}
	b.WriteString(`</tv>`)
	return b.String()
}

func xmltvProgramme(title string, start, end time.Duration) string {
	stamp := func(d time.Duration) string { return epgDay.Add(d).Format("20060102150405") + " +0000" }
	return fmt.Sprintf(`<programme start="%s" stop="%s" channel="radiox"><title>%s</title></programme>`, stamp(start), stamp(end), title)
}

type storedProgramme struct {
	title, kind, label, updated string
	start                       float64
	observed                    bool
	source                      sql.NullInt64
}

func storedProgrammes(t *testing.T, db *sql.DB) map[string]storedProgramme {
	t.Helper()
	rows, err := db.Query(`SELECT title,source_kind,source_label,updated_at,start_epoch,observed,source_id FROM go_epg_programmes ORDER BY start_epoch`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]storedProgramme{}
	for rows.Next() {
		var p storedProgramme
		if err := rows.Scan(&p.title, &p.kind, &p.label, &p.updated, &p.start, &p.observed, &p.source); err != nil {
			t.Fatal(err)
		}
		out[p.title] = p
	}
	return out
}

func sourceState(t *testing.T, db *sql.DB, id int64) (failures int, lastError, nextDue string, count int) {
	t.Helper()
	if err := db.QueryRow(`SELECT failures,last_error,next_due,last_count FROM go_epg_sources WHERE id=?`, id).Scan(&failures, &lastError, &nextDue, &count); err != nil {
		t.Fatal(err)
	}
	return
}

func TestEPGSourceCRUDAndRoles(t *testing.T) {
	s, _ := epgServer(t)
	html := `{"station_id":1,"kind":"html","label":"Station site","url":"https://radio.example/schedule/{date}","config":{"item":"(?s)<li>(.*?)</li>","start":"<time>(\\d\\d:\\d\\d)</time>","title":"<h3>(.*?)</h3>","timezone":"Europe/Budapest"}}`
	id := createSource(t, s, html)
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources",
		`{"station_id":1,"kind":"html","url":"https://radio.example/","config":{"item":"<li>.*</li>","start":"(x)","title":"(y)"}}`); code != http.StatusBadRequest || out["detail"] != epg.MsgNoGroup {
		t.Fatalf("validation: %d %v", code, out)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources", strings.Replace(html, `"station_id":1`, `"station_id":7`, 1)); code != http.StatusNotFound {
		t.Fatalf("unknown station: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources", strings.Replace(html, `"label"`, `"user_agent":"bad\u0001","label"`, 1)); code != http.StatusBadRequest {
		t.Fatalf("invalid User-Agent: %d", code)
	}
	code, out := epgCall(t, s, "admin", http.MethodGet, "/api/epg/sources", "")
	sources := out["sources"].([]any)
	if code != http.StatusOK || len(sources) != 1 || sources[0].(map[string]any)["label"] != "Station site" ||
		sources[0].(map[string]any)["effective_refresh_seconds"].(float64) != 21600 || out["enabled"] != true {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, _ := epgCall(t, s, "viewer", http.MethodGet, "/api/epg/sources", ""); code != http.StatusForbidden {
		t.Fatalf("viewer sources: %d", code)
	}
	if code, _ := epgCall(t, s, "viewer", http.MethodGet, "/api/epg/programmes?station_id=1&date=2026-12-10", ""); code != http.StatusOK {
		t.Fatalf("viewer programmes: %d", code)
	}
	if code, _ := epgCall(t, s, "viewer", http.MethodPost, "/api/epg/sources", html); code != http.StatusForbidden {
		t.Fatalf("viewer create: %d", code)
	}
	r := httptest.NewRequest(http.MethodPost, "http://example.test/api/epg/sources", strings.NewReader(html))
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	r.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin create: %d", w.Code)
	}
	// Changing the address resets the conditional-request state.
	if _, err := s.DB.Exec(`UPDATE go_epg_sources SET etag='"x"',next_due='2030-01-01T00:00:00Z' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(strings.Replace(html, `"station_id":1,`, "", 1), "/schedule/{date}", "/guide/{date}", 1)
	if code, out := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d", id), updated); code != http.StatusOK {
		t.Fatalf("update: %d %v", code, out)
	}
	var etag, url, due string
	s.DB.QueryRow(`SELECT etag,url,next_due FROM go_epg_sources WHERE id=?`, id).Scan(&etag, &url, &due)
	if etag != "" || url != "https://radio.example/guide/{date}" || due != epgStamp(s.clock()) {
		t.Fatalf("after update: %q %q %q", etag, url, due)
	}
	if _, err := s.DB.Exec(`UPDATE go_epg_sources SET next_due='2030-01-01T00:00:00Z',failures=3 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d/refresh", id), "{}"); code != http.StatusAccepted {
		t.Fatalf("refresh: %d", code)
	}
	if failures, _, due, _ := sourceState(t, s.DB, id); failures != 0 || due != epgStamp(s.clock()) {
		t.Fatalf("refresh state: %d %q", failures, due)
	}
	// Declared sources only change enabled and priority.
	s.DB.Exec(`UPDATE go_epg_sources SET declared=1 WHERE id=?`, id)
	if code, _ := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d", id), strings.Replace(updated, "guide", "other", 1)); code != http.StatusConflict {
		t.Fatalf("declared change: %d", code)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d", id),
		strings.Replace(updated, `"label"`, `"enabled":false,"priority":7,"label"`, 1)); code != http.StatusOK {
		t.Fatalf("declared enable/priority: %d", code)
	}
	for i := 1; i < epgMaxSources; i++ {
		createSource(t, s, html)
	}
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources", html); code != http.StatusConflict || out["detail"] != msgTooManySources {
		t.Fatalf("source limit: %d %v", code, out)
	}
}

func TestEPGWorkerRefreshRules(t *testing.T) {
	s, now := epgServer(t)
	g := newGuideServer(t)
	g.set("/guide.xml", guideXML(xmltvProgramme("Morning", 5*time.Hour, 8*time.Hour), xmltvProgramme("Music", 8*time.Hour, 11*time.Hour),
		xmltvProgramme("Noon news", 11*time.Hour, 12*time.Hour), xmltvProgramme("Evening", 18*time.Hour, 20*time.Hour)), "")
	id := createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"Guide","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"},"user_agent":"Source/1.0"}`)
	ctx := context.Background()
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	stored := storedProgrammes(t, s.DB)
	if len(stored) != 4 || stored["Morning"].kind != "xmltv" || stored["Morning"].label != "Guide" || stored["Morning"].observed {
		t.Fatalf("stored: %+v", stored)
	}
	if g.agents["/guide.xml"] != "Source/1.0" {
		t.Errorf("User-Agent %q", g.agents["/guide.xml"])
	}
	failures, lastError, due, count := sourceState(t, s.DB, id)
	if failures != 0 || lastError != "" || count != 4 || due <= epgStamp(*now) {
		t.Fatalf("state: %d %q %q %d", failures, lastError, due, count)
	}
	// An identical body without ETag is skipped by its hash: nothing is
	// rewritten.
	s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, id)
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if again := storedProgrammes(t, s.DB); again["Music"].updated != stored["Music"].updated || g.count("/guide.xml") != 2 {
		t.Fatalf("hash skip: %q vs %q, %d requests", again["Music"].updated, stored["Music"].updated, g.count("/guide.xml"))
	}
	// The schedule changes after Morning started: Noon news is dropped and
	// deleted, while Morning (already started) is kept although missing.
	*now = epgDay.Add(6 * time.Hour)
	g.set("/guide.xml", guideXML(xmltvProgramme("Music", 8*time.Hour, 11*time.Hour), xmltvProgramme("Evening", 18*time.Hour, 20*time.Hour)), "")
	s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, id)
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	stored = storedProgrammes(t, s.DB)
	if _, ok := stored["Noon news"]; ok || len(stored) != 3 {
		t.Fatalf("after change: %+v", stored)
	}
	if _, ok := stored["Morning"]; !ok {
		t.Fatal("a started programme was deleted")
	}
	// An empty result is an error and deletes nothing.
	g.set("/guide.xml", guideXML(), "")
	s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, id)
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	failures, lastError, due, _ = sourceState(t, s.DB, id)
	if len(storedProgrammes(t, s.DB)) != 3 || failures != 1 || lastError == "" || due > epgStamp(now.Add(17*time.Minute)) || due < epgStamp(now.Add(13*time.Minute)) {
		t.Fatalf("empty parse: %d %q %q", failures, lastError, due)
	}
}

func TestEPGConditionalAndSharedRequests(t *testing.T) {
	s, _ := epgServer(t)
	g := newGuideServer(t)
	ics := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTART:20261210T070000Z\r\nDTEND:20261210T080000Z\r\nSUMMARY:Talk\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	g.set("/cal.ics", ics, `"v1"`)
	g.set("/shared.xml", guideXML(xmltvProgramme("Shared", 7*time.Hour, 8*time.Hour)), "")
	ical := createSource(t, s, `{"station_id":1,"kind":"ics","url":"`+g.URL+`/cal.ics"}`)
	createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"A","url":"`+g.URL+`/shared.xml","config":{"channel":"radiox"}}`)
	createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"B","url":"`+g.URL+`/shared.xml","config":{"channel":"radiox"}}`)
	ctx := context.Background()
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if g.count("/shared.xml") != 1 {
		t.Fatalf("two sources with one URL made %d requests", g.count("/shared.xml"))
	}
	var shared int
	s.DB.QueryRow(`SELECT count(*) FROM go_epg_programmes WHERE title='Shared'`).Scan(&shared)
	if shared != 2 {
		t.Fatalf("shared programmes: %d", shared)
	}
	before := storedProgrammes(t, s.DB)["Talk"].updated
	s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, ical)
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if g.notMod["/cal.ics"] != 1 || storedProgrammes(t, s.DB)["Talk"].updated != before {
		t.Fatalf("conditional request: %d 304s", g.notMod["/cal.ics"])
	}
	if _, lastError, _, count := sourceState(t, s.DB, ical); lastError != "" || count != 1 {
		t.Fatalf("after 304: %q %d", lastError, count)
	}
}

func TestEPGFileSourcesAndSymlinks(t *testing.T) {
	s, _ := epgServer(t)
	guide := guideXML(xmltvProgramme("From file", 7*time.Hour, 8*time.Hour))
	if err := os.WriteFile(filepath.Join(s.EPG.FilesDir, "guide.xml"), []byte(guide), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.xml")
	os.WriteFile(outside, []byte(guide), 0600)
	if err := os.Symlink(outside, filepath.Join(s.EPG.FilesDir, "link.xml")); err != nil {
		t.Fatal(err)
	}
	file := createSource(t, s, `{"station_id":1,"kind":"xmltv","config":{"file":"guide.xml","channel":"radiox"}}`)
	link := createSource(t, s, `{"station_id":1,"kind":"xmltv","config":{"file":"link.xml","channel":"radiox"}}`)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if _, lastError, _, count := sourceState(t, s.DB, file); lastError != "" || count != 1 {
		t.Fatalf("file source: %q %d", lastError, count)
	}
	if failures, lastError, _, _ := sourceState(t, s.DB, link); failures != 1 || !strings.Contains(lastError, "not a regular file") {
		t.Fatalf("symlink: %d %q", failures, lastError)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/epg/sources", `{"station_id":1,"kind":"xmltv","config":{"file":"../guide.xml"}}`); code != http.StatusBadRequest {
		t.Fatalf("path traversal accepted: %d", code)
	}
}

func TestEPGBackoff(t *testing.T) {
	now := epgDay
	for failures, want := range map[int]time.Duration{1: 15 * time.Minute, 2: 30 * time.Minute, 4: 2 * time.Hour, 7: 16 * time.Hour, 9: 24 * time.Hour, 30: 24 * time.Hour} {
		got := scheduleNext(epgSource{Failures: failures}, false, now, 6*time.Hour, 24*time.Hour).Sub(now)
		if got < want*9/10 || got > want*11/10 {
			t.Errorf("%d failures: %s, want about %s", failures, got, want)
		}
	}
	if got := scheduleNext(epgSource{RefreshSeconds: 3600}, true, now, 6*time.Hour, 24*time.Hour).Sub(now); got < 54*time.Minute || got > 66*time.Minute {
		t.Errorf("own interval: %s", got)
	}
}

func TestEPGTestEndpoint(t *testing.T) {
	s, _ := epgServer(t)
	g := newGuideServer(t)
	g.set("/guide.xml", guideXML(xmltvProgramme("Morning", 5*time.Hour, 8*time.Hour)), "")
	body := `{"station_id":1,"kind":"xmltv","url":"` + g.URL + `/guide.xml","config":{"channel":"radiox"}}`
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/test", body)
	if code != http.StatusOK || out["count"].(float64) != 1 || len(out["channels"].([]any)) != 1 {
		t.Fatalf("test: %d %v", code, out)
	}
	if n := len(storedProgrammes(t, s.DB)); n != 0 {
		t.Fatalf("the test stored %d programmes", n)
	}
	s.epgBusy.Store(true)
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/test", body); code != http.StatusConflict || out["detail"] != msgTestBusy {
		t.Fatalf("busy: %d %v", code, out)
	}
	s.epgBusy.Store(false)
	// Private addresses are refused unless allowed.
	s.EPG.Fetcher = streamfind.NewFetcher(false)
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/test", body); code != http.StatusBadRequest || out["detail"] != msgNotPublic {
		t.Fatalf("private address: %d %v", code, out)
	}
	g.set("/missing.xml", "", "")
	s.EPG.Fetcher = streamfind.NewFetcher(true)
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/epg/test", strings.Replace(body, "guide.xml", "nothing.xml", 1)); code != http.StatusBadGateway ||
		!strings.HasPrefix(out["detail"].(string), "The source cannot be read: ") || strings.Contains(out["detail"].(string), g.URL) {
		t.Fatalf("unreadable: %d %v", code, out)
	}
}

// seedTitles stores ICY titles (minutes after 06:00) and one coverage row.
func seedTitles(t *testing.T, db *sql.DB, coverFrom, coverTo time.Duration, titles map[int]string) {
	t.Helper()
	base := epgDay.Add(6 * time.Hour)
	if _, err := db.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`,
		epochSeconds(base.Add(coverFrom)), epochSeconds(base.Add(coverTo))); err != nil {
		t.Fatal(err)
	}
	for minute, title := range titles {
		at := base.Add(time.Duration(minute) * time.Minute)
		if _, err := db.Exec(`INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
			VALUES(1,'','',?,?,?,0,'x')`, title, at.Format(time.RFC3339Nano), epochSeconds(at)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEPGStreamDerivation(t *testing.T) {
	s, now := epgServer(t)
	*now = epgDay.Add(8 * time.Hour)
	seedTitles(t, s.DB, -time.Minute, 2*time.Hour, map[int]string{0: "Morning Show - Intro", 10: "Morning Show - News", 30: "Artist - Song",
		60: "Jazz Hour", 90: "Artist - Other"})
	id := createSource(t, s, `{"station_id":1,"kind":"stream","label":"Titles","config":{"rules":[{"pattern":"^(Morning Show|Jazz Hour)","title":"$1"}]}}`)
	if err := s.deriveObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored := storedProgrammes(t, s.DB)
	if len(stored) != 2 || !stored["Morning Show"].observed || stored["Morning Show"].kind != "stream" || stored["Jazz Hour"].source.Int64 != id {
		t.Fatalf("derived: %+v", stored)
	}
	// Re-deriving is idempotent; a rule change replaces the derived rows.
	if err := s.deriveObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.DB.Exec(`UPDATE go_epg_sources SET config=? WHERE id=?`, `{"rules":[{"pattern":"^Jazz Hour","mode":"span","max_minutes":240}],"backfill_hours":48}`, id)
	if err := s.deriveObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if stored = storedProgrammes(t, s.DB); len(stored) != 1 || stored["Jazz Hour"].title == "" {
		t.Fatalf("after rule change: %+v", stored)
	}
	// Without observations in the window nothing is deleted.
	*now = epgDay.Add(30 * 24 * time.Hour)
	if err := s.deriveObserved(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(storedProgrammes(t, s.DB)) != 1 {
		t.Fatal("rows were deleted although the window had no observations")
	}
}

func TestEPGDeleteSource(t *testing.T) {
	s, _ := epgServer(t)
	g := newGuideServer(t)
	g.set("/guide.xml", guideXML(xmltvProgramme("Morning", 5*time.Hour, 8*time.Hour), xmltvProgramme("Music", 8*time.Hour, 11*time.Hour)), "")
	keep := createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"Kept","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"}}`)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	s.DB.Exec(`INSERT INTO go_epg_observations(source_id,at_epoch,value) VALUES(?,1,'x')`, keep)
	code, out := epgCall(t, s, "admin", http.MethodDelete, fmt.Sprintf("/api/epg/sources/%d", keep), "")
	if code != http.StatusOK || out["programmes_kept"].(float64) != 2 || out["programmes_deleted"].(float64) != 0 {
		t.Fatalf("delete: %d %v", code, out)
	}
	stored := storedProgrammes(t, s.DB)
	var observations int
	s.DB.QueryRow(`SELECT count(*) FROM go_epg_observations`).Scan(&observations)
	if len(stored) != 2 || stored["Morning"].source.Valid || stored["Morning"].label != "Kept" || observations != 0 {
		t.Fatalf("kept programmes: %+v, %d observations", stored, observations)
	}
	code, out = epgCall(t, s, "viewer", http.MethodGet, "/api/epg/programmes?station_id=1&date=2026-12-10", "")
	if code != http.StatusOK || len(out["programmes"].([]any)) != 2 || out["programmes"].([]any)[0].(map[string]any)["source_label"] != "Kept" {
		t.Fatalf("listed after delete: %d %v", code, out)
	}
	s.DB.Exec(`DELETE FROM go_epg_programmes`)
	gone := createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"Gone","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"}}`)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/epg/sources/%d", gone)
	if code, out := epgCall(t, s, "admin", http.MethodDelete, path, `{"delete_programmes":true,"current_password":"wrong password"}`); code != http.StatusForbidden || out["detail"] != "Wrong current password" {
		t.Fatalf("wrong password: %d %v", code, out)
	}
	if n := len(storedProgrammes(t, s.DB)); n != 2 {
		t.Fatalf("a wrong password changed rows: %d", n)
	}
	code, out = epgCall(t, s, "admin", http.MethodDelete, path, `{"delete_programmes":true,"current_password":"`+adminPassword+`"}`)
	if code != http.StatusOK || out["programmes_deleted"].(float64) != 2 || len(storedProgrammes(t, s.DB)) != 0 {
		t.Fatalf("delete with programmes: %d %v", code, out)
	}
	declared := createSource(t, s, `{"station_id":1,"kind":"xmltv","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"}}`)
	s.DB.Exec(`UPDATE go_epg_sources SET declared=1 WHERE id=?`, declared)
	if code, _ := epgCall(t, s, "admin", http.MethodDelete, fmt.Sprintf("/api/epg/sources/%d", declared), ""); code != http.StatusConflict {
		t.Fatalf("declared delete: %d", code)
	}
}

// seedProgramme stores one announced programme and returns its ID.
func seedProgramme(t *testing.T, db *sql.DB, title string, start, end time.Time, observed bool) int64 {
	t.Helper()
	result, err := db.Exec(`INSERT INTO go_epg_programmes(station_id,source_id,source_kind,source_label,priority,external_id,title,
		start_epoch,end_epoch,start_time,end_time,observed,first_seen,updated_at) VALUES(1,NULL,'xmltv','Guide',100,?,?,?,?,?,?,?,'x','x')`,
		title+start.String(), title, epochSeconds(start), epochSeconds(end), start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), observed)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	return id
}

// seedSegments records 05:00–06:00 and 06:30–08:00 (a gap from 06:00).
func seedSegments(t *testing.T, db *sql.DB) {
	t.Helper()
	for i, span := range [][2]time.Duration{{5 * time.Hour, 6 * time.Hour}, {6*time.Hour + 30*time.Minute, 8 * time.Hour}} {
		if _, err := db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at,codec)
			VALUES(1,?,?,?,?,'completed','x','mp3')`, fmt.Sprintf("s%d.mp3", i), fmt.Sprintf("/nonexistent/s%d.mp3", i),
			epgDay.Add(span[0]).Format(time.RFC3339Nano), epgDay.Add(span[1]).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEPGTimelineResolveAndClip(t *testing.T) {
	s, _ := epgServer(t)
	seedSegments(t, s.DB)
	full := seedProgramme(t, s.DB, "Early", epgDay.Add(5*time.Hour), epgDay.Add(5*time.Hour+30*time.Minute), false)
	partial := seedProgramme(t, s.DB, "Across the gap", epgDay.Add(5*time.Hour+30*time.Minute), epgDay.Add(7*time.Hour), false)
	longID := seedProgramme(t, s.DB, "Long", epgDay.Add(-time.Hour), epgDay.Add(13*time.Hour), false)
	// A lower-priority guide entry that overlaps less than half stays in
	// the merged view.
	s.DB.Exec(`UPDATE go_epg_programmes SET priority=500 WHERE id=?`, longID)
	code, out := epgCall(t, s, "viewer", http.MethodGet, "/api/timeshift/timeline?station_id=1&date=2026-12-10", "")
	if code != http.StatusOK {
		t.Fatalf("timeline: %d %v", code, out)
	}
	programmes := out["programmes"].([]any)
	byTitle := map[string]map[string]any{}
	for _, p := range programmes {
		byTitle[p.(map[string]any)["title"].(string)] = p.(map[string]any)
	}
	if len(programmes) != 3 || byTitle["Early"]["recorded_seconds"].(float64) != 1800 ||
		byTitle["Across the gap"]["recorded_seconds"].(float64) != 3600 || out["programmes_truncated"] != false {
		t.Fatalf("timeline programmes: %v", programmes)
	}
	if byTitle["Across the gap"]["first_audio_time"] != epgDay.Add(5*time.Hour+30*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("first audio: %v", byTitle["Across the gap"])
	}
	// Without a window the response shape is unchanged.
	if _, plain := epgCall(t, s, "viewer", http.MethodGet, "/api/timeshift/timeline?station_id=1", ""); plain["programmes"] != nil {
		t.Fatal("programmes outside window mode")
	}
	code, out = epgCall(t, s, "viewer", http.MethodGet, "/api/timeshift/resolve?station_id=1&target_time="+epgDay.Add(5*time.Hour+10*time.Minute).Format(time.RFC3339), "")
	if code != http.StatusOK || out["programme"].(map[string]any)["title"] != "Early" {
		t.Fatalf("resolve: %d %v", code, out)
	}
	code, out = epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", full), `{"format":"opus","pad_before":0,"pad_after":30}`)
	if code != http.StatusAccepted || out["title"] != "Early – 2026-12-10 05:00 UTC" {
		t.Fatalf("clip: %d %v", code, out)
	}
	var title, format, start, end string
	if err := s.DB.QueryRow(`SELECT title,format,start_time,end_time FROM export_jobs WHERE id=?`, out["id"]).Scan(&title, &format, &start, &end); err != nil {
		t.Fatal(err)
	}
	// Padding extends the clip; the recording starts at 05:00, so only the
	// end is padded here.
	if title != "Early – 2026-12-10 05:00 UTC" || format != "opus" || start != epgDay.Add(5*time.Hour).Format(time.RFC3339Nano) ||
		end != epgDay.Add(5*time.Hour+30*time.Minute+30*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("job: %q %q %q %q", title, format, start, end)
	}
	code, out = epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", partial), `{}`)
	if code != http.StatusBadRequest || out["detail"] != msgProgrammeIncomplete || out["first_audio_time"] != epgDay.Add(5*time.Hour+30*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("incomplete: %d %v", code, out)
	}
	if out["first_part_end"] != epgDay.Add(6*time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("end of the first recorded part: %v", out)
	}
	var long int64
	s.DB.QueryRow(`SELECT id FROM go_epg_programmes WHERE title='Long'`).Scan(&long)
	if code, out := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", long), `{}`); code != http.StatusBadRequest || out["detail"] != msgProgrammeTooLong {
		t.Fatalf("too long: %d %v", code, out)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/epg/programmes/999/clip", `{}`); code != http.StatusNotFound {
		t.Fatalf("missing programme: %d", code)
	}
	if code, _ := epgCall(t, s, "viewer", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", full), `{}`); code != http.StatusForbidden {
		t.Fatalf("viewer clip: %d", code)
	}
	for i := 0; i < 100; i++ {
		s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES(?,1,'a','b','pending','x')`, fmt.Sprintf("go-full-%d", i))
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", full), `{}`); code != http.StatusServiceUnavailable {
		t.Fatalf("full queue: %d", code)
	}
}

func TestEPGDailyNotesAndDescription(t *testing.T) {
	d := goldenDay()
	day := d.start
	d.programmes = []dayProgramme{
		{start: day.Add(-time.Hour), end: day.Add(2 * time.Second), title: "Night <show>", source: "announced: Guide"},
		{start: day.Add(7 * time.Second), end: day.Add(9 * time.Second), title: "In the gap", source: "observed: stream titles", observed: true, estimated: true},
		{start: day.Add(11 * time.Second), end: day.Add(13 * time.Second), title: "Second", source: "announced: Guide"},
	}
	notes := d.notes()
	section := notes[strings.Index(notes, "PROGRAMMES"):strings.Index(notes, "TRACKS")]
	for _, want := range []string{"PROGRAMMES (UTC start – end, position in the file, title, source)", "2026-02-28 23:00:00 – 00:00:02  00:00:00",
		"00:00:07 – ~00:00:09  not recorded    In the gap  [observed: stream titles]", "00:00:11 – 00:00:13  00:00:07"} {
		if !strings.Contains(section, want) {
			t.Errorf("notes lack %q:\n%s", want, section)
		}
	}
	description := d.description()
	if p, tr := strings.Index(description, "Programmes (UTC"), strings.Index(description, "Tracks (UTC"); p < 0 || tr < p ||
		!strings.Contains(description, "Night &lt;show&gt;") {
		t.Fatalf("description order: %s", description)
	}
	for i := 0; i < 5000; i++ {
		d.tracks = append(d.tracks, dayTrack{at: day.Add(time.Duration(i) * time.Second), title: strings.Repeat("t", 40)})
	}
	if len(d.description()) > descriptionLimit || !strings.Contains(d.description(), "In the gap") {
		t.Fatalf("description with 5000 tracks: %d bytes", len(d.description()))
	}
	// Without programmes nothing changes (the golden test covers the bytes).
	if plain := goldenDay(); strings.Contains(plain.notes(), "PROGRAMMES") || strings.Contains(plain.description(), "Programmes") {
		t.Fatal("an empty programme section was written")
	}
}

func TestEPGTelegramCommands(t *testing.T) {
	s, _ := epgServer(t)
	seedSegments(t, s.DB)
	var ids []int64
	for i := 0; i < 17; i++ {
		start := epgDay.Add(5*time.Hour + time.Duration(i)*5*time.Minute)
		ids = append(ids, seedProgramme(t, s.DB, fmt.Sprintf("Show %02d", i), start, start.Add(5*time.Minute), i == 1))
	}
	clock := func() time.Time { return epgDay.Add(5*time.Hour + 2*time.Minute) }
	run := func(lang, command, argument string) string {
		h := &TelegramCommands{Language: lang, Exports: s.Exports, Now: clock, Recorders: &fakeRecorder{}}
		return handleReply(t, s.DB, h, as(admin, command, argument), nil).Text
	}
	page1 := run("en", "programmes", "1:2026-12-10")
	if !strings.HasPrefix(page1, "Radio - programmes on 2026-12-10 (UTC, page 1)") || strings.Count(page1, "\n") != 15 ||
		!strings.Contains(page1, fmt.Sprintf("#%d 05:00–05:05 Show 00 (recorded 100%%)", ids[0])) || !strings.Contains(page1, "~#") {
		t.Fatalf("page 1:\n%s", page1)
	}
	if page2 := run("hu", "programmes", "1:2026-12-10:2"); !strings.HasPrefix(page2, "Radio - adások, 2026-12-10 (UTC, 2. oldal)") ||
		strings.Count(page2, "\n") != 2 || !strings.Contains(page2, "rögzítve: ") {
		t.Fatalf("page 2:\n%s", page2)
	}
	if empty := run("hu", "programmes", "1:2026-12-11"); !strings.HasSuffix(empty, "Nincs megjeleníthető adat.") {
		t.Fatalf("empty: %q", empty)
	}
	if now := run("en", "now", "1"); !strings.Contains(now, "Programme: Show 00 (05:00–05:05 UTC)") {
		t.Fatalf("now: %q", now)
	}
	reply := run("en", "programme_clip", fmt.Sprint(ids[2]))
	var jobs int
	s.DB.QueryRow(`SELECT count(*) FROM export_jobs WHERE title='Show 02 – 2026-12-10 05:10 UTC' AND format='mp3'`).Scan(&jobs)
	if !strings.HasPrefix(reply, "The clip of Show 02 – 2026-12-10 05:10 UTC has been queued: go-") || jobs != 1 {
		t.Fatalf("programme clip: %q, %d jobs", reply, jobs)
	}
	if reply := run("en", "programme_clip", "9999"); reply != "Programme not found." {
		t.Fatalf("missing: %q", reply)
	}
	// 06:00–06:05 lies in the recording gap.
	if reply := run("en", "programme_clip", fmt.Sprint(ids[12])); reply != "The programme is not completely recorded." {
		t.Fatalf("gap: %q", reply)
	}
}

func TestEPGDeclaredSources(t *testing.T) {
	spec := `[{"slug":"radio","name":"Radio","url":"https://radio.example/live","epg":[
		{"kind":"xmltv","label":"Guide","url":"https://guide.example/guide.xml.gz","config":{"channel":"radiox.hu"},"refresh":"12h"},
		{"kind":"stream","config":{"rules":[{"pattern":"^News"}]}}]}]`
	specs, err := ParseStationSpecs(spec)
	if err != nil || len(specs[0].EPG) != 2 {
		t.Fatalf("parse: %v %+v", err, specs)
	}
	for _, bad := range []string{
		`[{"slug":"radio","name":"Radio","url":"https://radio.example/live","epg":[{"kind":"xmltv","config":{"file":"../x.xml"}}]}]`,
		`[{"slug":"radio","name":"Radio","url":"https://radio.example/live","epg":[{"kind":"rss","url":"https://x.example/"}]}]`,
		`[{"slug":"radio","name":"Radio","url":"https://radio.example/live","epg":[{"kind":"ics","url":"https://x.example/","refresh":"5m"}]}]`,
	} {
		if _, err := ParseStationSpecs(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := SyncStations(ctx, db, specs, epgDay); err != nil {
			t.Fatal(err)
		}
	}
	var count, declared, refresh int
	db.QueryRow(`SELECT count(*),sum(declared),max(refresh_seconds) FROM go_epg_sources`).Scan(&count, &declared, &refresh)
	if count != 2 || declared != 2 || refresh != 12*3600 {
		t.Fatalf("declared sources: %d %d %d", count, declared, refresh)
	}
	var guide int64
	db.QueryRow(`SELECT id FROM go_epg_sources WHERE kind='xmltv'`).Scan(&guide)
	db.Exec(`INSERT INTO go_epg_programmes(station_id,source_id,source_kind,external_id,title,start_epoch,end_epoch,start_time,end_time,first_seen,updated_at)
		SELECT station_id,id,kind,'s:1','Kept',1,2,'a','b','x','x' FROM go_epg_sources WHERE id=?`, guide)
	specs[0].EPG = specs[0].EPG[1:]
	if err := SyncStations(ctx, db, specs, epgDay); err != nil {
		t.Fatal(err)
	}
	var enabled, programmes int
	db.QueryRow(`SELECT enabled FROM go_epg_sources WHERE id=?`, guide).Scan(&enabled)
	db.QueryRow(`SELECT count(*) FROM go_epg_programmes WHERE source_id=?`, guide).Scan(&programmes)
	if enabled != 0 || programmes != 1 {
		t.Fatalf("removed declared source: enabled=%d programmes=%d", enabled, programmes)
	}
}

func TestEPGMigrationKeepsData(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	// Make it a pre-EPG database with data.
	for _, statement := range []string{`DROP TABLE go_epg_observations`, `DROP TABLE go_epg_programmes`, `DROP TABLE go_epg_sources`,
		`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Radio','radio','https://radio.example/','x')`,
		`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,created_at) VALUES(1,'a','/a','s','e','x')`,
		`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Song','t',1,'x')`,
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at) VALUES(1,1,0,'auto','2026-01-01','x')`} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	db.Close()
	dump := func(db *sql.DB) string {
		var b strings.Builder
		for _, q := range []string{`SELECT id||name||slug FROM stations`, `SELECT id||filename||start_time FROM segments`,
			`SELECT id||raw_text||timestamp_epoch FROM metadata_logs`, `SELECT station_id||format||first_day FROM go_daily_archive_rules`} {
			var row string
			if err := db.QueryRow(q).Scan(&row); err != nil {
				t.Fatal(q, err)
			}
			b.WriteString(row + "\n")
		}
		return b.String()
	}
	for i := 0; i < 2; i++ {
		db, err = OpenDatabase(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := dump(db); got != "1Radioradio\n1as\n1Song1.0\n1auto2026-01-01\n" {
			t.Fatalf("data changed: %q", got)
		}
		for _, table := range []string{"go_epg_sources", "go_epg_programmes", "go_epg_observations"} {
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
				t.Fatalf("%s: %v", table, err)
			}
		}
		db.Close()
	}
}

func TestEPGFetchUsesConfiguredUserAgent(t *testing.T) {
	s, _ := epgServer(t)
	g := newGuideServer(t)
	g.set("/page.html", `<script type="application/ld+json">{"@type":"BroadcastEvent","name":"Show","startDate":"2026-12-10T07:00:00Z","endDate":"2026-12-10T08:00:00Z"}</script>`, "")
	s.EPG.Fetcher.UserAgent = "Scraper/2.0 (+https://example.org)"
	createSource(t, s, `{"station_id":1,"kind":"jsonld","url":"`+g.URL+`/page.html"}`)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if g.agents["/page.html"] != "Scraper/2.0 (+https://example.org)" || len(storedProgrammes(t, s.DB)) != 1 {
		t.Fatalf("agent %q", g.agents["/page.html"])
	}
}

// A source whose content stays the same (a recurring calendar, a daily
// schedule page, a weekly guide) must keep filling the guide as days pass.
func TestEPGUnchangedSourceKeepsFillingTheGuide(t *testing.T) {
	var week []string
	for day := 0; day < 8; day++ {
		start := time.Duration(day)*24*time.Hour + 18*time.Hour
		week = append(week, xmltvProgramme("Weekly guide show", start, start+time.Hour))
	}
	bodies := map[string]string{
		"/cal.ics": "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\r\nDTSTART:20261201T180000Z\r\nDTEND:20261201T190000Z\r\n" +
			"RRULE:FREQ=DAILY\r\nSUMMARY:Calendar show\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
		"/today":     `<li><time>18:00</time><h3>Page show</h3></li><li><time>19:00</time><h3>Music</h3></li>`,
		"/guide.xml": guideXML(week...),
	}
	for name, tag := range map[string]string{"same body": "", "not modified": `"v1"`} {
		t.Run(name, func(t *testing.T) {
			s, now := epgServer(t)
			g := newGuideServer(t)
			for path, body := range bodies {
				g.set(path, body, tag)
			}
			createSource(t, s, `{"station_id":1,"kind":"ics","url":"`+g.URL+`/cal.ics"}`)
			createSource(t, s, `{"station_id":1,"kind":"html","url":"`+g.URL+`/today","config":{"item":"<li>(.*?)</li>","start":"<time>(.*?)</time>","title":"<h3>(.*?)</h3>"}}`)
			createSource(t, s, `{"station_id":1,"kind":"xmltv","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"}}`)
			for day := 0; day < 6; day++ {
				if day > 0 {
					*now = now.Add(24 * time.Hour)
				}
				if err := s.refreshDue(context.Background(), 4); err != nil {
					t.Fatal(err)
				}
				tonight := epochSeconds(utcMidnight(*now).Add(18 * time.Hour))
				for _, title := range []string{"Calendar show", "Page show", "Weekly guide show"} {
					if n := count(t, s, `SELECT count(*) FROM go_epg_programmes WHERE title=? AND start_epoch=?`, title, tonight); n != 1 {
						t.Errorf("%s: %q is missing from tonight's guide", now.Format("2006-01-02"), title)
					}
				}
			}
			// More days ahead apply to the unchanged source as well.
			s.EPG.DaysAhead = 4
			s.DB.Exec(`UPDATE go_epg_sources SET next_due=''`)
			if err := s.refreshDue(context.Background(), 4); err != nil {
				t.Fatal(err)
			}
			if n := count(t, s, `SELECT count(*) FROM go_epg_programmes WHERE title='Calendar show' AND start_epoch=?`,
				epochSeconds(utcMidnight(*now).AddDate(0, 0, 4).Add(18*time.Hour))); n != 1 {
				t.Error("the new last day ahead is not filled")
			}
			if n := count(t, s, `SELECT count(*) FROM go_epg_sources WHERE last_error<>'' OR failures<>0`); n != 0 {
				t.Errorf("%d sources report an error", n)
			}
		})
	}
}

// The first refresh after midnight reads an undated "today" page again, which
// is still yesterday's when the site changes it only in the morning. The next
// page then replaces those shows in the hours it lists, even the ones that
// have started. Started shows that were not read that way are kept.
func TestEPGLateTodayPageReplacesRepeatedDay(t *testing.T) {
	friday := epgDay.Add(24 * time.Hour)
	const (
		thursdayPage  = "00:00-06:00 Thu night,06:00-09:00 Thu breakfast,09:00-18:00 Thu music,18:00-23:00 Thu evening"
		fridayPage    = "00:00-05:00 Fri night,05:00-08:00 Fri early show,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-23:00 Fri party"
		correctedPage = "00:00-05:00 Fri night,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-22:00 Fri talk"
	)
	type step struct {
		hour int // of Friday
		page string
	}
	for _, c := range []struct {
		name, etag, prefix string
		daysAhead, summary bool
		steps              []step
		want               string
	}{
		{name: "changed in the morning", steps: []step{{-20, thursdayPage}, {-2, thursdayPage}, {4, thursdayPage}, {10, fridayPage}, {16, fridayPage}}, want: fridayPage},
		{name: "not modified until noon", etag: `"thursday"`, steps: []step{{-20, thursdayPage}, {1, thursdayPage}, {7, thursdayPage}, {13, fridayPage}}, want: fridayPage},
		{name: "corrected in the afternoon", steps: []step{{-20, thursdayPage}, {4, thursdayPage}, {6, fridayPage}, {15, correctedPage}},
			want: "00:00-05:00 Fri night,05:00-08:00 Fri early show,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-22:00 Fri talk"},
		{name: "hours the new page does not list", steps: []step{{-20, thursdayPage}, {4, thursdayPage}, {10, "09:00-12:00 Fri brunch,12:00-20:00 Fri music"}},
			want: "00:00-06:00 Thu night,06:00-09:00 Thu breakfast,09:00-12:00 Fri brunch,12:00-20:00 Fri music"},
		{name: "changed by midnight", steps: []step{{-20, thursdayPage}, {1, fridayPage}, {9, fridayPage}, {15, correctedPage}},
			want: "00:00-05:00 Fri night,05:00-08:00 Fri early show,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-22:00 Fri talk"},
		{name: "read again for more days ahead", daysAhead: true, steps: []step{{-20, thursdayPage}, {1, fridayPage}, {9, fridayPage}, {15, correctedPage}},
			want: "00:00-05:00 Fri night,05:00-08:00 Fri early show,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-22:00 Fri talk"},
		{name: "dates on the page", prefix: "2026-12-11 ", steps: []step{{-20, fridayPage}, {4, fridayPage}, {15, correctedPage}},
			want: "00:00-05:00 Fri night,05:00-08:00 Fri early show,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-22:00 Fri talk"},
		{name: "summarized show", summary: true, steps: []step{{-20, thursdayPage}, {4, thursdayPage}, {10, fridayPage}},
			want: "00:00-05:00 Fri night,05:00-08:00 Fri early show,06:00-09:00 Thu breakfast,08:00-12:00 Fri brunch,12:00-20:00 Fri music,20:00-23:00 Fri party"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, now := epgServer(t)
			g := newGuideServer(t)
			layout := "15:04"
			if c.prefix != "" {
				layout = "2006-01-02 15:04"
			}
			createSource(t, s, `{"station_id":1,"kind":"html","url":"`+g.URL+`/today","config":{"item":"<li>(.*?)</li>","start":"<b>(.*?)</b>","end":"<i>(.*?)</i>","title":"<h3>(.*?)</h3>","time_layout":"`+layout+`"}}`)
			for i, step := range c.steps {
				*now = friday.Add(time.Duration(step.hour) * time.Hour)
				var page strings.Builder
				for _, show := range strings.Split(step.page, ",") {
					fmt.Fprintf(&page, "<li><b>%s%s</b><i>%s%s</i><h3>%s</h3></li>", c.prefix, show[:5], c.prefix, show[6:11], show[12:])
				}
				etag := ""
				if step.page == thursdayPage {
					etag = c.etag
				}
				g.set("/today", page.String(), etag)
				if c.daysAhead && i == 2 {
					s.EPG.DaysAhead = 4
				}
				s.DB.Exec(`UPDATE go_epg_sources SET next_due=''`)
				if err := s.refreshDue(context.Background(), 4); err != nil {
					t.Fatal(err)
				}
				if c.summary && step.hour == 4 {
					if _, err := s.DB.Exec(`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
						SELECT 'summary','programme:'||id,1,'en','p','m','1','x','x' FROM go_epg_programmes WHERE title='Thu breakfast' AND start_epoch>?`, epochSeconds(friday)); err != nil {
						t.Fatal(err)
					}
				}
			}
			stored := func(from time.Time) string {
				list, _, err := loadProgrammes(context.Background(), s.DB, 1, from, from.Add(24*time.Hour), false, 100)
				if err != nil {
					t.Fatal(err)
				}
				var shows []string
				for _, p := range list {
					shows = append(shows, p.Start.UTC().Format("15:04")+"-"+p.End.UTC().Format("15:04")+" "+p.Title)
				}
				return strings.Join(shows, ",")
			}
			if got := stored(friday); got != c.want {
				t.Errorf("today's shows:\n got %s\nwant %s", got, c.want)
			}
			if got := stored(epgDay); c.prefix == "" && got != thursdayPage {
				t.Errorf("yesterday's shows changed: %s", got)
			}
		})
	}
}

// An edit saved while the old configuration is still being fetched must win:
// the running refresh may neither store its programmes nor write back the
// validators that the edit cleared.
func TestEPGEditDuringRefreshIsApplied(t *testing.T) {
	s, now := epgServer(t)
	started, release := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	guide := `<?xml version="1.0"?><tv><channel id="a"/><channel id="b"/>` +
		`<programme start="20261210070000 +0000" stop="20261210080000 +0000" channel="a"><title>Channel A show</title></programme>` +
		`<programme start="20261210090000 +0000" stop="20261210100000 +0000" channel="b"><title>Channel B show</title></programme></tv>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			close(started)
			<-release
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		fmt.Fprint(w, guide)
	}))
	defer srv.Close()
	source := func(channel string) string {
		return `{"station_id":1,"kind":"xmltv","url":"` + srv.URL + `/guide.xml","config":{"channel":"` + channel + `"}}`
	}
	id := createSource(t, s, source("a"))
	done := make(chan error, 1)
	go func() { done <- s.refreshDue(context.Background(), 4) }()
	<-started
	*now = now.Add(5 * time.Second)
	code, out := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d", id), source("b"))
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK {
		t.Fatalf("update: %d %v", code, out)
	}
	// The next worker pass, then the Refresh button and another pass.
	*now = now.Add(time.Minute)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d/refresh", id), "{}"); code != http.StatusAccepted {
		t.Fatalf("refresh: %d", code)
	}
	*now = now.Add(time.Minute)
	if err := s.refreshDue(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	stored := storedProgrammes(t, s.DB)
	if _, ok := stored["Channel B show"]; !ok {
		t.Errorf("the saved channel's programmes are not stored after %d requests: %v", requests.Load(), stored)
	}
	if _, ok := stored["Channel A show"]; ok {
		t.Error("the replaced configuration's programmes were stored after the edit")
	}
}

// Schedule pages that declare a legacy charset, in the Content-Type header or
// in a <meta> element, keep their non-ASCII letters. One with an unknown
// charset still gives its programmes, with a warning in the source test; when
// nothing readable is left the error names the charset.
func TestEPGWebPageCharsets(t *testing.T) {
	s, _ := epgServer(t)
	pages := map[string]struct{ contentType, body, title, lastError string }{
		"/header-8859-2": {"text/html; charset=ISO-8859-2", "<li>12:00 <b>D\xe9li h\xedrek \xf5</b></li>", "Déli hírek ő", ""},
		"/meta-1251": {"text/html", `<html><head><meta charset="windows-1251"></head><li>12:00 <b>` + "\xcd\xee\xe2\xee\xf1\xf2\xe8" + `</b></li>`,
			"Новости", ""},
		"/utf-8":           {"text/html; charset=utf-8", "<li>12:00 <b>Déli hírek</b></li>", "Déli hírek", ""},
		"/unknown":         {"text/html; charset=iso-8859-15", "<li>12:00 <b>Caf\xe9 jazz</b></li>", "Caf jazz", ""},
		"/unknown-nothing": {"text/html; charset=iso-8859-7", "<li>12:00 <b>\xcd\xdd\xe1</b></li>", "", "unsupported page encoding iso-8859-7; letters outside ASCII are lost"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", pages[r.URL.Path].contentType)
		fmt.Fprint(w, pages[r.URL.Path].body)
	}))
	defer srv.Close()
	ids := map[string]int64{}
	for path := range pages {
		ids[path] = createSource(t, s, `{"station_id":1,"kind":"html","url":"`+srv.URL+path+
			`","config":{"item":"<li>(.*?)</li>","start":"^(\\d\\d:\\d\\d)","title":"<b>(.*?)</b>"}}`)
	}
	jsonld := createSource(t, s, `{"station_id":1,"kind":"jsonld","url":"`+srv.URL+`/events"}`)
	pages["/events"] = struct{ contentType, body, title, lastError string }{"text/html; charset=windows-1250", `<script type="application/ld+json">` +
		`{"@type":"BroadcastEvent","name":"Esti m` + "\xfb" + `sor","startDate":"2026-12-10T18:00:00Z","endDate":"2026-12-10T19:00:00Z"}</script>`, "Esti műsor", ""}
	ids["/events"] = jsonld
	if err := s.refreshDue(context.Background(), len(pages)); err != nil {
		t.Fatal(err)
	}
	for path, id := range ids {
		var title string
		s.DB.QueryRow(`SELECT title FROM go_epg_programmes WHERE source_id=?`, id).Scan(&title)
		if _, lastError, _, _ := sourceState(t, s.DB, id); title != pages[path].title || lastError != pages[path].lastError {
			t.Errorf("%s: stored title %q, error %q; want %q, %q", path, title, lastError, pages[path].title, pages[path].lastError)
		}
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/sources/%d/test", ids["/unknown"]), "{}")
	if warnings, _ := out["warnings"].([]any); code != http.StatusOK || len(warnings) != 1 || !strings.Contains(fmt.Sprint(warnings[0]), "iso-8859-15") {
		t.Errorf("test of an unknown charset: %d %v", code, out)
	}
}

// The first part of a partly recorded programme ends at the first gap, at
// the programme's end, or after as many segments as a clip may have.
func TestFirstRecordedPartCanBeClipped(t *testing.T) {
	minutes := func(count int) []archive.Segment {
		var list []archive.Segment
		for i := range count {
			start := epgDay.Add(time.Duration(i)*time.Minute + 904532724)
			list = append(list, archive.Segment{ID: int64(i + 1), Start: start, End: start.Add(time.Minute)})
		}
		return list
	}
	gap := append(minutes(3), archive.Segment{ID: 9, Start: epgDay.Add(time.Hour), End: epgDay.Add(2 * time.Hour)})
	first := gap[0].Start
	for name, c := range map[string]struct {
		segments  []archive.Segment
		end, want time.Time
	}{
		"gap":              {gap, epgDay.Add(3 * time.Hour), first.Add(3 * time.Minute)},
		"programme's end":  {minutes(3), first.Add(90 * time.Second), first.Add(90 * time.Second)},
		"too many of them": {minutes(300), epgDay.Add(12 * time.Hour), first.Add(256 * time.Minute)},
	} {
		got := firstRecordedPart(c.segments, first, c.end)
		if !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if spans, err := archive.Resolve(c.segments, first, got); err != nil || len(spans) > 256 {
			t.Errorf("%s: %d spans, %v", name, len(spans), err)
		}
	}
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/telegram"
)

func observerTestServer(t *testing.T) (*Server, *sql.DB) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Main','main','https://radio.example/live','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, t.TempDir(), t.TempDir(), false)
	s.sessions["admin"] = session{user: User{ID: 1, Identifier: "admin", Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 2, Identifier: "viewer", Role: "user"}, expires: time.Now().Add(time.Hour)}
	return s, db
}

func observerCall(s *Server, token, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	if method != http.MethodGet {
		req.Header.Set("Origin", "http://example.test")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestObserverAPI(t *testing.T) {
	s, db := observerTestServer(t)
	s.Observer = &ObserverControl{}
	ctx := context.Background()
	if w := observerCall(s, "", http.MethodGet, "/api/observer", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	add := `{"base_url":"http://radio.example:8000/status-json.xsl","label":"Example","interval_seconds":30,"enabled":true,"user_agent":""}`
	if w := observerCall(s, "viewer", http.MethodPost, "/api/observer/servers", add); w.Code != http.StatusForbidden {
		t.Fatalf("viewer may add: %d", w.Code)
	}
	for _, bad := range []string{
		`{"base_url":"http://radio.example/admin/","interval_seconds":30,"enabled":true}`,
		`{"base_url":"http://user:pw@radio.example/","interval_seconds":30,"enabled":true}`,
		`{"base_url":"http://radio.example/","interval_seconds":5,"enabled":true}`,
		`{"base_url":"http://radio.example/","interval_seconds":30,"enabled":true,"user_agent":"badé"}`,
	} {
		if w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers", bad); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", bad, w.Code, w.Body)
		}
	}
	w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers", add)
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"base_url":"http://radio.example:8000/"`) {
		t.Fatalf("add: %d %s", w.Code, w.Body)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers", add); w.Code != http.StatusConflict {
		t.Fatalf("duplicate: %d", w.Code)
	}
	if _, err := observer.RecordResult(ctx, db, 1, observer.Result{Kind: observer.KindIcecastJSON, Mounts: []observer.Mount{
		{Mount: "/hi", ListenURL: "http://radio.example:8000/hi", Name: "Example", Bitrate: 128, Listeners: 4, Title: "A - B", Codec: "mp3"},
		{Mount: "/lo", ListenURL: "http://radio.example:8000/lo", Name: "Example", Bitrate: 64, Listeners: 1, Title: "A - B", Codec: "mp3"},
	}}, s.clock()); err != nil {
		t.Fatal(err)
	}
	w = observerCall(s, "viewer", http.MethodGet, "/api/observer", "")
	var overview struct {
		CanEdit bool                  `json:"can_edit"`
		Servers []observer.ServerInfo `json:"servers"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &overview) != nil || overview.CanEdit || len(overview.Servers) != 1 ||
		overview.Servers[0].Listeners != 5 {
		t.Fatalf("overview: %d %s", w.Code, w.Body)
	}
	w = observerCall(s, "viewer", http.MethodGet, "/api/observer/servers/1/mounts", "")
	var mounts struct {
		Mounts []mountView       `json:"mounts"`
		Groups []json.RawMessage `json:"groups"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &mounts) != nil || len(mounts.Mounts) != 2 || len(mounts.Groups) != 1 ||
		len(mounts.Mounts[0].Spark) != 1 {
		t.Fatalf("mounts: %d %s", w.Code, w.Body)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/link", `{"station_id":1,"title_source":"stream"}`); w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/link", `{"station_id":99}`); w.Code != http.StatusNotFound {
		t.Fatalf("link to unknown station: %d", w.Code)
	}
	w = observerCall(s, "viewer", http.MethodGet, "/api/observer/mounts/1", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"station_name":"Main"`) || !strings.Contains(w.Body.String(), `"title":"A - B"`) {
		t.Fatalf("mount: %d %s", w.Code, w.Body)
	}
	w = observerCall(s, "viewer", http.MethodGet, "/api/observer/mounts/1/export?what=samples&format=csv", "")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "time_utc,listeners,average,resolution\n") || !strings.Contains(w.Body.String(), ",4,4.00,poll") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv: %d %s", w.Code, w.Body)
	}
	w = observerCall(s, "viewer", http.MethodGet, "/api/observer/mounts/1/export?what=titles&format=json", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"titles":[{"at":`) {
		t.Fatalf("json: %d %s", w.Code, w.Body)
	}
	if w := observerCall(s, "viewer", http.MethodGet, "/api/observer/mounts/1/export?what=all&format=xml", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad export: %d", w.Code)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/collect-titles", `{"name":"T","slug":"t"}`); w.Code != http.StatusNotImplemented {
		t.Fatalf("title-only without metadata-only stations: %d", w.Code)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers/1/poll", `{}`); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("poll with polling off: %d", w.Code)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/unlink", `{"station_id":1}`); w.Code != http.StatusOK {
		t.Fatalf("unlink: %d", w.Code)
	}
	if w := observerCall(s, "viewer", http.MethodDelete, "/api/observer/servers/1", ""); w.Code != http.StatusForbidden {
		t.Fatalf("viewer may delete: %d", w.Code)
	}
	if w := observerCall(s, "admin", http.MethodDelete, "/api/observer/servers/1", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := observerCall(s, "admin", http.MethodGet, "/api/observer/servers/1/mounts", ""); w.Code != http.StatusNotFound {
		t.Fatalf("deleted server: %d", w.Code)
	}
	var stations int
	if err := db.QueryRow(`SELECT count(*) FROM stations`).Scan(&stations); err != nil || stations != 1 {
		t.Fatalf("stations: %d %v", stations, err)
	}
}

func TestObserverCollectTitlesOnlyHook(t *testing.T) {
	s, db := observerTestServer(t)
	ctx := context.Background()
	id, err := observer.CreateServer(ctx, db, mustSettings(t, "http://radio.example/"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, id, observer.Result{Mounts: []observer.Mount{{Mount: "/m", ListenURL: "http://radio.example/m"}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Observer = &ObserverControl{CreateTitleOnlyStation: func(ctx context.Context, tx *sql.Tx, m observer.StoredMount, name, slug string) (int64, error) {
		result, err := tx.ExecContext(ctx, `INSERT INTO stations(name,slug,stream_url,auto_start,created_at) VALUES(?,?,?,0,'2026-01-01')`, name, slug, m.ListenURL)
		if err != nil {
			return 0, err
		}
		return result.LastInsertId()
	}}
	w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/collect-titles", `{"name":"Titles","slug":"titles"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	source, mount, err := observer.StationTitleSource(ctx, db, 2)
	if err != nil || source != "status" || mount != 1 {
		t.Fatalf("%q %d %v", source, mount, err)
	}
}

func mustSettings(t *testing.T, base string) observer.ServerSettings {
	t.Helper()
	s := observer.ServerSettings{BaseURL: base, Enabled: true}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestObserverTitleSinkWritesTrackHistory(t *testing.T) {
	_, db := observerTestServer(t)
	ctx := context.Background()
	var missing []bool
	sink := &ObserverTitleSink{DB: db, Control: &ObserverControl{StatusTitleMissing: func(id int64, m bool) {
		if id != 1 {
			t.Errorf("station %d", id)
		}
		missing = append(missing, m)
	}}}
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	for i, e := range []observer.TitleEvent{
		{StationID: 1, Title: "Artist - Song", At: at},
		{StationID: 1, Title: "Artist - Song", At: at.Add(30 * time.Second)},
		{StationID: 1, Missing: true, At: at.Add(60 * time.Second)},
		{StationID: 1, Missing: true, At: at.Add(90 * time.Second)},
		{StationID: 1, Title: "Next - One", At: at.Add(120 * time.Second)},
	} {
		if err := sink.ObservedTitle(ctx, e); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	rows, err := db.Query(`SELECT artist,title,raw_text FROM metadata_logs WHERE station_id=1 ORDER BY timestamp_epoch`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var artist, title, raw string
		if err := rows.Scan(&artist, &title, &raw); err != nil {
			t.Fatal(err)
		}
		got = append(got, artist+"|"+title+"|"+raw)
	}
	if strings.Join(got, ";") != "Artist|Song|Artist - Song;Next|One|Next - One" {
		t.Fatalf("%q", got)
	}
	// "Missing" is signalled on every poll (the recorder ignores repeats, and
	// one started later needs it), "back" once.
	if len(missing) != 3 || !missing[0] || !missing[1] || missing[2] {
		t.Fatalf("fallback signals: %v", missing)
	}
}

func TestObserverDiscoverGroupsMounts(t *testing.T) {
	s, _ := observerTestServer(t)
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status-json.xsl" {
			http.NotFound(w, r)
			return
		}
		if r.UserAgent() != "oasa-observer/1.0" {
			t.Errorf("User-Agent %q", r.UserAgent())
		}
		_, _ = w.Write([]byte(`{"icestats":{"source":[{"listenurl":"http://x/rock128","server_name":"Rock 128","bitrate":128},
			{"listenurl":"http://x/rock64","server_name":"Rock 64","bitrate":64},{"listenurl":"http://x/jazz","server_name":"Jazz","bitrate":128}]}}`))
	}))
	defer status.Close()
	s.Observer = &ObserverControl{Getter: streamfind.NewFetcher(true)}
	w := observerCall(s, "admin", http.MethodPost, "/api/observer/discover", `{"url":"`+status.URL+`/deep/path/rock128"}`)
	var result struct {
		BaseURL string           `json:"base_url"`
		Groups  []observer.Group `json:"groups"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.BaseURL != status.URL+"/" || len(result.Groups) != 2 ||
		result.Groups[1].Channel != "Rock" || len(result.Groups[1].Variants) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	s.Observer.Getter = streamfind.NewFetcher(false)
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/discover", `{"url":"`+status.URL+`/x"}`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "private network") {
		t.Fatalf("private address: %d %s", w.Code, w.Body)
	}
}

func TestTelegramObserverCommands(t *testing.T) {
	_, db := observerTestServer(t)
	ctx := context.Background()
	h := &TelegramCommands{}
	run := func(command, argument string) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: command, Argument: argument})
		if err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := run("observe", "http://radio.example:8000/admin/"); !strings.Contains(reply, "not an /admin/ page") {
		t.Fatalf("%q", reply)
	}
	if reply := run("observe", "http://radio.example:8000/status.xsl"); !strings.Contains(reply, "http://radio.example:8000/ as server 1") {
		t.Fatalf("%q", reply)
	}
	if reply := run("observe", "http://radio.example:8000/"); !strings.Contains(reply, "already observed") {
		t.Fatalf("%q", reply)
	}
	mounts := make([]observer.Mount, 12)
	for i := range mounts {
		mounts[i] = observer.Mount{Mount: "/m" + string(rune('a'+i)), Name: "Mount " + string(rune('A'+i)), Title: "Title " + string(rune('A'+i)), Listeners: i}
	}
	if _, err := observer.RecordResult(ctx, db, 1, observer.Result{Kind: observer.KindIcecastJSON, Mounts: mounts}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if reply := run("servers", ""); !strings.Contains(reply, "1: http://radio.example:8000/ (icecast-json) – OK; 12 of 12 mounts online, 66 listeners") {
		t.Fatalf("%q", reply)
	}
	first := run("server", "1")
	if !strings.Contains(first, "Mount A – Title A (0 listeners)") || !strings.Contains(first, "Mount J") || strings.Contains(first, "Mount K") {
		t.Fatalf("first page: %q", first)
	}
	second := run("server", "1:2")
	if !strings.Contains(second, "Mount L – Title L (11 listeners)") || strings.Contains(second, "Mount A") || !strings.Contains(second, "(page 2)") {
		t.Fatalf("second page: %q", second)
	}
	if reply := run("mount", "2"); !strings.Contains(reply, "Now: Title B") || !strings.Contains(reply, "Listeners: 1 (peak 0)") {
		t.Fatalf("%q", reply)
	}
	if reply := run("mount", "999"); reply != "Observed mount not found." {
		t.Fatalf("%q", reply)
	}
	h.Language = "hu"
	if reply := run("server", "9"); reply != "A figyelt szerver nem található." {
		t.Fatalf("%q", reply)
	}
	h.Language = ""
	if reply := run("unobserve", "1"); reply != "Server 1 is no longer observed." {
		t.Fatalf("%q", reply)
	}
	if help := run("help", ""); !strings.Contains(help, "/servers") || !strings.Contains(help, "/observe URL") {
		t.Fatalf("help: %q", help)
	}
}

func TestObserverLinkStoresCurrentTitle(t *testing.T) {
	s, db := observerTestServer(t)
	ctx := context.Background()
	id, err := observer.CreateServer(ctx, db, mustSettings(t, "http://radio.example/"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, id, observer.Result{Mounts: []observer.Mount{{Mount: "/m", Title: "Now - Playing"}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Observer = &ObserverControl{Service: &observer.Service{DB: db, Sink: &ObserverTitleSink{DB: db}}}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/link", `{"station_id":1}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var raw string
	if err := db.QueryRow(`SELECT raw_text FROM metadata_logs WHERE station_id=1`).Scan(&raw); err != nil || raw != "Now - Playing" {
		t.Fatalf("%q %v", raw, err)
	}
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers/1/poll", `{}`); w.Code != http.StatusAccepted {
		t.Fatalf("poll now: %d", w.Code)
	}
}

func TestObserverSparklinesAggregatedAndCached(t *testing.T) {
	s, db := observerTestServer(t)
	s.Observer = &ObserverControl{}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	ctx := context.Background()
	settings := observer.ServerSettings{BaseURL: "http://radio.example/", Enabled: true}
	if err := settings.Normalize(); err != nil {
		t.Fatal(err)
	}
	id, err := observer.CreateServer(ctx, db, settings, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, id, observer.Result{Mounts: []observer.Mount{{Mount: "/a"}, {Mount: "/b"}}}, now.Add(-49*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := observer.SetLink(ctx, db, 1, 2, "stream", now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM go_observed_samples`); err != nil {
		t.Fatal(err)
	}
	insert := func(mount int64, at time.Time, listeners int) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO go_observed_samples(mount_id,at,listeners,listeners_avg,hourly) VALUES(?,?,?,?,0)`,
			mount, at.Unix(), listeners, listeners); err != nil {
			t.Fatal(err)
		}
	}
	insert(1, now.Add(-49*time.Hour), 500) // before the 48 hours: not shown
	insert(1, now.Add(-10*time.Hour), 5)
	insert(1, now.Add(-45*time.Minute), 3)
	insert(1, now.Add(-40*time.Minute), 9)
	insert(2, now.Add(-time.Minute), 7)
	read := func() map[int64]mountView {
		t.Helper()
		w := observerCall(s, "viewer", http.MethodGet, "/api/observer/servers/1/mounts", "")
		var body struct {
			Mounts []mountView `json:"mounts"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		views := map[int64]mountView{}
		for _, v := range body.Mounts {
			views[v.ID] = v
		}
		return views
	}
	views := read()
	a, b := views[1].Spark, views[2].Spark
	if len(a) != 2 || a[0][1] != 5 || a[1][1] != 9 || len(b) != 1 || b[0][1] != 7 {
		t.Fatalf("sparks: %v %v", a, b)
	}
	from := now.Add(-observer.RawSampleAge).Unix()
	if (a[1][0]-from)%1800 != 0 {
		t.Fatalf("bucket start: %v", a)
	}
	if len(views[2].Links) != 1 || views[2].Links[0].StationName != "Main" || len(views[1].Links) != 0 {
		t.Fatalf("links: %+v %+v", views[1].Links, views[2].Links)
	}
	// Within a minute the sparklines are reused; later they are read again.
	insert(2, now.Add(-30*time.Second), 70)
	if b := read()[2].Spark; b[len(b)-1][1] != 7 {
		t.Fatalf("not cached: %v", b)
	}
	now = now.Add(2 * time.Minute)
	if b := read()[2].Spark; b[len(b)-1][1] != 70 {
		t.Fatalf("stale cache: %v", b)
	}
	// One mount's page aggregates that mount only.
	w := observerCall(s, "viewer", http.MethodGet, "/api/observer/mounts/1", "")
	var one struct {
		Mount mountView `json:"mount"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &one) != nil || len(one.Mount.Spark) != 2 || one.Mount.Spark[1][1] != 9 {
		t.Fatalf("mount: %d %s", w.Code, w.Body)
	}
}

// "Collect titles only" works for every mount, also when the identifier that
// the page derives from the name is taken: names without Latin letters all
// give "observed-titles", and bitrate variants share one name. The same
// mount does not get a second station.
func TestCollectTitlesOnlyForMountsWithTheSameDerivedIdentifier(t *testing.T) {
	s, db := observerTestServer(t)
	ctx := context.Background()
	s.Observer = &ObserverControl{CreateTitleOnlyStation: CreateTitleOnlyStation}
	id, err := observer.CreateServer(ctx, db, mustSettings(t, "http://radio.example/"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("a", 101)
	mounts := []struct{ name, slug, want string }{{"Радио Рекорд", "observed-titles", "observed-titles"}, {"Европа Плюс", "observed-titles", "observed-titles-2"},
		{"Test FM", "test-fm-titles", "test-fm-titles"}, {"Test FM", "test-fm-titles", "test-fm-titles-2"}, {"Test FM", "test-fm-titles", "test-fm-titles-3"},
		{"Long", long, long}, {"Long", long, long[:99] + "-2"}}
	var result observer.Result
	for i, m := range mounts {
		path := fmt.Sprintf("/%d", i+1)
		result.Mounts = append(result.Mounts, observer.Mount{Mount: path, ListenURL: "http://radio.example" + path, Name: m.name})
	}
	if _, err := observer.RecordResult(ctx, db, id, result, time.Now()); err != nil {
		t.Fatal(err)
	}
	collect := func(name, slug string, listen string) *httptest.ResponseRecorder {
		var mount int64
		if err := db.QueryRow(`SELECT id FROM go_observed_mounts WHERE listen_url=?`, listen).Scan(&mount); err != nil {
			t.Fatal(err)
		}
		return observerCall(s, "admin", http.MethodPost, fmt.Sprintf("/api/observer/mounts/%d/collect-titles", mount), `{"name":"`+name+`","slug":"`+slug+`"}`)
	}
	for i, m := range mounts {
		w := collect(m.name, m.slug, result.Mounts[i].ListenURL)
		var created struct{ Slug string }
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil || created.Slug != m.want {
			t.Errorf("mount %d, %s: %d %s, want the identifier %s", i+1, m.name, w.Code, w.Body, m.want)
		}
	}
	if w := collect(mounts[1].name, mounts[1].slug, result.Mounts[1].ListenURL); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "A station already collects the titles of this mount") {
		t.Errorf("the same mount again: %d %s", w.Code, w.Body)
	}
	var stations int
	if err := db.QueryRow(`SELECT count(*) FROM go_observed_links WHERE title_source='status'`).Scan(&stations); err != nil || stations != len(mounts) {
		t.Errorf("title-only stations: %d %v, want %d", stations, err, len(mounts))
	}
}

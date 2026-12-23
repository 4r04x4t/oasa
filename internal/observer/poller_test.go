package observer

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/streamfind"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "test.db")+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE stations(id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func addServer(t *testing.T, db *sql.DB, base string) int64 {
	t.Helper()
	s := ServerSettings{BaseURL: base, Enabled: true}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	id, err := CreateServer(context.Background(), db, s, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type recordingSink struct {
	mu     sync.Mutex
	events []TitleEvent
}

func (r *recordingSink) ObservedTitle(_ context.Context, e TitleEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
	return nil
}

func (r *recordingSink) take() []TitleEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := r.events
	r.events = nil
	return events
}

// fakeIcecast serves status-json.xsl only (other status pages are 404), as
// Icecast 2.4 does, and records the User-Agent and validators it receives.
type fakeIcecast struct {
	mu        sync.Mutex
	body      string
	etag      string
	agents    []string
	notMod    int
	failing   atomic.Bool
	requested []string
}

func (f *fakeIcecast) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requested = append(f.requested, r.URL.Path)
	f.agents = append(f.agents, r.UserAgent())
	if strings.HasPrefix(r.URL.Path, "/admin") {
		panic("admin page requested")
	}
	if r.URL.Path != "/status-json.xsl" || f.failing.Load() {
		http.NotFound(w, r)
		return
	}
	if f.etag != "" {
		if r.Header.Get("If-None-Match") == f.etag {
			f.notMod++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", f.etag)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(f.body))
}

func icecastBody(listeners, title string) string {
	return `{"icestats":{"source":{"listenurl":"http://localhost:8000/live","server_name":"Test","server_type":"audio/mpeg","listeners":` +
		listeners + `,"title":"` + title + `"}}}`
}

func TestPollDetectsStoresAndSendsUserAgent(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("4", "A - One"), etag: `"v1"`}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	if _, err := db.Exec(`INSERT INTO stations(id,name) VALUES(1,'Linked')`); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink, Now: func() time.Time { return now },
		GlobalUserAgent: func() string { return "Global-Scraper/2.0" }}
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, ""); err != nil {
		t.Fatal(err)
	}
	server, err := GetServer(ctx, db, id)
	if err != nil || server.Kind != KindIcecastJSON || server.LastOKAt == "" || server.Mounts != 1 || server.Listeners != 4 {
		t.Fatalf("%+v %v", server, err)
	}
	if fake.agents[0] != "Global-Scraper/2.0" {
		t.Fatalf("global User-Agent not used: %q", fake.agents)
	}
	mounts, err := ListMounts(ctx, db, id, 0, 0)
	if err != nil || len(mounts) != 1 || mounts[0].Title != "A - One" || mounts[0].ListenURL != ts.URL+"/live" {
		t.Fatalf("%+v %v", mounts, err)
	}
	if err := SetLink(ctx, db, 1, mounts[0].ID, "stream", now); err != nil {
		t.Fatal(err)
	}
	// Unchanged content: 304, one more sample, no title event.
	now = now.Add(30 * time.Second)
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, "Per-Server/1.0"); err != nil {
		t.Fatal(err)
	}
	if fake.notMod != 1 || fake.agents[len(fake.agents)-1] != "Per-Server/1.0" {
		t.Fatalf("conditional request or per-server User-Agent missing: %d %q", fake.notMod, fake.agents)
	}
	if events := sink.take(); len(events) != 0 {
		t.Fatalf("unexpected events %+v", events)
	}
	// A new title reaches the linked station.
	fake.mu.Lock()
	fake.body, fake.etag = icecastBody("6", "B - Two"), `"v2"`
	fake.mu.Unlock()
	now = now.Add(30 * time.Second)
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	events := sink.take()
	if len(events) != 1 || events[0].StationID != 1 || events[0].Title != "B - Two" || events[0].Missing || !events[0].At.Equal(now) {
		t.Fatalf("%+v", events)
	}
	samples, err := Samples(ctx, db, mounts[0].ID, time.Unix(0, 0), 100)
	if err != nil || len(samples) != 3 || samples[1].Listeners != 4 || samples[2].Listeners != 6 {
		t.Fatalf("%+v %v", samples, err)
	}
	titles, err := Titles(ctx, db, mounts[0].ID, time.Unix(0, 0), 10, 0)
	if err != nil || len(titles) != 2 || titles[0].Title != "B - Two" {
		t.Fatalf("%+v %v", titles, err)
	}
	for _, path := range fake.requested {
		if strings.Contains(path, "admin") {
			t.Fatalf("admin path requested: %s", path)
		}
	}
}

func TestStatusTitleStationPath(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("1", "")}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	sink := &recordingSink{}
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink}
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, ""); err != nil {
		t.Fatal(err)
	}
	mounts, _ := ListMounts(ctx, db, id, 0, 0)
	if _, err := db.Exec(`INSERT INTO stations(id,name) VALUES(5,'Titles only')`); err != nil {
		t.Fatal(err)
	}
	if err := SetLink(ctx, db, 5, mounts[0].ID, "status", time.Now()); err != nil {
		t.Fatal(err)
	}
	if source, mount, err := StationTitleSource(ctx, db, 5); err != nil || source != "status" || mount != mounts[0].ID {
		t.Fatalf("%q %d %v", source, mount, err)
	}
	if source, _, _ := StationTitleSource(ctx, db, 99); source != "stream" {
		t.Fatalf("unlinked station: %q", source)
	}
	// No title in the status: the station must fall back to the stream.
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	if events := sink.take(); len(events) != 1 || !events[0].Missing || events[0].StationID != 5 {
		t.Fatalf("%+v", events)
	}
	fake.mu.Lock()
	fake.body = icecastBody("1", "Now - Titled")
	fake.mu.Unlock()
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	if events := sink.take(); len(events) != 1 || events[0].Missing || events[0].Title != "Now - Titled" || events[0].TitleSource != "status" {
		t.Fatalf("%+v", events)
	}
	// The mount goes away: missing again.
	fake.mu.Lock()
	fake.body = `{"icestats":{"server_id":"Icecast"}}`
	fake.mu.Unlock()
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	if events := sink.take(); len(events) != 1 || !events[0].Missing {
		t.Fatalf("%+v", events)
	}
	if m, _ := GetMount(ctx, db, mounts[0].ID); m.Online || m.Listeners != 0 {
		t.Fatalf("mount should be offline: %+v", m)
	}
}

func TestStatusTitleRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, initial, title, etag string
		missing                    bool
		history                    int
	}{
		{"same 304", "A - One", "A - One", `"v1"`, false, 1},
		{"same 200", "A - One", "A - One", `"v2"`, false, 1},
		{"changed", "A - One", "B - Two", `"v2"`, false, 2},
		{"blank", "A - One", "", `"v2"`, true, 1},
		{"blank 304", "", "", `"v1"`, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := testDB(t)
			fake := &fakeIcecast{body: icecastBody("1", tc.initial), etag: `"v1"`}
			ts := httptest.NewServer(fake)
			defer ts.Close()
			id := addServer(t, db, ts.URL)
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			sink := &recordingSink{}
			svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink, Now: func() time.Time { return now }}
			poll := func() error {
				_, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, "")
				return err
			}
			if err := poll(); err != nil {
				t.Fatal(err)
			}
			mounts, err := ListMounts(ctx, db, id, 0, 0)
			if err != nil || len(mounts) != 1 {
				t.Fatalf("mounts: %+v, %v", mounts, err)
			}
			if _, err := db.Exec(`INSERT INTO stations(id,name) VALUES(5,'Status'),(6,'Stream')`); err != nil {
				t.Fatal(err)
			}
			for station, source := range map[int64]string{5: "status", 6: "stream"} {
				if err := SetLink(ctx, db, station, mounts[0].ID, source, now); err != nil {
					t.Fatal(err)
				}
			}
			fake.failing.Store(true)
			now = now.Add(time.Minute)
			if err := poll(); err == nil {
				t.Fatal("expected failure")
			}
			if events := sink.take(); len(events) != 1 || !events[0].Missing || events[0].StationID != 5 {
				t.Fatalf("failure events: %+v", events)
			}
			fake.mu.Lock()
			fake.body, fake.etag = icecastBody("1", tc.title), tc.etag
			fake.mu.Unlock()
			fake.failing.Store(false)
			now = now.Add(time.Minute)
			if err := poll(); err != nil {
				t.Fatal(err)
			}
			events := sink.take()
			if len(events) == 0 || events[0].StationID != 5 || events[0].Missing != tc.missing ||
				(!tc.missing && events[0].Title != tc.title) || !events[0].At.Equal(now) {
				t.Fatalf("recovery events: %+v", events)
			}
			if tc.title == "A - One" && len(events) != 1 {
				t.Fatalf("unchanged title reached stream station: %+v", events)
			}
			server, err := GetServer(ctx, db, id)
			if err != nil || server.Failures != 0 || server.LastError != "" {
				t.Fatalf("recovered server: %+v, %v", server, err)
			}
			titles, err := Titles(ctx, db, mounts[0].ID, time.Unix(0, 0), 10, 0)
			if err != nil || len(titles) != tc.history {
				t.Fatalf("history: %+v, %v", titles, err)
			}
			mount, err := GetMount(ctx, db, mounts[0].ID)
			if err != nil || (tc.title == "A - One" && mount.TitleSince != mounts[0].TitleSince) {
				t.Fatalf("title since changed: %+v, %v", mount, err)
			}
			now = now.Add(time.Minute)
			if err := poll(); err != nil {
				t.Fatal(err)
			}
			if events := sink.take(); len(events) != 0 {
				t.Fatalf("duplicate 304 events: %+v", events)
			}
		})
	}
}

func TestPollDiscardsResponseAfterDisable(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ctx := context.Background()
			db := testDB(t)
			started, release := make(chan struct{}), make(chan struct{})
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				<-release
				w.WriteHeader(status)
				if status == http.StatusOK {
					_, _ = w.Write([]byte(icecastBody("1", "Stale - Title")))
				}
			}))
			defer ts.Close()
			id := addServer(t, db, ts.URL)
			sink := &recordingSink{}
			svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink}
			done := make(chan error, 1)
			go func() {
				_, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, "")
				done <- err
			}()
			<-started
			if _, err := db.Exec(`UPDATE go_observed_servers SET enabled=0 WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			close(release)
			if err := <-done; err == nil {
				t.Fatal("expected discarded poll")
			}
			server, err := GetServer(ctx, db, id)
			if err != nil || server.Failures != 0 || server.LastOKAt != "" || server.LastError != "" {
				t.Fatalf("disabled server changed: %+v, %v", server, err)
			}
			if events := sink.take(); len(events) != 0 {
				t.Fatalf("disabled server events: %+v", events)
			}
		})
	}
}

func TestPollRefusesPrivateAddresses(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("1", "x")}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(false)}
	failures, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, "")
	if !errors.Is(err, streamfind.ErrBlockedAddress) || failures != 1 {
		t.Fatalf("%d %v", failures, err)
	}
	if len(fake.requested) != 0 {
		t.Fatal("the private address was contacted")
	}
	server, _ := GetServer(ctx, db, id)
	if !strings.Contains(server.LastError, "private network") {
		t.Fatalf("%q", server.LastError)
	}
	// A public-looking address that redirects inward is refused too.
	redirect := httptest.NewServer(http.RedirectHandler(ts.URL+"/status-json.xsl", http.StatusFound))
	defer redirect.Close()
	fetcher := streamfind.NewFetcher(true)
	resp, err := fetcher.GetStatus(ctx, streamfind.StatusRequest{URL: redirect.URL + "/status-json.xsl"})
	if err != nil || resp.Status != 200 {
		t.Fatalf("allowed redirect: %v", err)
	}
	if _, err := streamfind.NewFetcher(false).GetStatus(ctx, streamfind.StatusRequest{URL: redirect.URL}); !errors.Is(err, streamfind.ErrBlockedAddress) {
		t.Fatalf("redirect not checked: %v", err)
	}
}

func TestBackoffAndFailureCount(t *testing.T) {
	interval := 30 * time.Second
	for failures, want := range map[int]time.Duration{0: 30 * time.Second, 1: time.Minute, 2: 2 * time.Minute, 5: 16 * time.Minute, 6: 30 * time.Minute, 50: 30 * time.Minute} {
		if got := Backoff(interval, failures); got != want {
			t.Errorf("%d failures: %v, want %v", failures, got, want)
		}
	}
	ctx := context.Background()
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("1", "x")}
	fake.failing.Store(true)
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true)}
	for want := 1; want <= 3; want++ {
		failures, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, "")
		if !errors.Is(err, ErrNoStatusPage) || failures != want {
			t.Fatalf("poll %d: %d %v", want, failures, err)
		}
	}
	fake.failing.Store(false)
	if failures, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, ""); err != nil || failures != 0 {
		t.Fatalf("%d %v", failures, err)
	}
	if server, _ := GetServer(ctx, db, id); server.Failures != 0 || server.LastError != "" {
		t.Fatalf("%+v", server)
	}
}

func TestRunSchedulesWithBackoff(t *testing.T) {
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("1", "x")}
	fake.failing.Store(true)
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	ctx, cancel := context.WithCancel(context.Background())
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Tick: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- svc.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for svc.NextPoll(id).IsZero() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	next := svc.NextPoll(id)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// One failure: twice the 30-second interval.
	if wait := time.Until(next); wait < 50*time.Second || wait > 61*time.Second {
		t.Fatalf("next poll in %v", wait)
	}
}

func TestMaintainDownsamplesAndPrunes(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	id := addServer(t, db, "http://radio.example/")
	now := time.Date(2026, 12, 10, 12, 30, 0, 0, time.UTC)
	if _, err := RecordResult(ctx, db, id, Result{Kind: KindIcecastJSON, Mounts: []Mount{{Mount: "/a", Title: "T"}}}, now); err != nil {
		t.Fatal(err)
	}
	var mount int64
	if err := db.QueryRow(`SELECT id FROM go_observed_mounts`).Scan(&mount); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM go_observed_samples`); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-72 * time.Hour).Truncate(time.Hour)
	insert := func(at time.Time, listeners int) {
		if _, err := db.Exec(`INSERT INTO go_observed_samples(mount_id,at,listeners,listeners_avg,hourly) VALUES(?,?,?,?,0)`,
			mount, at.Unix(), listeners, listeners); err != nil {
			t.Fatal(err)
		}
	}
	insert(old.Add(1*time.Minute), 10)
	insert(old.Add(2*time.Minute), 20)
	insert(old.Add(3*time.Minute), 30)
	insert(old.Add(61*time.Minute), 5)
	insert(now.Add(-time.Hour), 7)                // recent: kept as is
	insert(now.Add(-100*24*time.Hour), 99)        // beyond retention
	insert(now.Add(-47*time.Hour-time.Minute), 3) // inside 48 hours
	if _, err := db.Exec(`INSERT INTO go_observed_titles(mount_id,at,title) VALUES(?,?,'ancient')`, mount, now.Add(-100*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := Maintain(ctx, db, now, 90); err != nil {
		t.Fatal(err)
	}
	samples, err := Samples(ctx, db, mount, time.Unix(0, 0), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 4 {
		t.Fatalf("%+v", samples)
	}
	if s := samples[0]; !s.Hourly || s.At != old.Unix() || s.Listeners != 30 || s.Average != 20 {
		t.Fatalf("hourly: %+v", s)
	}
	if s := samples[1]; !s.Hourly || s.Listeners != 5 {
		t.Fatalf("second hour: %+v", s)
	}
	if samples[2].Hourly || samples[3].Hourly {
		t.Fatalf("recent samples were downsampled: %+v", samples)
	}
	titles, _ := Titles(ctx, db, mount, time.Unix(0, 0), 10, 0)
	if len(titles) != 1 || titles[0].Title != "T" {
		t.Fatalf("%+v", titles)
	}
	// An offline, unlinked mount older than the retention is removed.
	if _, err := db.Exec(`UPDATE go_observed_mounts SET online=0,last_seen=?`, stamp(now.AddDate(0, 0, -91))); err != nil {
		t.Fatal(err)
	}
	if err := Maintain(ctx, db, now, 90); err != nil {
		t.Fatal(err)
	}
	if _, err := GetMount(ctx, db, mount); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old mount kept: %v", err)
	}
}

func TestServerSpecsAndDeclaredServers(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	specs, err := ParseServerSpecs(`[{"base_url":"http://radio.example:8000/status-json.xsl","label":"Example","interval":60},
		{"base_url":"https://other.example/","enabled":false,"user_agent":"Custom/1"}]`)
	if err != nil || len(specs) != 2 || specs[0].BaseURL != "http://radio.example:8000/" {
		t.Fatalf("%+v %v", specs, err)
	}
	for _, bad := range []string{`{}`, `[{"base_url":"http://x.example/admin/"}]`, `[{"base_url":"http://x.example/","interval":5}]`,
		`[{"base_url":"http://x.example/"},{"base_url":"http://x.example/7.html"}]`, `[{"base_url":"http://x.example/","unknown":1}]`} {
		if _, err := ParseServerSpecs(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if err := SyncServers(ctx, db, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := SyncServers(ctx, db, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	servers, _ := ListServers(ctx, db)
	if len(servers) != 2 || !servers[0].Declared || servers[0].Interval != 60 || servers[1].Enabled || servers[1].UserAgent != "Custom/1" {
		t.Fatalf("%+v", servers)
	}
	if err := DeleteServer(ctx, db, servers[0].ID); !errors.Is(err, ErrDeclared) {
		t.Fatalf("declared server removed: %v", err)
	}
	// Removed from OASA_SERVERS: an ordinary server again.
	if err := SyncServers(ctx, db, specs[1:], time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := DeleteServer(ctx, db, servers[0].ID); err != nil {
		t.Fatal(err)
	}
	exported, err := ExportServers(ctx, db)
	if err != nil || len(exported) != 1 || exported[0].BaseURL != "https://other.example/" || *exported[0].Enabled {
		t.Fatalf("%+v %v", exported, err)
	}
	if err := ImportServers(ctx, db, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	if servers, _ := ListServers(ctx, db); len(servers) != 2 {
		t.Fatalf("%+v", servers)
	}
}

func TestEffectiveUserAgentPrecedence(t *testing.T) {
	for _, c := range []struct{ server, global, want string }{
		{"Server/1", "Global/1", "Server/1"},
		{"", "Global/1", "Global/1"},
		{"", "", DefaultUserAgent},
		{"bad\nvalue", "", DefaultUserAgent},
	} {
		if got := EffectiveUserAgent(c.server, c.global); got != c.want {
			t.Errorf("%q %q: %q", c.server, c.global, got)
		}
	}
}

func TestFetchDetectsEachFormat(t *testing.T) {
	for _, c := range []struct {
		path, query, contentType, body, kind string
	}{
		{"/status-json.xsl", "", "application/json", icecastSingle, KindIcecastJSON},
		{"/statistics", "json=1", "application/json", `{"totalstreams":1,"streams":[{"id":1,"currentlisteners":2,"songtitle":"S","streampath":"/s"}]}`, KindShoutcast2},
		{"/stats", "sid=1&json=1", "application/json", `{"currentlisteners":2,"songtitle":"S","bitrate":"128"}`, KindShoutcast2SID},
		{"/status.xsl", "", "text/html", icecastHTML, KindIcecastHTML},
		{"/7.html", "", "text/html", `<body>1,1,1,100,1,128,Song</body>`, KindShoutcast1},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != c.path || r.URL.RawQuery != c.query {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", c.contentType)
			_, _ = w.Write([]byte(c.body))
		}))
		result, err := Fetch(context.Background(), streamfind.NewFetcher(true), ts.URL+"/", KindAuto, DefaultUserAgent, "", "")
		ts.Close()
		if err != nil || result.Kind != c.kind || len(result.Mounts) == 0 {
			t.Errorf("%s: %+v %v", c.kind, result, err)
		}
	}
	// A SHOUTcast v1 server answering a non-browser User-Agent with audio is
	// not read as a status page.
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(make([]byte, 1024))
	}))
	defer audio.Close()
	if _, err := Fetch(context.Background(), streamfind.NewFetcher(true), audio.URL+"/", KindShoutcast1, DefaultUserAgent, "", ""); !errors.Is(err, streamfind.ErrNotStatusPage) {
		t.Fatalf("audio read as status: %v", err)
	}
}

// TestShoutcast2StreamWithoutSourceIsOffline: a SHOUTcast v2 stream with
// "streamstatus": 0 has no source connected. It is not an online mount, and a
// mount whose source disconnects becomes offline, so a title-only station
// linked to it falls back. An entry without the field counts as online.
func TestShoutcast2StreamWithoutSourceIsOffline(t *testing.T) {
	base := mustURL(t, "http://radio.example:8000/")
	statistics := func(second string) []byte {
		return []byte(`{"totalstreams":3,"activestreams":2,"streams":[
{"id":1,"currentlisteners":5,"servertitle":"One","songtitle":"A - B","streampath":"/one","streamstatus":1,"bitrate":"128","content":"audio/mpeg"},
{"id":2,"currentlisteners":0,"servertitle":"Two","songtitle":"Old - Song","streampath":"/two","streamstatus":` + second + `,"bitrate":"0","content":""},
{"id":3,"currentlisteners":1,"servertitle":"Three","songtitle":"C - D","streampath":"/three","bitrate":"64","content":"audio/mpeg"}]}`)
	}
	ctx := context.Background()
	db := testDB(t)
	id := addServer(t, db, "http://radio.example:8000/")
	poll := func(body []byte) []TitleEvent {
		t.Helper()
		mounts, err := Parse(KindShoutcast2, base, body)
		if err != nil {
			t.Fatal(err)
		}
		events, err := RecordResult(ctx, db, id, Result{Kind: KindShoutcast2, Mounts: mounts}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	poll(statistics("1"))
	var mount int64
	if err := db.QueryRow(`SELECT id FROM go_observed_mounts WHERE mount='/two'`).Scan(&mount); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name) VALUES(7,'T')`); err != nil {
		t.Fatal(err)
	}
	if err := SetLink(ctx, db, 7, mount, "status", time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, off := range []string{"0", `"0"`} {
		missing := false
		for _, e := range poll(statistics(off)) {
			missing = missing || e.StationID == 7 && e.Missing
		}
		server, err := GetServer(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		if server.Mounts != 3 || server.Online != 2 {
			t.Errorf("streamstatus %s: %d of %d mounts online, want 2 of 3", off, server.Online, server.Mounts)
		}
		if !missing {
			t.Errorf("streamstatus %s: the linked title-only station keeps the title of a stream without a source", off)
		}
	}
	// A connected backup source is on the air, an unknown state is not a
	// missing source, and the streams after a skipped one keep their number.
	mounts, err := Parse(KindShoutcast2, base, []byte(`{"streams":[
{"id":0,"streampath":"","streamstatus":0},
{"id":0,"streampath":"","streamstatus":0,"backupstatus":1},
{"id":0,"streampath":"","streamstatus":null}]}`))
	if err != nil || len(mounts) != 2 || mounts[0].Mount != "/stream/2/" || mounts[1].Mount != "/stream/3/" {
		t.Errorf("backup source and unknown state: %v %+v", err, mounts)
	}
	single := `{"currentlisteners":0,"peaklisteners":0,"servertitle":"","songtitle":"","streampath":"/stream/1/","streamstatus":0,"bitrate":"0","content":""}`
	mounts, err = Parse(KindShoutcast2SID, mustURL(t, "http://radio.example:8000/stats?sid=1"), []byte(single))
	if err != nil || len(mounts) != 0 {
		t.Errorf("/stats without a source: %v %+v", err, mounts)
	}
}

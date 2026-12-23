package observer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
)

func TestRepairJSONQuotedTitleBeforeComma(t *testing.T) {
	for raw, want := range map[string]string{
		`{"icestats":{"source":{"listenurl":"http://h:8000/a","title":"Song "Live", 2020","listeners":1}}}`:            `Song "Live", 2020`,
		`{"icestats":{"source":{"listenurl":"http://h:8000/a","title":"Nick "The Kid", Song","listeners":3}}}`:         `Nick "The Kid", Song`,
		`{"icestats":{"source":[{"listenurl":"http://h:8000/a","title":"A "B"} C","listeners":2},{"listenurl":"x"}]}}`: `A "B"} C`,
		`{"icestats":{"source":{"listenurl":"http://h:8000/a","listeners":1,"title":"End "quote""}}}`:                  `End "quote"`,
	} {
		mounts, err := Parse(KindIcecastJSON, mustURL(t, "http://h:8000/"), []byte(raw))
		if err != nil || len(mounts) == 0 || mounts[0].Title != want || mounts[0].Listeners == 0 {
			t.Errorf("%s: %v %+v", raw, err, mounts)
		}
	}
}

func TestBackoffNeverShortensLongIntervals(t *testing.T) {
	for _, c := range []struct {
		interval time.Duration
		failures int
		want     time.Duration
	}{
		{time.Hour, 1, time.Hour},
		{24 * time.Hour, 3, 24 * time.Hour},
		{30 * time.Minute, 2, 30 * time.Minute},
		{20 * time.Minute, 1, 30 * time.Minute},
		{20 * time.Minute, 0, 20 * time.Minute},
	} {
		if got := Backoff(c.interval, c.failures); got != c.want {
			t.Errorf("Backoff(%v, %d) = %v, want %v", c.interval, c.failures, got, c.want)
		}
	}
}

func TestCentovaListenURLsStayPublic(t *testing.T) {
	body := `{"type":"result","data":[
{"title":"Inward","mountpoint":"/a","tuneinurl":"http://127.0.0.1:8000/a"},
{"title":"Metadata","mountpoint":"/b","tuneinurl":"http://169.254.169.254/latest/meta-data/"},
{"title":"Local name","mountpoint":"/c","tuneinurl":"http://intranet:8000/c"},
{"title":"Private","mountpoint":"/d","directtuneinurl":"http://[fd00::1]:8000/d"},
{"title":"Other public host","mountpoint":"/e","tuneinurl":"http://stream.example:8010/e"}]}`
	mounts, err := Parse(KindCentova, mustURL(t, "https://panel.example/rpc.php?m=streaminfo.get&username=x"), []byte(body))
	if err != nil || len(mounts) != 5 {
		t.Fatalf("%v %+v", err, mounts)
	}
	for _, m := range mounts {
		if m.Mount == "/e" {
			if m.ListenURL != "http://stream.example:8010/e" {
				t.Errorf("public listen URL dropped: %+v", m)
			}
		} else if m.ListenURL != "" {
			t.Errorf("internal listen URL kept: %+v", m)
		}
	}
	// A panel that is itself internal (private addresses allowed) may name
	// internal hosts.
	mounts, _ = Parse(KindCentova, mustURL(t, "http://10.0.0.5/rpc.php?m=streaminfo.get&username=x"), []byte(body))
	if mounts[0].ListenURL != "http://127.0.0.1:8000/a" {
		t.Errorf("internal panel: %+v", mounts[0])
	}
}

func TestIcecastHTMLEmptyNeedsStatusPage(t *testing.T) {
	site := `<html><head><title>Radio Example</title></head><body><p>Powered by Icecast</p></body></html>`
	if _, err := Parse(KindIcecastHTML, mustURL(t, "http://radio.example/"), []byte(site)); err == nil {
		t.Fatal("a web site mentioning Icecast was read as an empty status page")
	}
	empty := `<html><head><title>Icecast Streaming Media Server</title></head><body><h2>Icecast2 Status</h2></body></html>`
	if mounts, err := Parse(KindIcecastHTML, mustURL(t, "http://radio.example/"), []byte(empty)); err != nil || len(mounts) != 0 {
		t.Fatalf("empty Icecast page: %v %+v", err, mounts)
	}
}

// statusServer serves fixed bodies by path (and query, when given) and
// records the User-Agent of each request.
type statusServer struct {
	pages  map[string]string
	agents map[string]string
}

func (s *statusServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Path
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	s.agents[r.URL.Path] = r.UserAgent()
	body, ok := s.pages[key]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(body, "{") {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "text/html")
	}
	_, _ = w.Write([]byte(body))
}

func TestFetchEndToEndFormats(t *testing.T) {
	ctx := context.Background()
	getter := streamfind.NewFetcher(true)
	// Icecast's broken JSON from a fake server, through PollOnce.
	db := testDB(t)
	broken := &statusServer{agents: map[string]string{}, pages: map[string]string{
		"/status-json.xsl": `{"icestats":{"source":{"listenurl":"http://localhost:8000/old","server_name":"Old","listeners":4,"bitrate":,"title":"Song "Live", 2020",}}}`,
	}}
	ts := httptest.NewServer(broken)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	svc := &Service{DB: db, Getter: getter}
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, ""); err != nil {
		t.Fatal(err)
	}
	if server, _ := GetServer(ctx, db, id); server.Kind != KindIcecastJSON || server.Listeners != 4 {
		t.Fatalf("broken JSON: %+v", server)
	}
	if mounts, _ := ListMounts(ctx, db, id, 0, 0); len(mounts) != 1 || mounts[0].Title != `Song "Live", 2020` {
		t.Fatalf("broken JSON mounts: %+v", mounts)
	}
	// Centova: the kind comes from the address.
	centova := &statusServer{agents: map[string]string{}, pages: map[string]string{
		"/rpc.php?m=streaminfo.get&username=demo": `{"type":"result","data":[{"title":"C","song":"X - Y","listeners":2,"mountpoint":"/live","tuneinurl":"http://stream.example:8000/live"}]}`,
	}}
	cs := httptest.NewServer(centova)
	defer cs.Close()
	cid := addServer(t, db, cs.URL+"/rpc.php?m=streaminfo.get&username=demo")
	server, _ := GetServer(ctx, db, cid)
	if _, err := svc.PollOnce(ctx, cid, server.BaseURL, KindAuto, ""); err != nil {
		t.Fatal(err)
	}
	if server, _ = GetServer(ctx, db, cid); server.Kind != KindCentova || server.Listeners != 2 {
		t.Fatalf("centova: %+v", server)
	}
	// SHOUTcast v2 /stats?sid=2: the chosen stream is read and named.
	sid := &statusServer{agents: map[string]string{}, pages: map[string]string{
		"/stats?sid=2&json=1": `{"currentlisteners":6,"songtitle":"Second","bitrate":"64"}`,
	}}
	ss := httptest.NewServer(sid)
	defer ss.Close()
	base, kind, err := NormalizeBaseURL(ss.URL + "/stats?sid=2&json=1")
	if err != nil || kind != KindShoutcast2SID {
		t.Fatal(base, kind, err)
	}
	result, err := Fetch(ctx, getter, base, KindAuto, DefaultUserAgent, "", "")
	if err != nil || result.Kind != KindShoutcast2SID || len(result.Mounts) != 1 || result.Mounts[0].Mount != "/stream/2/" ||
		result.Mounts[0].ListenURL != ss.URL+"/stream/2/" || result.Mounts[0].Listeners != 6 {
		t.Fatalf("sid: %+v %v", result, err)
	}
}

func TestFetchShoutcast1UserAgentAndAudio(t *testing.T) {
	ctx := context.Background()
	// A SHOUTcast v1 server: HTML only for "Mozilla" User-Agents, audio
	// for everyone else and every other path.
	var mu sync.Mutex
	var agents []string
	v1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.UserAgent())
		mu.Unlock()
		if r.URL.Path == "/7.html" && strings.Contains(r.UserAgent(), "Mozilla") {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>3,1,9,100,3,128,Some - Song</body></html>`))
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer v1.Close()
	result, err := Fetch(ctx, streamfind.NewFetcher(true), v1.URL+"/", KindAuto, DefaultUserAgent, "", "")
	if err != nil || result.Kind != KindShoutcast1 || len(result.Mounts) != 1 || result.Mounts[0].Listeners != 3 {
		t.Fatalf("%+v %v", result, err)
	}
	mu.Lock()
	for _, agent := range agents {
		if agent != DefaultUserAgent && agent != ShoutcastV1UserAgent {
			t.Errorf("unexpected User-Agent %q", agent)
		}
	}
	mu.Unlock()
	// An admin's own User-Agent is sent unchanged, and when every address
	// answers with audio, auto-detection says so.
	_, err = Fetch(ctx, streamfind.NewFetcher(true), v1.URL+"/", KindAuto, "Custom/1.0", "", "")
	if !errors.Is(err, streamfind.ErrNotStatusPage) || describe(err) != "The address returned audio, not a status page" {
		t.Fatalf("audio not reported: %v", err)
	}
	mu.Lock()
	if last := agents[len(agents)-1]; last != "Custom/1.0" {
		t.Errorf("admin User-Agent changed: %q", last)
	}
	mu.Unlock()
}

func TestFetchAutoPrefersAPageWithMounts(t *testing.T) {
	// The site answers status.xsl with an Icecast-looking empty page, but
	// 7.html lists a stream.
	site := &statusServer{agents: map[string]string{}, pages: map[string]string{
		"/status.xsl": `<html><head><title>Icecast Streaming Media Server</title></head><body></body></html>`,
		"/7.html":     `<body>1,1,1,100,1,128,Song</body>`,
	}}
	ts := httptest.NewServer(site)
	defer ts.Close()
	result, err := Fetch(context.Background(), streamfind.NewFetcher(true), ts.URL+"/", KindAuto, DefaultUserAgent, "", "")
	if err != nil || result.Kind != KindShoutcast1 || len(result.Mounts) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	delete(site.pages, "/7.html")
	result, err = Fetch(context.Background(), streamfind.NewFetcher(true), ts.URL+"/", KindAuto, DefaultUserAgent, "", "")
	if err != nil || result.Kind != KindIcecastHTML || len(result.Mounts) != 0 {
		t.Fatalf("empty: %+v %v", result, err)
	}
}

func TestFailedPollMakesStatusStationsFallBack(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	fake := &fakeIcecast{body: icecastBody("1", "A - B")}
	ts := httptest.NewServer(fake)
	defer ts.Close()
	id := addServer(t, db, ts.URL)
	sink := &recordingSink{}
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink}
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindAuto, ""); err != nil {
		t.Fatal(err)
	}
	mounts, _ := ListMounts(ctx, db, id, 0, 0)
	if _, err := db.Exec(`INSERT INTO stations(id,name) VALUES(5,'Titles only'),(6,'Recorder')`); err != nil {
		t.Fatal(err)
	}
	if err := SetLink(ctx, db, 5, mounts[0].ID, "status", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := SetLink(ctx, db, 6, mounts[0].ID, "stream", time.Now()); err != nil {
		t.Fatal(err)
	}
	sink.take()
	fake.failing.Store(true)
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err == nil {
		t.Fatal("poll should fail")
	}
	if events := sink.take(); len(events) != 1 || !events[0].Missing || events[0].StationID != 5 {
		t.Fatalf("failed poll: %+v", events)
	}
	// After a restart the mount is already offline; a poll that does not
	// list it still reports the title missing.
	fake.failing.Store(false)
	fake.mu.Lock()
	fake.body = `{"icestats":{"server_id":"Icecast"}}`
	fake.mu.Unlock()
	if _, err := svc.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	sink.take()
	restarted := &Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink}
	if _, err := restarted.PollOnce(ctx, id, ts.URL+"/", KindIcecastJSON, ""); err != nil {
		t.Fatal(err)
	}
	if events := sink.take(); len(events) != 1 || !events[0].Missing || events[0].StationID != 5 {
		t.Fatalf("offline mount after restart: %+v", events)
	}
}

func TestPollOfAnOldAddressIsNotStored(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	id := addServer(t, db, "http://old.example/")
	// The address is edited while a poll of the old one runs.
	s := ServerSettings{BaseURL: "http://new.example/", Enabled: true}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := UpdateServer(ctx, db, id, s); err != nil {
		t.Fatal(err)
	}
	_, err := RecordResult(ctx, db, id, Result{Kind: KindIcecastJSON, BaseURL: "http://old.example/", Mounts: []Mount{{Mount: "/old"}}}, time.Now())
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale poll stored: %v", err)
	}
	if _, err := RecordFailure(ctx, db, id, "http://old.example/", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale failure stored: %v", err)
	}
	server, _ := GetServer(ctx, db, id)
	if server.Kind != KindAuto || server.Mounts != 0 || server.Failures != 0 {
		t.Fatalf("%+v", server)
	}
	if _, err := RecordResult(ctx, db, id, Result{Kind: KindIcecastJSON, BaseURL: "http://new.example/", Mounts: []Mount{{Mount: "/new"}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestKindIsDetectedAgain(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	id := addServer(t, db, "http://radio.example/")
	centova := addServer(t, db, "http://panel.example/rpc.php?m=streaminfo.get&username=x")
	if _, err := db.Exec(`UPDATE go_observed_servers SET kind='icecast-html' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	svc := &Service{DB: db, Getter: streamfind.NewFetcher(true)}
	svc.init()
	kinds := func() map[int64]string {
		t.Helper()
		targets, err := svc.due(ctx, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		out := map[int64]string{}
		svc.mu.Lock()
		for _, target := range targets {
			out[target.id] = target.kind
			delete(svc.running, target.id)
		}
		svc.mu.Unlock()
		return out
	}
	if got := kinds(); got[id] != KindIcecastHTML {
		t.Fatalf("kept kind: %v", got)
	}
	// "Poll now" (also after saving the server) detects the kind again.
	svc.PollNow(id)
	if got := kinds(); got[id] != KindAuto {
		t.Fatalf("after PollNow: %v", got)
	}
	if got := kinds(); got[id] != KindIcecastHTML {
		t.Fatalf("one-off: %v", got)
	}
	// So do repeated errors.
	if _, err := db.Exec(`UPDATE go_observed_servers SET failures=? WHERE id=?`, RedetectAfter, id); err != nil {
		t.Fatal(err)
	}
	if got := kinds(); got[id] != KindAuto {
		t.Fatalf("after errors: %v", got)
	}
	// A kind decided by the address is never guessed: Fetch reads it as
	// that kind even when asked for auto.
	server, _ := GetServer(ctx, db, centova)
	panel := &statusServer{agents: map[string]string{}, pages: map[string]string{
		"/rpc.php?m=streaminfo.get&username=x": `{"type":"result","data":[]}`,
	}}
	ts := httptest.NewServer(panel)
	defer ts.Close()
	base := strings.Replace(server.BaseURL, "http://panel.example", ts.URL, 1)
	if result, err := Fetch(ctx, streamfind.NewFetcher(true), base, KindAuto, DefaultUserAgent, "", ""); err != nil || result.Kind != KindCentova {
		t.Fatalf("centova: %+v %v", result, err)
	}
}

// TestStatusTitlesInWindows1252KeepTheirAccents: a status page that is not
// valid UTF-8 (SHOUTcast v1 repeats the title bytes as the source sent them)
// is read as Windows-1252, like the titles of an audio connection; valid
// UTF-8 is unchanged.
func TestStatusTitlesInWindows1252KeepTheirAccents(t *testing.T) {
	page := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/7.html" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(page))
	}))
	defer ts.Close()
	for _, c := range []struct{ title, want string }{
		{"Bj\xf6rk - J\xf3ga", "Björk - Jóga"},
		{"Artist \x96 \x93Quoted\x94 &amp; \xe9t\xe9", "Artist – “Quoted” & été"},
		{"Björk - Jóga", "Björk - Jóga"},
	} {
		page = "<html><body>3,1,9,100,3,128," + c.title + "</body></html>"
		result, err := Fetch(context.Background(), streamfind.NewFetcher(true), ts.URL+"/", KindAuto, DefaultUserAgent, "", "")
		if err != nil || len(result.Mounts) != 1 {
			t.Fatalf("%q: %+v %v", c.title, result, err)
		}
		if got := result.Mounts[0].Title; got != c.want {
			t.Errorf("7.html title %q: got %q, want %q", c.title, got, c.want)
		}
	}
	mounts, err := Parse(KindIcecastHTML, mustURL(t, "http://radio.example/"), []byte(
		"<html><head><title>Icecast Status</title></head><body><h3>Mount Point /live</h3><table><tr><td>Current Song:</td><td>Bj\xf6rk - J\xf3ga</td></tr></table></body></html>"))
	if err != nil || len(mounts) != 1 {
		t.Fatalf("%+v %v", mounts, err)
	}
	if mounts[0].Title != "Björk - Jóga" {
		t.Errorf("status.xsl title: got %q", mounts[0].Title)
	}
}

// TestOneWindows1252TitleLeavesOtherMountsAlone: a status page may list
// mounts of several sources; only the title that is not UTF-8 is read as
// Windows-1252, and undefined bytes leave no control characters behind.
func TestOneWindows1252TitleLeavesOtherMountsAlone(t *testing.T) {
	mounts, err := Parse(KindIcecastJSON, mustURL(t, "http://radio.example:8000/"), []byte(`{"icestats":{"source":[
{"listenurl":"http://radio.example:8000/a","title":"Bj`+"\xf6"+`rk - "J`+"\xf3"+`ga"","listeners":1},
{"listenurl":"http://radio.example:8000/b","title":"K`+"\xe1rp\xe1"+`tia -`+"\x81"+` Dal","listeners":2},
{"listenurl":"http://radio.example:8000/c","title":"Omega - Gyöngyhajú lány","listeners":3}]}}`))
	if err != nil || len(mounts) != 3 {
		t.Fatalf("%+v %v", mounts, err)
	}
	for i, want := range []string{`Björk - "Jóga"`, "Kárpátia - Dal", "Omega - Gyöngyhajú lány"} {
		if mounts[i].Title != want {
			t.Errorf("title %d: %q, want %q", i, mounts[i].Title, want)
		}
	}
}

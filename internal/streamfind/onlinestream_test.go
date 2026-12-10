package streamfind

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeOnlinestream serves a synthetic search page and per-channel play.m3u
// playlists, and records every path and User-Agent it receives.
type fakeOnlinestream struct {
	mu        sync.Mutex
	paths     []string
	agents    []string
	page      func(query string) string
	streams   map[string]string // "id/ch" -> stream URL
	delay     time.Duration
	inFlight  int
	maxFlight int
	srv       *httptest.Server
}

func newFakeOnlinestream(t *testing.T, page func(query string) string, streams map[string]string) *fakeOnlinestream {
	t.Helper()
	f := &fakeOnlinestream{page: page, streams: streams}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOnlinestream) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Path)
	f.agents = append(f.agents, r.UserAgent())
	f.inFlight++
	f.maxFlight = max(f.maxFlight, f.inFlight)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	switch r.URL.Path {
	case "/main.cgi":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, f.page(r.URL.Query().Get("search")))
	case "/play.m3u":
		time.Sleep(f.delay)
		q := r.URL.Query()
		stream, ok := f.streams[q.Get("id")+"/"+q.Get("ch")]
		if !ok || q.Get("s") != "tok123" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/x-mpegurl;charset=UTF-8")
		fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,(#%s - 1/2) Channel\n%s\n", q.Get("ch"), stream)
	case "/elsewhere":
		http.Redirect(w, r, "/list.json", http.StatusFound)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeOnlinestream) requests() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...), append([]string(nil), f.agents...)
}

func fixturePage(t *testing.T, stream string) func(string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/onlinestream_search.html")
	if err != nil {
		t.Fatal(err)
	}
	page := strings.ReplaceAll(string(data), "{{STREAM}}", stream)
	return func(string) string { return page }
}

// onlyAllowedPaths fails when anything but the search page and the
// per-channel playlists was requested: robots.txt disallows the rest.
func onlyAllowedPaths(t *testing.T, paths []string) {
	t.Helper()
	for _, path := range paths {
		if path != "/main.cgi" && path != "/play.m3u" {
			t.Errorf("requested %s; only /main.cgi and /play.m3u are allowed", path)
		}
	}
}

func TestOnlinestreamParsesChannels(t *testing.T) {
	page, _ := url.Parse("https://directory.example/main.cgi?search=teszt")
	channels, err := parseOnlinestream(page, fixturePage(t, "https://streams.example")(""))
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 4 {
		t.Fatalf("channels: %d", len(channels))
	}
	sq, lq, hifi, single := channels[0], channels[1], channels[2], channels[3]
	d := sq.hit.Directory
	if sq.hit.Name != "Teszt Rádió SQ" || d.Station != "Teszt Rádió" || d.StationID != "101" || d.Channel != 1 || d.Label != "SQ" ||
		d.Genre != "Pop" || d.SampleRate != 44100 || *d.Listeners != 120 || *d.ListenerPeak != 250 ||
		sq.hit.DirectoryCodec != "MP3" || sq.hit.DirectoryBitRate != 128000 || sq.hit.Found != "onlinestream.live" ||
		sq.hit.Homepage != "https://directory.example/teszt-radio/online/101-1" {
		t.Errorf("SQ: %+v %+v", sq.hit, d)
	}
	if sq.playlist.String() != "https://directory.example/play.m3u?s=tok123&id=101&ch=1&ext=.m3u" ||
		sq.direct.String() != "https://streams.example/direct-sq.mp3" {
		t.Errorf("SQ links: %v %v", sq.playlist, sq.direct)
	}
	if lq.hit.Directory.Label != "LQ" || lq.hit.DirectoryCodec != "AAC" || lq.hit.DirectoryBitRate != 64000 ||
		lq.hit.Directory.SampleRate != 48000 || lq.direct != nil {
		t.Errorf("LQ: %+v %+v", lq.hit, lq.hit.Directory)
	}
	// The look-alike playlist under /redirect/ is skipped for the real one.
	if hifi.hit.Directory.Label != "Hi-Fi" || hifi.hit.DirectoryBitRate != 0 || hifi.hit.DirectoryCodec != "FLAC" ||
		hifi.playlist.Path != "/play.m3u" || hifi.playlist.Query().Get("ch") != "3" {
		t.Errorf("Hi-Fi: %+v %v", hifi.hit, hifi.playlist)
	}
	if single.hit.Name != "Minta FM" || single.hit.Directory.Label != "" || single.hit.Directory.StationID != "202" ||
		*single.hit.Directory.Listeners != 7 || single.hit.Directory.ListenerPeak != nil || single.hit.Directory.Genre != "Hírek" {
		t.Errorf("single channel: %+v %+v", single.hit, single.hit.Directory)
	}
}

func TestOnlinestreamFormatChangeFailsSoft(t *testing.T) {
	page, _ := url.Parse("https://directory.example/main.cgi")
	for name, body := range map[string]string{
		"new design":         `<html><body><div class="cards"><article>Teszt Rádió</article></div></body></html>`,
		"rows without links": `<div class="lista"><table><tr class="lista_paratlan_sor"><td>Teszt</td></tr></table></div>`,
		"empty":              ``,
	} {
		if _, err := parseOnlinestream(page, body); err != errDirectoryFormat {
			t.Errorf("%s: %v", name, err)
		}
	}
	empty := `<div class="lista"><table><tbody><tr class="lista_head_row"><th>Infó</th></tr></tbody></table></div><b>Nincs találat.</b>`
	if channels, err := parseOnlinestream(page, empty); err != nil || len(channels) != 0 {
		t.Errorf("no results: %v %v", channels, err)
	}

	fake := newFakeOnlinestream(t, func(string) string { return "<html><body>Maintenance</body></html>" }, nil)
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"onlinestream"})
	finder.OnlinestreamURL = fake.srv.URL
	result, err := finder.Search(context.Background(), "Teszt", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notes) != 1 || result.Notes[0] != "onlinestream: search failed (directory format not recognised)" || len(result.Candidates) != 0 {
		t.Errorf("format change: %+v", result)
	}
}

func TestOnlinestreamResolvesPlaylistsAndCaches(t *testing.T) {
	streams := map[string]string{"101/1": "https://streams.example/sq.mp3", "101/2": "https://streams.example/lq.aac",
		"202/1": "https://streams.example/minta.aac"}
	fake := newFakeOnlinestream(t, fixturePage(t, "https://streams.example"), streams)
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"onlinestream"})
	finder.OnlinestreamURL = fake.srv.URL
	hits, err := finder.searchOnlinestream(context.Background(), "Teszt")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, hit := range hits {
		got[hit.Name] = hit.URL
	}
	// The Hi-Fi playlist is missing, so its direct address is used.
	want := map[string]string{"Teszt Rádió SQ": "https://streams.example/sq.mp3", "Teszt Rádió LQ": "https://streams.example/lq.aac",
		"Teszt Rádió Hi-Fi": "https://streams.example/hifi.flac", "Minta FM": "https://streams.example/minta.aac"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("resolved: %v", got)
	}
	paths, agents := fake.requests()
	onlyAllowedPaths(t, paths)
	if len(paths) != 5 || paths[0] != "/main.cgi" {
		t.Errorf("requests: %v", paths)
	}
	for _, agent := range agents {
		if agent != userAgent {
			t.Errorf("directory request with User-Agent %q", agent)
		}
	}
	// A repeated search within ten minutes is answered from the cache.
	again, err := finder.searchOnlinestream(context.Background(), "teszt")
	if err != nil || len(again) != 4 {
		t.Fatalf("cached: %v %v", again, err)
	}
	again[0].Directory.Label = "changed"
	if paths, _ := fake.requests(); len(paths) != 5 {
		t.Errorf("cache missed: %v", paths)
	}
	if cached, _ := finder.searchOnlinestream(context.Background(), "teszt"); cached[0].Directory.Label == "changed" {
		t.Error("cache shares its entries with callers")
	}
	// After ten minutes the directory is asked again.
	finder.onlinestream.mu.Lock()
	for key, entry := range finder.onlinestream.entries {
		entry.at = entry.at.Add(-onlinestreamCacheTTL)
		finder.onlinestream.entries[key] = entry
	}
	finder.onlinestream.mu.Unlock()
	if _, err := finder.searchOnlinestream(context.Background(), "teszt"); err != nil {
		t.Fatal(err)
	}
	if paths, _ := fake.requests(); len(paths) != 10 {
		t.Errorf("expired cache entry reused: %v", paths)
	}
}

func TestOnlinestreamLimitsChannelsAndParallelism(t *testing.T) {
	var rows strings.Builder
	streams := map[string]string{}
	rows.WriteString(`<div class="lista"><table><tbody>`)
	for i := 1; i <= 25; i++ {
		fmt.Fprintf(&rows, `<tr class="lista_paratlan_sor"><td class="letoltes"><a href="/play.m3u?s=tok123&amp;id=%d&amp;ch=1&amp;ext=.m3u">m3u</a></td>
<td class="allomasnev"><p class="allomasnev_sorszam">%d.&nbsp;Station %d</p><a class="allomasnev_allomasnev">Station %d</a></td></tr>`, i, i, i, i)
		streams[fmt.Sprintf("%d/1", i)] = fmt.Sprintf("https://streams.example/%d.mp3", i)
	}
	rows.WriteString(`</tbody></table></div>`)
	fake := newFakeOnlinestream(t, func(string) string { return rows.String() }, streams)
	fake.delay = 30 * time.Millisecond
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"onlinestream"})
	finder.OnlinestreamURL = fake.srv.URL
	finder.OnlinestreamUserAgent = "Directory-Override/1.0"
	hits, err := finder.searchOnlinestream(context.Background(), "Station")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != onlinestreamChannels || hits[0].Name != "Station 1" || hits[19].Name != "Station 20" {
		t.Errorf("hits: %d", len(hits))
	}
	paths, agents := fake.requests()
	if len(paths) != 21 {
		t.Errorf("requests: %d", len(paths))
	}
	for _, agent := range agents {
		if agent != "Directory-Override/1.0" {
			t.Errorf("User-Agent %q, want the directory override", agent)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.maxFlight > onlinestreamParallel || fake.maxFlight < 2 {
		t.Errorf("parallel playlist requests: %d", fake.maxFlight)
	}
}

func TestOnlinestreamNeverFollowsDisallowedPaths(t *testing.T) {
	var fake *fakeOnlinestream
	fake = newFakeOnlinestream(t, func(string) string {
		// Absolute links to another host and look-alike paths are ignored.
		return `<div class="lista"><table><tbody><tr class="lista_paratlan_sor">
<td><a href="https://other.example/play.m3u?s=tok123&amp;id=1&amp;ch=1">x</a>
<a href="/hls/play.m3u?s=tok123&amp;id=1&amp;ch=1">x</a><a href="/play.m3u.php?s=tok123&amp;id=1&amp;ch=1">x</a>
<a href="/play.m3u?s=tok123&amp;id=1&amp;ch=1&amp;ext=.m3u">m3u</a></td>
<td><a class="allomasnev_allomasnev">Station One</a></td></tr></tbody></table></div>`
	}, map[string]string{"1/1": "https://streams.example/one.mp3"})
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"onlinestream"})
	finder.OnlinestreamURL = fake.srv.URL + "/some/path?x=1"
	hits, err := finder.searchOnlinestream(context.Background(), "One")
	if err != nil || len(hits) != 1 || hits[0].URL != "https://streams.example/one.mp3" {
		t.Fatalf("hits: %+v %v", hits, err)
	}
	// A redirect towards a disallowed path is refused before it is followed.
	fake.page = func(string) string { return "" }
	fake.streams = nil
	guarded := NewFinder(NewFetcher(true), "ffprobe", nil)
	guarded.OnlinestreamURL = fake.srv.URL
	ctx := context.WithValue(context.Background(), redirectGuardKey{}, func(u *url.URL) bool {
		return onlinestreamURL(&url.URL{Scheme: "http", Host: strings.TrimPrefix(fake.srv.URL, "http://")}, u)
	})
	if _, err := guarded.Fetcher.get(ctx, fake.srv.URL+"/elsewhere", "", 1024, time.Second, "*/*"); err == nil {
		t.Error("redirect to /list.json followed")
	}
	paths, _ := fake.requests()
	for _, path := range paths {
		if path == "/list.json" || strings.HasPrefix(path, "/hls/") || path == "/play.m3u.php" {
			t.Errorf("requested %s", path)
		}
	}
}

func TestGroupByStation(t *testing.T) {
	info := func(id string, ch int) *DirectoryInfo { return &DirectoryInfo{StationID: id, Channel: ch} }
	list := []Candidate{
		{URL: "a/2", Directory: info("A", 2)},
		{URL: "rb"},
		{URL: "b/1", Directory: info("B", 1)},
		{URL: "a/1", Directory: info("A", 1)},
		{URL: "rcast"},
		{URL: "a/3", Directory: info("A", 3)},
	}
	var got []string
	for _, c := range groupByStation(list) {
		got = append(got, c.URL)
	}
	if strings.Join(got, " ") != "a/1 a/2 a/3 rb b/1 rcast" {
		t.Errorf("grouped: %v", got)
	}
	merged := mergeChannelHits([]Candidate{{URL: "x", Found: "radio-browser.info", DirectoryCodec: "MP3", DirectoryBitRate: 128000}},
		[]Candidate{{URL: "x", Found: "onlinestream.live", Directory: info("A", 1), DirectoryCodec: "AAC"}, {URL: "y", Directory: info("A", 2)}})
	if len(merged) != 2 || merged[0].Found != "radio-browser.info" || merged[0].Directory == nil || merged[0].DirectoryCodec != "MP3" ||
		merged[1].URL != "y" {
		t.Errorf("merged: %+v", merged)
	}
}

// TestSearchOnlinestreamGroupsVerifiedChannels runs a full search: channels
// are probed with the station's User-Agent, keep their directory details
// and are grouped by station.
func TestSearchOnlinestreamGroupsVerifiedChannels(t *testing.T) {
	srv, streams := testSiteWithLog(t)
	fake := newFakeOnlinestream(t, fixturePage(t, srv.URL), map[string]string{
		"101/1": srv.URL + "/live.mp3", "101/2": srv.URL + "/live.aac", "202/1": srv.URL + "/hls/master.m3u8"})
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"onlinestream"})
	finder.OnlinestreamURL = fake.srv.URL
	result, err := finder.Search(context.Background(), "Teszt", Options{UserAgent: "Custom/1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notes) != 0 || len(result.Candidates) != 4 {
		t.Fatalf("result: %+v", result)
	}
	var order []string
	for _, c := range result.Candidates {
		if c.Directory == nil || c.Found != "onlinestream.live" {
			t.Errorf("candidate without channel details: %+v", c)
			continue
		}
		order = append(order, fmt.Sprintf("%s#%d", c.Directory.StationID, c.Directory.Channel))
	}
	// Station 101 has the best-ranked channel, so its group comes first,
	// in channel order, with the broken Hi-Fi channel inside the group.
	if strings.Join(order, " ") != "101#1 101#2 101#3 202#1" {
		t.Errorf("order: %v", order)
	}
	sq := result.Candidates[0]
	if !sq.Verified || sq.Name != "Teszt Rádió SQ" || sq.DirectoryBitRate != 128000 || sq.Directory.Label != "SQ" {
		t.Errorf("SQ: %+v", sq)
	}
	if hifi := result.Candidates[2]; hifi.Verified || hifi.Problem != "HTTP error: 404" {
		t.Errorf("Hi-Fi: %+v", hifi)
	}
	_, agents := fake.requests()
	for _, agent := range agents {
		if agent != userAgent {
			t.Errorf("directory got the station User-Agent: %q", agent)
		}
	}
	for path, list := range streams.snapshot() {
		for _, agent := range list {
			if agent != "Custom/1" {
				t.Errorf("stream %s probed with %q", path, agent)
			}
		}
	}
	paths, _ := fake.requests()
	onlyAllowedPaths(t, paths)
}

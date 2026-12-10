package streamfind

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The usual shapes of a "Listen" link are also stream candidates; when they
// answer with a web page, they are still followed as player pages.
func TestListenLinksAreFollowed(t *testing.T) {
	needTools(t)
	mp3 := makeAudio(t, "listen.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	for _, link := range []string{"/listen/", "/live/", "/stream/", "/radio/"} {
		mux := http.NewServeMux()
		exact(mux, "/", htmlPage(`<html><body><a href="`+link+`">Listen live</a></body></html>`))
		exact(mux, link, htmlPage(`<html><body><audio src="/on-air.mp3"></audio></body></html>`))
		mux.HandleFunc("/on-air.mp3", streamHandler("audio/mpeg", mp3, map[string]string{"icy-name": "Station"}))
		srv := httptest.NewServer(mux)
		result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{})
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		c := byURL(result.Candidates)[srv.URL+"/on-air.mp3"]
		if !c.Verified || c.Found != "player page" {
			t.Errorf("%s not followed: %+v", link, result.Candidates)
		}
	}
	page := extractPage(mustURL(t, "https://station.example/"), `<a href="https://listen.station.example/">Listen</a><a href="/live/">Listen live</a>`)
	if strings.Join(page.players, " ") != "https://listen.station.example/ https://station.example/live/" {
		t.Errorf("players: %v", page.players)
	}
}

// A single-page app names only its API base address in a script and writes
// the API path separately; the JSON reply lists the streams. A JSON reply
// found by the fallback itself is read too.
func TestScriptAPIBaseIsRead(t *testing.T) {
	needTools(t)
	mp3 := makeAudio(t, "api.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	streams := httptest.NewServer(streamHandler("audio/mpeg", mp3, nil))
	defer streams.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1.0/radio/items/get" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"items":[{"slug":"danubius","highQualityStream":"%s/danubius_320k"}]}`, streams.URL)
	}))
	defer api.Close()
	mux := http.NewServeMux()
	exact(mux, "/", htmlPage(`<html><head><script src="/bundle.js"></script></head><body><div id="root"></div></body></html>`))
	exact(mux, "/bundle.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprintf(w, `class Config{RestApiUrl="%s";InitialSelectedRadioSlug="danubius"}
function load(c){return fetch(c.RestApiUrl+"/api/v1.0/radio/items/get")}
function other(c){return fetch(c.RestApiUrl+"/api/v1.0/ads")}`, api.URL)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	page := extractPage(mustURL(t, srv.URL+"/bundle.js"), fmt.Sprintf(`RestApiUrl="%s"; x("/api/v1.0/ads"); y("/api/v1.0/radio/items/get")`, api.URL))
	if len(page.apis) != 2 || page.apis[0] != api.URL+"/api/v1.0/radio/items/get" {
		t.Errorf("api addresses: %v", page.apis)
	}
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := byURL(result.Candidates)[streams.URL+"/danubius_320k"]
	if !c.Verified || c.Found != "status data" {
		t.Errorf("stream from the API: %+v", result.Candidates)
	}
	if len(result.Notes) != 0 {
		t.Errorf("notes: %v", result.Notes)
	}
}

// An https address on another port is offered instead of a working http
// stream only when it probes as the same audio format.
func TestHTTPSUpgradeOnOtherPortNeedsSameFormat(t *testing.T) {
	needTools(t)
	station := makeAudio(t, "a.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	other := makeAudio(t, "b.mp3", "-ac", "1", "-c:a", "libmp3lame", "-b:a", "64k")
	secure := httptest.NewTLSServer(streamHandler("audio/mpeg", other, nil))
	defer secure.Close()
	plain := httptest.NewServer(streamHandler("audio/mpeg", station, nil))
	defer plain.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(secure.URL, "https://"))
	defer func(old string) { httpsPort = old }(httpsPort)
	httpsPort = port
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	finder.Fetcher.client.Transport.(hostLimited).next.(*http.Transport).TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig
	result, err := finder.FromPage(context.Background(), plain.URL+"/stream.mp3", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].URL != plain.URL+"/stream.mp3" || len(result.Candidates[0].Alternates) != 0 {
		t.Errorf("a different stream on another port was taken as the same mount: %+v", result.Candidates)
	}
}

// Stations of different countries that share a name are separate groups;
// a group set by a directory survives folding.
func TestGroupsByCountryAndFolding(t *testing.T) {
	list := []Candidate{
		{URL: "https://de.example/kiss", Kind: "audio", Name: "Kiss FM", Country: "Germany"},
		{URL: "https://ua.example/kiss", Kind: "audio", Name: "KISS FM", Country: "Ukraine"},
		{URL: "https://ua.example/kiss_hd", Kind: "audio", Name: "Kiss FM HD", Country: "Ukraine"},
		{URL: "https://tr.example/park", Kind: "audio", Name: "Park Fm", Country: "Turkey"},
		{URL: "https://hu.example/park", Kind: "audio", Name: "Park FM", Country: "Hungary"},
	}
	assignGroups(list)
	if list[0].Group != "Kiss FM" || list[1].Group != "KISS FM" || list[2].Group != "KISS FM" || list[4].Group != "Park FM" {
		t.Errorf("groups: %+v", list)
	}
	folded := foldDuplicates([]Candidate{
		{URL: "https://s.example/danubius_HiFi", Kind: "audio", Verified: true},
		{URL: "http://s.example/danubius_HiFi", Kind: "audio", Verified: true, Group: "Danubius Rádió"},
	})
	if len(folded) != 1 || folded[0].Group != "Danubius Rádió" {
		t.Errorf("group lost in folding: %+v", folded)
	}
}

// The page scanned last is a hint only for a search about that site.
func TestSearchIgnoresUnrelatedHint(t *testing.T) {
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[{"name":"Kiss FM","url_resolved":"http://127.0.0.1:1/ua","countrycode":"UA","country":"Ukraine","language":"ukrainian"},
			{"name":"Kiss FM","url_resolved":"http://127.0.0.1:1/hu","countrycode":"HU","country":"Hungary","language":"hungarian"}]`)
	}))
	defer directory.Close()
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"radio-browser"})
	finder.RadioBrowserURL = directory.URL
	result, err := finder.Search(context.Background(), "Kiss FM", Options{Hint: "https://parkfm.hu/"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Hint != "" || len(result.Candidates) != 2 || result.Candidates[0].Country != "Ukraine" {
		t.Errorf("unrelated hint applied (%q): %+v", result.Hint, result.Candidates)
	}
	result, err = finder.Search(context.Background(), "Kiss FM", Options{Hint: "https://kissfm.hu/"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Hint != "kissfm.hu" || result.Candidates[0].Country != "Hungary" {
		t.Errorf("related hint not applied (%q): %+v", result.Hint, result.Candidates)
	}
}

func TestDottedNamesAreNotDomains(t *testing.T) {
	for _, name := range []string{"Hit.FM", "Retro.FM", "Radio.Record", "1.FM", "1.fm", "Kiss FM"} {
		if _, ok := looksLikeDomain(name); ok {
			t.Errorf("%q taken for a domain", name)
		}
	}
	for _, domain := range []string{"kissfm.ua", "www.Hit.FM", "https://Radio.Record/", "danubiusradio.hu/"} {
		if _, ok := looksLikeDomain(domain); !ok {
			t.Errorf("%q not taken for a domain", domain)
		}
	}
}

// A later batch without a working stream does not claim that the page has
// none: earlier batches may have found some.
func TestLaterBatchHasNoPageNote(t *testing.T) {
	var links strings.Builder
	for i := range pageBatch + 2 {
		fmt.Fprintf(&links, `<a href="/channel%d/live.mp3">%d</a>`, i, i)
	}
	mux := http.NewServeMux()
	exact(mux, "/", htmlPage("<html><body>"+links.String()+"</body></html>"))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{Offset: pageBatch})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 2 || len(result.Notes) != 0 {
		t.Errorf("later batch: %d candidates, notes %v", len(result.Candidates), result.Notes)
	}
}

// Folding the same mount keeps the onlinestream.live channel details and the
// server type of the dropped candidate.
func TestFoldingKeepsDirectoryDetails(t *testing.T) {
	folded := foldDuplicates([]Candidate{
		{URL: "https://s.example/live", Kind: "audio", Verified: true},
		{URL: "http://s.example/live", Kind: "audio", Verified: true, StreamServer: "icecast",
			DirectoryCodec: "mp3", DirectoryBitRate: 128,
			Directory: &DirectoryInfo{StationID: "7", Station: "Example", Channel: 2, Label: "Rock"}},
	})
	if len(folded) != 1 || folded[0].URL != "https://s.example/live" || folded[0].Directory == nil ||
		folded[0].Directory.Channel != 2 || folded[0].StreamServer != "icecast" ||
		folded[0].DirectoryCodec != "mp3" || folded[0].DirectoryBitRate != 128 {
		t.Errorf("details lost in folding: %+v", folded)
	}
}

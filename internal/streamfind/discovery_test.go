package streamfind

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// icyHandler serves audio with ICY metadata interleaved every interval
// bytes; the first block carries title (Latin-1 bytes are sent as they are).
func icyHandler(data []byte, interval int, title string, header map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for key, value := range header {
			w.Header().Set(key, value)
		}
		withMeta := r.Header.Get("Icy-Metadata") == "1"
		if withMeta {
			w.Header().Set("icy-metaint", fmt.Sprint(interval))
		}
		w.WriteHeader(http.StatusOK)
		first := true
		for offset := 0; offset < len(data); offset += interval {
			end := min(offset+interval, len(data))
			if _, err := w.Write(data[offset:end]); err != nil {
				return
			}
			if !withMeta || end == len(data) {
				continue
			}
			block := []byte{0}
			if first {
				text := "StreamTitle='" + title + "';"
				size := (len(text) + 15) / 16
				block = append([]byte{byte(size)}, text...)
				block = append(block, make([]byte, size*16-len(text))...)
				first = false
			}
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	}
}

func htmlPage(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, body)
	}
}

func exact(mux *http.ServeMux, pattern string, handler http.HandlerFunc) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pattern {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	})
}

// The page names a second mount only in a status URL; the JSON status reply
// is labelled as metadata, not as a broken stream; titles are sampled.
func TestPageScanMountsTitlesAndStatusData(t *testing.T) {
	needTools(t)
	mp3 := makeAudio(t, "park.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	mux := http.NewServeMux()
	var srv *httptest.Server
	exact(mux, "/", func(w http.ResponseWriter, r *http.Request) {
		htmlPage(fmt.Sprintf(`<html><head><title>Park FM</title></head><body>
<input type="hidden" class="stream_url" value="%[1]s/stream.mp3">
<input type="hidden" class="stream_info" value="%[1]s/api/info.cgi?user=Park&amp;streamid=1&amp;mount=%%2Flive.mp3&amp;out=json"></body></html>`, srv.URL))(w, r)
	})
	mux.HandleFunc("/stream.mp3", icyHandler(mp3, 8192, "Bongor - Hol volt\xe1l?", map[string]string{"icy-name": "Park FM"}))
	mux.HandleFunc("/live.mp3", icyHandler(mp3, 8192, "Park FM", map[string]string{"icy-name": "Park FM", "icy-br": "320"}))
	mux.HandleFunc("/api/info.cgi", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, `{"title":"Hol voltál?","bitrate":"320"}`)
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := byURL(result.Candidates)
	live := got[srv.URL+"/live.mp3"]
	if !live.Verified || live.Found != "mount in a status address" || live.Metadata != MetadataICYStation {
		t.Errorf("mount from status URL: %+v", live)
	}
	stream := got[srv.URL+"/stream.mp3"]
	if !stream.Verified || stream.Metadata != MetadataICY || stream.MetadataSample != "Bongor - Hol voltál?" || stream.Codec != "mp3" {
		t.Errorf("title sample: %+v", stream)
	}
	if stream.Group != "Park FM" || live.Group != "Park FM" {
		t.Errorf("one channel expected: %q %q", stream.Group, live.Group)
	}
	info := got[srv.URL+"/api/info.cgi?user=Park&streamid=1&mount=%2Flive.mp3&out=json"]
	if info.Kind != "metadata" || info.Problem != "" || info.Verified {
		t.Errorf("status endpoint: %+v", info)
	}
	// The stream with real titles ranks above the one with only the name.
	if result.Candidates[0].URL != stream.URL {
		t.Errorf("stream with titles should rank first: %+v", result.Candidates)
	}
}

// A page without a player links to a player page whose stream addresses sit
// in data-src-* attributes; ICY metadata with empty titles is reported.
func TestPageScanFollowsPlayerLink(t *testing.T) {
	needTools(t)
	normal := makeAudio(t, "kiss.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	hd := makeAudio(t, "kisshd.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "320k")
	mux := http.NewServeMux()
	exact(mux, "/", htmlPage(`<html><body><a class="btn" href="/player/kissfm/" target="_blank">Listen</a>
<a href="/news/">News</a></body></html>`))
	exact(mux, "/player/kissfm/", htmlPage(`<html><body><div id="container" data-src-normal="/KissFM" data-src-hd="/KissFM_HD"></div></body></html>`))
	mux.HandleFunc("/KissFM", icyHandler(normal, 16000, "", map[string]string{"icy-name": "Kiss FM"}))
	mux.HandleFunc("/KissFM_HD", icyHandler(hd, 16000, "", map[string]string{"icy-name": "Kiss FM"}))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := byURL(result.Candidates)
	for _, path := range []string{"/KissFM", "/KissFM_HD"} {
		c := got[srv.URL+path]
		if !c.Verified || c.Found != "player page" || c.Metadata != MetadataICYEmpty || c.Group != "Kiss FM" {
			t.Errorf("%s: %+v", path, c)
		}
	}
	if result.Candidates[0].URL != srv.URL+"/KissFM_HD" {
		t.Errorf("higher bit rate first: %+v", result.Candidates)
	}
	if len(result.Notes) != 0 {
		t.Errorf("notes: %v", result.Notes)
	}
}

// More addresses than one batch: the rest are counted, not dropped, and an
// offset checks them.
func TestPageScanReportsUnchecked(t *testing.T) {
	var links strings.Builder
	for i := range pageBatch + 8 {
		fmt.Fprintf(&links, `<a href="/channel%d/live.mp3">%d</a>`, i, i)
	}
	mux := http.NewServeMux()
	exact(mux, "/", htmlPage("<html><body>"+links.String()+"</body></html>"))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	result, err := finder.FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != pageBatch || result.Unchecked != 8 || result.NextOffset != pageBatch {
		t.Fatalf("first batch: %d candidates, %d unchecked, next %d", len(result.Candidates), result.Unchecked, result.NextOffset)
	}
	more, err := finder.FromPage(context.Background(), srv.URL+"/", Options{Offset: result.NextOffset})
	if err != nil {
		t.Fatal(err)
	}
	if len(more.Candidates) != 8 || more.Unchecked != 0 || more.NextOffset != 0 {
		t.Fatalf("second batch: %d candidates, %d unchecked", len(more.Candidates), more.Unchecked)
	}
	seen := byURL(result.Candidates)
	for _, c := range more.Candidates {
		if _, dup := seen[c.URL]; dup {
			t.Errorf("checked twice: %s", c.URL)
		}
	}
}

// HLS candidates get the correct best bit rate, the variant ladder, a label
// from the path, and title metadata from EXT-X-DATERANGE or ID3.
func TestHLSCandidates(t *testing.T) {
	mux := http.NewServeMux()
	exact(mux, "/", htmlPage(`<html><body><script>var p = {"hls":"/record-chil/playlist.m3u8", "m3u8":"/plain/playlist.m3u8"};</script></body></html>`))
	m3u8 := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprint(w, body)
		}
	}
	mux.HandleFunc("/record-chil/playlist.m3u8", m3u8("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=113945,AVERAGE-BANDWIDTH=112000,CODECS=\"mp4a.40.2\"\n112/playlist.m3u8\n"+
		"#EXT-X-STREAM-INF:BANDWIDTH=65945,AVERAGE-BANDWIDTH=64190,CODECS=\"mp4a.40.5\"\n64/playlist.m3u8\n"))
	// Without a session id the variant answers with a one-line master.
	mux.HandleFunc("/record-chil/64/playlist.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		if r.URL.Query().Get("hlssid") == "" {
			fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=65945\nplaylist.m3u8?hlssid=abc\n")
			return
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-DATERANGE:ID=\"7\",START-DATE=\"2026-12-10T10:00:00Z\",X-ARTIST=\"A\",X-TITLE=\"B\"\n#EXTINF:6,\nseg1.aac\n")
	})
	mux.HandleFunc("/plain/playlist.m3u8", m3u8("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:6,\nseg1.aac\n"))
	mux.HandleFunc("/plain/seg1.aac", func(w http.ResponseWriter, r *http.Request) {
		w.Write(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x20"), []byte("TIT2\x00\x00\x00\x05\x00\x00\x03Song")...))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := byURL(result.Candidates)
	chil := got[srv.URL+"/record-chil/playlist.m3u8"]
	if chil.Kind != "hls" || chil.BitRate != 113945 || chil.Codec != "mp4a.40.2" || len(chil.Variants) != 2 ||
		chil.Metadata != MetadataHLSDateRange || chil.Label != "record-chil" || chil.Group != "record-chil" || chil.Container != "hls" {
		t.Errorf("HLS master: %+v", chil)
	}
	plain := got[srv.URL+"/plain/playlist.m3u8"]
	if plain.Kind != "hls" || plain.Metadata != MetadataHLSID3 || plain.Label != "plain" {
		t.Errorf("HLS media playlist: %+v", plain)
	}
}

// A JSON station API found on a page that has no stream of its own is read
// for stream addresses; a working http stream that is also served over
// https is offered as https, with the http address as an alternate.
func TestStatusDataAndHTTPSUpgrade(t *testing.T) {
	needTools(t)
	mp3 := makeAudio(t, "danubius.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/danubius_320k" {
			http.NotFound(w, r)
			return
		}
		streamHandler("audio/mpeg", mp3, nil)(w, r)
	}))
	defer secure.Close()
	mux := http.NewServeMux()
	var srv *httptest.Server
	exact(mux, "/", htmlPage(`<html><body><div id="root"></div><script>window.config = {"url":"/api/radio/items"};</script></body></html>`))
	mux.HandleFunc("/api/radio/items", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"items":[{"name":"Danubius","highQualityStream":"%s/danubius_320k","hasIcyMetadata":true}]}`, srv.URL)
	})
	mux.HandleFunc("/danubius_320k", streamHandler("audio/mpeg", mp3, nil))
	srv = httptest.NewServer(mux)
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(secure.URL, "https://"))
	defer func(old string) { httpsPort = old }(httpsPort)
	httpsPort = port
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	finder.Fetcher.client.Transport.(hostLimited).next.(*http.Transport).TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig
	result, err := finder.FromPage(context.Background(), srv.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) == 0 {
		t.Fatalf("nothing found: %+v", result)
	}
	best := result.Candidates[0]
	want := "https://127.0.0.1:" + port + "/danubius_320k"
	if best.URL != want || strings.Join(best.Alternates, " ") != srv.URL+"/danubius_320k" || best.Found != "status data" || !best.Verified {
		t.Errorf("https upgrade from status data: %+v", best)
	}
	api := byURL(result.Candidates)[srv.URL+"/api/radio/items"]
	if api.Kind != "metadata" {
		t.Errorf("station API: %+v", api)
	}
}

// Directory hits are ranked by name similarity and by the station site's
// domain and country; a domain as query is searched by the site's name.
func TestSearchRelevanceAndDomainQuery(t *testing.T) {
	srv := testSite(t)
	var queries []string
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/stations/search":
			queries = append(queries, r.URL.Query().Get("name"))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[{"name":"Linkin Park Radio","url_resolved":"%[1]s/missing","countrycode":"US"},
				{"name":"Radio Park FM","url_resolved":"%[1]s/live.aac","countrycode":"PL","country":"Poland"},
				{"name":"Park FM","url_resolved":"%[1]s/live.mp3","countrycode":"HU","country":"Hungary","homepage":"https://parkfm.hu/","language":"hungarian"}]`, srv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer directory.Close()
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"radio-browser"})
	finder.RadioBrowserURL = directory.URL
	result, err := finder.Search(context.Background(), "Park FM", Options{Hint: "https://parkfm.hu/"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 3 || result.Candidates[0].URL != srv.URL+"/live.mp3" || result.Candidates[1].URL != srv.URL+"/live.aac" {
		t.Errorf("ranking: %+v", result.Candidates)
	}
	if result.Candidates[0].Country != "Hungary" || result.Candidates[0].Group != "Park FM" {
		t.Errorf("hit data: %+v", result.Candidates[0])
	}

	site := httptest.NewServer(htmlPage(`<html lang="uk"><head><title>Kiss FM | Kyiv</title></head><body></body></html>`))
	defer site.Close()
	result, err = finder.Search(context.Background(), site.URL+"/", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if queries[len(queries)-1] != "Kiss FM" || result.Query != "Kiss FM" || result.Links[0].URL != "https://fmstream.org/index.php?s="+url.QueryEscape("Kiss FM") {
		t.Errorf("domain query searched as %q, result query %q", queries[len(queries)-1], result.Query)
	}
}

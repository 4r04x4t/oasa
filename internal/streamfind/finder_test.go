package streamfind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func needTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

// makeAudio renders a synthetic tone; the files are larger than probeLimit,
// so reading stops at the limit just like on a live stream.
func makeAudio(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	cmdArgs := append([]string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=40"}, args...)
	if out, err := exec.Command("ffmpeg", append(cmdArgs, path)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func streamHandler(contentType string, data []byte, header map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		for key, value := range header {
			w.Header().Set(key, value)
		}
		w.WriteHeader(http.StatusOK)
		// Chunked, no Content-Length: like a live stream.
		for offset := 0; offset < len(data); offset += 16 << 10 {
			end := min(offset+16<<10, len(data))
			if _, err := w.Write(data[offset:end]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}
}

func testSite(t *testing.T) *httptest.Server {
	t.Helper()
	needTools(t)
	mp3 := makeAudio(t, "live.mp3", "-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k")
	aac := makeAudio(t, "live.aac", "-ac", "1", "-c:a", "aac", "-b:a", "64k", "-f", "adts")
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><body><audio src="/live.mp3"></audio><a href="/listen.pls">Listen</a>
<a href="/podcast/episode1.mp3">Last show</a><script src="/js/player.js"></script>
<img src="/logo.png"></body></html>`)
	})
	mux.HandleFunc("/live.mp3", streamHandler("audio/mpeg", mp3, map[string]string{"icy-name": "  Test   FM ", "icy-br": "128"}))
	mux.HandleFunc("/live.aac", streamHandler("audio/aac", aac, nil))
	mux.HandleFunc("/listen.pls", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/x-scpls")
		fmt.Fprint(w, "[playlist]\nFile1=/live.aac\nTitle1=Test AAC\n")
	})
	mux.HandleFunc("/podcast/episode1.mp3", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		http.ServeContent(w, r, "episode1.mp3", time.Time{}, bytes.NewReader(mp3))
	})
	mux.HandleFunc("/hls/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=96000,CODECS=\"mp4a.40.2\"\naudio.m3u8\n")
	})
	mux.HandleFunc("/js/player.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		fmt.Fprintf(w, `window.player = {"stream":"%s\/hls\/master.m3u8"};`, strings.ReplaceAll(srv.URL, "/", `\/`))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func byURL(list []Candidate) map[string]Candidate {
	out := map[string]Candidate{}
	for _, c := range list {
		out[c.URL] = c
	}
	return out
}

func TestFromPageVerifiesStreams(t *testing.T) {
	srv := testSite(t)
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	result, err := finder.FromPage(context.Background(), srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	got := byURL(result.Candidates)
	live := got[srv.URL+"/live.mp3"]
	if !live.Verified || !live.Live || live.Kind != "audio" || live.Codec != "mp3" || live.Channels != 2 ||
		live.BitRate < 120000 || live.BitRate > 136000 || live.Name != "Test FM" || live.Found != "audio tag" {
		t.Errorf("live mp3: %+v", live)
	}
	aac := got[srv.URL+"/live.aac"]
	if !aac.Verified || !aac.Live || aac.Codec != "aac" || aac.Channels != 1 || !strings.HasPrefix(aac.Found, "lejátszási lista") {
		t.Errorf("aac from playlist: %+v", aac)
	}
	if _, ok := got[srv.URL+"/listen.pls"]; ok {
		t.Errorf("playlist itself offered instead of its entry")
	}
	hls := got[srv.URL+"/hls/master.m3u8"]
	if !hls.Verified || !hls.Live || hls.Kind != "hls" || hls.BitRate != 96000 || hls.Found != "lejátszó szkript" {
		t.Errorf("hls from player script: %+v", hls)
	}
	podcast := got[srv.URL+"/podcast/episode1.mp3"]
	if !podcast.Verified || podcast.Live || podcast.Problem == "" {
		t.Errorf("finite file not flagged: %+v", podcast)
	}
	if len(result.Candidates) < 4 || result.Candidates[len(result.Candidates)-1].URL != podcast.URL {
		t.Errorf("finite file should rank last: %+v", result.Candidates)
	}
	for _, c := range result.Candidates[:3] {
		if !c.Verified || !c.Live {
			t.Errorf("live streams should rank first: %+v", result.Candidates)
		}
	}
}

func TestDirectStreamAddressIsVerified(t *testing.T) {
	srv := testSite(t)
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/listen.pls")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || result.Candidates[0].URL != srv.URL+"/live.aac" || !result.Candidates[0].Verified {
		t.Fatalf("playlist address: %+v", result.Candidates)
	}
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	_, err := NewFinder(NewFetcher(false), "ffprobe", nil).FromPage(context.Background(), srv.URL+"/")
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("private address not refused: %v", err)
	}
	localhost := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	if _, err := NewFinder(NewFetcher(false), "ffprobe", nil).FromPage(context.Background(), localhost+"/"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("localhost name not refused: %v", err)
	}
	if hits != 0 {
		t.Fatalf("blocked server was contacted %d times", hits)
	}
}

func TestICYStatusLine(t *testing.T) {
	needTools(t)
	mp3 := makeAudio(t, "icy.mp3", "-ac", "1", "-c:a", "libmp3lame", "-b:a", "64k")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 4096)
				_, _ = conn.Read(buf)
				_, _ = conn.Write([]byte("ICY 200 OK\r\nicy-name: Old Shoutcast\r\ncontent-type: audio/mpeg\r\nicy-br: 64\r\n\r\n"))
				_, _ = conn.Write(mp3)
			}()
		}
	}()
	result, err := NewFinder(NewFetcher(true), "ffprobe", nil).FromPage(context.Background(), "http://"+listener.Addr().String()+"/;stream.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Candidates) != 1 || !result.Candidates[0].Verified || !result.Candidates[0].Live ||
		result.Candidates[0].Name != "Old Shoutcast" || result.Candidates[0].Codec != "mp3" {
		t.Fatalf("ICY stream: %+v", result.Candidates)
	}
}

func TestSearchDirectories(t *testing.T) {
	srv := testSite(t)
	var userAgent, rbQuery, rcastQuery string
	directory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/stations/search":
			userAgent, rbQuery = r.UserAgent(), r.URL.Query().Get("name")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[{"name":"Test FM","url":"%[1]s/redirect","url_resolved":"%[1]s/live.mp3","homepage":"https://test.example/","country":"Hungary","codec":"MP3","bitrate":128},
				{"name":"Gone FM","url_resolved":"%[1]s/missing","codec":"AAC","bitrate":64},
				{"name":"Bad","url_resolved":"ftp://x.example/a"}]`, srv.URL)
		case "/dir":
			rcastQuery = r.URL.Query().Get("q")
			fmt.Fprintf(w, `<div class="dir-card js-station" data-id="1" data-stream-url="%[1]s/live.aac" data-view-url="/dir/1/test-aac">
				<div class="dir-title"><a class="dir-title-link" href="/dir/1/test-aac"> Test &amp; AAC </a></div></div>
				<div class="dir-card js-station" data-id="2" data-stream-url="%[1]s/live.mp3" data-view-url="/dir/2/test-fm">
				<a class="dir-title-link" href="/dir/2/test-fm">Test FM duplicate</a></div>`, srv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer directory.Close()
	finder := NewFinder(NewFetcher(true), "ffprobe", []string{"radio-browser", "rcast"})
	finder.RadioBrowserURL, finder.RcastURL = directory.URL, directory.URL
	result, err := finder.Search(context.Background(), "  Test   FM ")
	if err != nil {
		t.Fatal(err)
	}
	if rbQuery != "Test FM" || rcastQuery != "Test FM" || userAgent != userAgentString() {
		t.Errorf("directory requests: %q %q %q", rbQuery, rcastQuery, userAgent)
	}
	got := byURL(result.Candidates)
	if len(got) != 3 {
		t.Fatalf("candidates: %+v", result.Candidates)
	}
	mp3 := got[srv.URL+"/live.mp3"]
	if !mp3.Verified || mp3.Name != "Test FM" || mp3.Found != "radio-browser.info" || mp3.Country != "Hungary" ||
		mp3.Homepage != "https://test.example/" || mp3.DirectoryCodec != "MP3" || mp3.DirectoryBitRate != 128000 {
		t.Errorf("radio-browser hit: %+v", mp3)
	}
	aac := got[srv.URL+"/live.aac"]
	if !aac.Verified || aac.Name != "Test & AAC" || aac.Found != "rcast.net" || aac.Homepage != directory.URL+"/dir/1/test-aac" {
		t.Errorf("rcast hit: %+v", aac)
	}
	if gone := got[srv.URL+"/missing"]; gone.Verified || gone.Problem != "HTTP-hiba: 404" {
		t.Errorf("broken hit: %+v", gone)
	}
	if result.Candidates[len(result.Candidates)-1].URL != srv.URL+"/missing" {
		t.Errorf("broken hit should rank last: %+v", result.Candidates)
	}
	if len(result.Links) != 2 || result.Links[0].URL != "https://fmstream.org/index.php?s=Test+FM" {
		t.Errorf("manual links: %+v", result.Links)
	}

	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	defer failing.Close()
	finder.RadioBrowserURL = failing.URL
	result, err = finder.Search(context.Background(), "Test FM")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notes) != 1 || !strings.HasPrefix(result.Notes[0], "radio-browser") || len(result.Candidates) != 2 {
		t.Errorf("one failing directory: %+v", result)
	}
	if _, err := finder.Search(context.Background(), " x "); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("short query accepted: %v", err)
	}
}

func userAgentString() string { return userAgent }

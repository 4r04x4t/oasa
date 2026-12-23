package streamfind

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestExtractFindsStreamsAndSkipsNoise(t *testing.T) {
	page := `<html><head>
<link rel="stylesheet" href="/css/site.css"><script src="/js/jquery.min.js"></script>
<script src="/assets/radio-player.js"></script>
<meta property="og:image" content="https://radio.example/logo.png">
</head><body>
<audio controls><source src="/live/high.mp3" type="audio/mpeg"></audio>
<a href="https://www.facebook.com/radio">fb</a> <a href="/listen.pls">Winamp</a> <a href="/about.html">About</a>
<iframe src="https://player.example.net/embed?station=7"></iframe>
<iframe src="https://www.youtube.com/embed/x"></iframe>
<script>var cfg = {"streamUrl":"https:\/\/ice1.example.org:8000\/radio_aac","title":"x"};
var hls = 'https://cdn.example.org/hls/radio/playlist.m3u8';</script>
</body></html>`
	candidates, frames, scripts := extract(mustURL(t, "https://radio.example/index.html"), page)
	got := map[string]found{}
	for _, c := range candidates {
		got[c.URL] = c
	}
	for _, want := range []string{"https://radio.example/live/high.mp3", "https://radio.example/listen.pls",
		"https://ice1.example.org:8000/radio_aac", "https://cdn.example.org/hls/radio/playlist.m3u8"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing candidate %s; got %v", want, candidates)
		}
	}
	for _, unwanted := range []string{"https://radio.example/logo.png", "https://www.facebook.com/radio",
		"https://radio.example/about.html", "https://radio.example/css/site.css"} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("noise picked up as candidate: %s", unwanted)
		}
	}
	if got["https://radio.example/live/high.mp3"].From != "source tag" {
		t.Errorf("audio source tag not credited: %+v", got["https://radio.example/live/high.mp3"])
	}
	if candidates[0].URL != "https://radio.example/live/high.mp3" {
		t.Errorf("tagged audio source not ranked first: %v", candidates)
	}
	if len(frames) != 1 || frames[0] != "https://player.example.net/embed?station=7" {
		t.Errorf("frames: %v", frames)
	}
	if len(scripts) != 1 || scripts[0] != "https://radio.example/assets/radio-player.js" {
		t.Errorf("scripts: %v", scripts)
	}
}

func TestExtractRejectsUnsafeSchemes(t *testing.T) {
	candidates, _, _ := extract(mustURL(t, "https://radio.example/"),
		`<audio src="javascript:alert(1)"></audio><audio src="ftp://radio.example/live.mp3"></audio><audio src="https://user:pw@radio.example/live.mp3"></audio>`)
	if len(candidates) != 0 {
		t.Fatalf("unsafe URLs accepted: %v", candidates)
	}
}

func TestParsePlaylist(t *testing.T) {
	base := mustURL(t, "https://radio.example/tunein/listen.pls")
	pls := "[playlist]\nNumberOfEntries=2\nFile1=https://ice.example.org/live.mp3\nTitle1=Radio\nFile2=/backup.aac\nLength1=-1\nVersion=2\n"
	if got := parsePlaylist(base, pls); strings.Join(got, " ") != "https://ice.example.org/live.mp3 https://radio.example/backup.aac" {
		t.Fatalf("pls: %v", got)
	}
	m3u := "#EXTM3U\r\n#EXTINF:-1,Radio\r\nhttp://ice.example.org:8000/stream\r\n\r\nrelative/stream.ogg\r\n"
	if got := parsePlaylist(base, m3u); strings.Join(got, " ") != "http://ice.example.org:8000/stream https://radio.example/tunein/relative/stream.ogg" {
		t.Fatalf("m3u: %v", got)
	}
}

func TestHLSDetection(t *testing.T) {
	master := []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=64000,CODECS=\"mp4a.40.5\"\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=192000,CODECS=\"mp4a.40.2\"\nhigh.m3u8\n")
	if !isHLS(master) {
		t.Fatal("master playlist not detected")
	}
	if rate, codec := hlsInfo(master); rate != 192000 || codec != "mp4a.40.2" {
		t.Fatalf("hls info: %d %q", rate, codec)
	}
	if isHLS([]byte("#EXTM3U\n#EXTINF:-1,Radio\nhttp://x/stream\n")) {
		t.Fatal("plain M3U treated as HLS")
	}
}

func TestCheckURL(t *testing.T) {
	for _, raw := range []string{"ftp://x.example/a", "https://user@x.example/", "file:///etc/passwd", "https:///nohost", strings.Repeat("a", 3000)} {
		if _, err := checkURL(raw); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("accepted %q", raw)
		}
	}
	if u, err := checkURL(" https://x.example/live#frag "); err != nil || u.String() != "https://x.example/live" {
		t.Fatalf("valid URL: %v %v", u, err)
	}
}

func TestMetaTextIsNotALink(t *testing.T) {
	page := `<meta name="description" content="Radio Paradise streams highly curated music">
<meta name="keywords" content="radio, rock, progressive"><a href="radioparadise.com">x</a>
<meta property="og:audio" content="https://stream.example.org/live.mp3"><a href="live.aac">listen</a>`
	candidates, _, _ := extract(mustURL(t, "https://www.radio.example/"), page)
	var urls []string
	for _, c := range candidates {
		urls = append(urls, c.URL)
	}
	if strings.Join(urls, " ") != "https://stream.example.org/live.mp3 https://www.radio.example/live.aac" {
		t.Fatalf("candidates: %v", urls)
	}
}

func TestNameMatchesTitle(t *testing.T) {
	title := titleOf("<html><head><title>Petőfi Rádió | MédiaKlikk</title></head></html>")
	if nameMatch(title, "Petofi Radio") != 1 || nameMatch(title, "Kossuth Radio") != 0 || nameMatch(title, "") != 0 {
		t.Fatalf("title %q matching is wrong", title)
	}
	list := []Candidate{{URL: "a", Verified: true, Live: true, Kind: "audio", BitRate: 320000},
		{URL: "b", Verified: true, Live: true, Kind: "audio", BitRate: 192000, match: 1}}
	rank(list)
	if list[0].URL != "b" {
		t.Fatalf("matching stream should rank first: %+v", list)
	}
}

// M3U entries are addresses even when they contain "="; only PLS lines are
// key=value pairs.
func TestParsePlaylistKeepsM3UAddressesWithQuery(t *testing.T) {
	base := mustURL(t, "https://radio.example/listen.m3u")
	for body, want := range map[string]string{
		"#EXTM3U\n#EXTINF:-1,Radio\nhttps://ice.example.org/live?sid=1\n":                                       "https://ice.example.org/live?sid=1",
		"https://ice.example.org/live.mp3?token=abc&x=2\r\n":                                                    "https://ice.example.org/live.mp3?token=abc&x=2",
		"http://ice.example.org:8000/;stream.mp3?type=http\n":                                                   "http://ice.example.org:8000/;stream.mp3?type=http",
		"[playlist]\nNumberOfEntries=1\nFile1=https://ice.example.org/a?s=1\nTitle1=x\nLength1=-1\nVersion=2\n": "https://ice.example.org/a?s=1",
		"[playlist]\rFile1=https://ice.example.org/a?s=1\rTitle1=x\r":                                           "https://ice.example.org/a?s=1",
		"File1=https://ice.example.org/a?s=1\nTitle1=x\n":                                                       "https://ice.example.org/a?s=1",
	} {
		if got := strings.Join(parsePlaylist(base, body), " "); got != want {
			t.Errorf("%q: entries %q, want %q", body, got, want)
		}
	}
}

// Inline JSON written by server-side frameworks escapes "/" as \u002F and "&"
// as \u0026; the addresses are still in the page.
func TestExtractReadsUnicodeEscapedAddresses(t *testing.T) {
	base := mustURL(t, "https://radio.example/")
	for page, want := range map[string]string{
		`<script>window.__NUXT__={player:{stream:"https:\u002F\u002Fice.example.org\u002Flive"}}</script>`:     "https://ice.example.org/live",
		`<script>window.__NUXT__={player:{stream:"https:\u002f\u002fice.example.org\u002flive"}}</script>`:     "https://ice.example.org/live",
		`<script id="__NEXT_DATA__">{"streamUrl":"https://ice.example.org/live?sid=1\u0026token=ab"}</script>`: "https://ice.example.org/live?sid=1&token=ab",
		// An escaped & must not become an HTML entity with the parameter after it.
		`<script>{"streamUrl":"https://ice.example.org/live.mp3?lang=hu\u0026region=eu"}</script>`:      "https://ice.example.org/live.mp3?lang=hu&region=eu",
		`<script>{"streamUrl":"https://ice.example.org/live.mp3?token=ab\u0026timestamp=12"}</script>`:  "https://ice.example.org/live.mp3?token=ab&timestamp=12",
		`<script>{"streamUrl":"https://ice.example.org/live.mp3?lang=hu\u0026amp;region=eu"}</script>`:  "https://ice.example.org/live.mp3?lang=hu&region=eu",
		`<script>{"streamUrl":"https://ice.example.org/live.mp3?lang=hu\u0026#038;region=eu"}</script>`: "https://ice.example.org/live.mp3?lang=hu&region=eu",
	} {
		candidates, _, _ := extract(base, page)
		ok := false
		for _, c := range candidates {
			ok = ok || c.URL == want
		}
		if !ok {
			t.Errorf("%s: %s not found; candidates %+v", page, want, candidates)
		}
	}
}

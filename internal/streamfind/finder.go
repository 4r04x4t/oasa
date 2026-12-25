package streamfind

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/recorder"
)

const (
	pageLimit      = 2 << 20
	scriptLimit    = 1 << 20
	probeLimit     = 256 << 10
	probeWait      = 4 * time.Second
	maxFrames      = 3
	maxScripts     = 4
	parallelProbes = 6
	// pageBatch and searchBatch are how many addresses one request checks;
	// the rest are counted in Result.Unchecked and checked on request with
	// Options.Offset, so nothing is dropped silently.
	pageBatch   = 32
	searchBatch = 16
	// Fallback when a page yields no working stream: at most this many
	// linked player pages and further same-site scripts are read.
	maxPlayerPages  = 2
	maxOtherScripts = 3
	// maxUpgrades bounds the https checks of working http addresses.
	maxUpgrades = 4
)

// httpsPort is the port tried when an http stream is checked over https;
// "" means the default 443. Tests replace it.
var httpsPort = ""

// Candidate is a possible stream address and what was learned about it.
// Verified means the first bytes were read and recognized; it is not a
// guarantee that the stream stays online or is licensed for recording.
type Candidate struct {
	URL              string `json:"url"`
	Kind             string `json:"kind"`
	Found            string `json:"found"`
	Name             string `json:"name,omitempty"`
	Homepage         string `json:"homepage,omitempty"`
	Country          string `json:"country,omitempty"`
	Verified         bool   `json:"verified"`
	Live             bool   `json:"live"`
	Codec            string `json:"codec,omitempty"`
	Profile          string `json:"profile,omitempty"`
	BitRate          int64  `json:"bit_rate,omitempty"`
	Channels         int    `json:"channels,omitempty"`
	SampleRate       int    `json:"sample_rate,omitempty"`
	ContentType      string `json:"content_type,omitempty"`
	DirectoryCodec   string `json:"directory_codec,omitempty"`
	DirectoryBitRate int64  `json:"directory_bit_rate,omitempty"`
	Problem          string `json:"problem,omitempty"`
	// Label is a name derived from the address when the stream has none.
	Label string `json:"label,omitempty"`
	// Group is the channel or station the candidate belongs to, so bit rate
	// variants of one channel are shown together. A directory that knows
	// the channel may set it; otherwise it is derived from the name.
	Group string `json:"group,omitempty"`
	// Container is set when it differs from the codec: "ogg" or "hls".
	Container string `json:"container,omitempty"`
	// Metadata says where track titles were found (Metadata* constants);
	// MetadataSample is one title read during the check.
	Metadata       string    `json:"metadata,omitempty"`
	MetadataSample string    `json:"metadata_sample,omitempty"`
	Variants       []Variant `json:"variants,omitempty"`
	// Alternates are other addresses of the same mount (http/https, other
	// ports) that were folded into this candidate.
	Alternates []string `json:"alternates,omitempty"`
	// SameSite is true when the stream is served from the domain of the
	// station's web site (the scanned page or the directory's homepage).
	SameSite    bool `json:"same_site,omitempty"`
	score       int
	match       int
	relevance   int
	countryCode string
	language    string
	// body keeps a JSON reply for the fallback scan of status data.
	body []byte
	// Directory holds per-channel details from a directory that lists
	// several channels per station (onlinestream.live).
	Directory *DirectoryInfo `json:"directory,omitempty"`
	// StreamServer is "icecast" or "shoutcast" when the stream's server
	// software is known (icecast-observer: "Show all mounts on this server").
	StreamServer string `json:"stream_server,omitempty"`
}

// Link is a directory page the operator can open in their own browser.
type Link struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Result is what a page scan or directory search found.
type Result struct {
	Candidates []Candidate `json:"candidates"`
	Links      []Link      `json:"links,omitempty"`
	Notes      []string    `json:"notes,omitempty"`
	// Unchecked is how many further addresses were found but not checked;
	// a request with Options.Offset = NextOffset checks the next batch.
	Unchecked  int `json:"unchecked,omitempty"`
	NextOffset int `json:"next_offset,omitempty"`
	// Query is the name searched for when it differs from the input, for
	// example when a web address was given.
	Query string `json:"query,omitempty"`
	// Hint is the station site whose hits were ranked first in a directory
	// search, when a site hint applied.
	Hint string `json:"hint,omitempty"`
}

// Finder scans station pages and queries directories.
type Finder struct {
	Fetcher     *Fetcher
	FFprobe     string
	Directories []string
	// Base URLs of the directory services; tests replace them.
	RadioBrowserURL string
	RcastURL        string
	// OnlinestreamURL is the onlinestream.live base URL; tests replace it.
	OnlinestreamURL string
	// OnlinestreamUserAgent overrides the User-Agent sent to
	// onlinestream.live; "" means the finder's default.
	OnlinestreamUserAgent string
	onlinestream          onlinestreamCache
	// Parallel is how many candidates are probed at once; 0 means 6. A
	// directory search with more hits than one batch probes twice as many.
	Parallel int
}

// NewFinder returns a finder using the public directory services.
func NewFinder(fetcher *Fetcher, ffprobe string, directories []string) *Finder {
	return &Finder{Fetcher: fetcher, FFprobe: ffprobe, Directories: directories,
		RadioBrowserURL: "https://all.api.radio-browser.info", RcastURL: "https://www.rcast.net",
		OnlinestreamURL: "https://onlinestream.live"}
}

func cleanText(value string, limit int) string {
	value = latin1(value)
	value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return r < 32 || r == 127 || r == ' ' }), " ")
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit])
	}
	return value
}

// Options are per-request settings of a page scan or directory search.
type Options struct {
	// UserAgent is sent to the station page, its frames and scripts and to
	// every candidate stream; "" means the fetcher's default. Directory API
	// requests never use it.
	UserAgent string
	// Offset skips the addresses already checked by an earlier request.
	Offset int
	// Hint is the station's web page, if known; a directory search ranks
	// hits on that site, country and language first.
	Hint string
}

// audioReply reports a reply that is audio rather than a web page: an audio
// type, the headers of a streaming server, or binary data without a type of
// its own.
func audioReply(resp *response) bool {
	for _, key := range []string{"icy-name", "icy-br", "icy-metaint"} {
		if resp.Header.Get(key) != "" {
			return true
		}
	}
	return isAudioType(resp.ContentType) || resp.ContentType == "application/octet-stream" && bytes.IndexByte(resp.Body, 0) >= 0
}

// FromPage scans a station web page, its frames and player scripts. When
// the page itself yields no working stream, it also reads, one level deep,
// the web player or "Listen" pages it links to, further scripts of the same
// site and the JSON status replies found on the page. Every request goes
// through the same address checks.
func (f *Finder) FromPage(ctx context.Context, pageURL string, opts Options) (Result, error) {
	ua := opts.UserAgent
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	base, err := checkURL(pageURL)
	if err != nil {
		return Result{}, err
	}
	resp, err := f.Fetcher.get(ctx, base.String(), ua, pageLimit, 15*time.Second,
		"text/html,application/xhtml+xml,audio/*,application/vnd.apple.mpegurl;q=0.9,*/*;q=0.5")
	if err != nil {
		return Result{}, err
	}
	// The address may already be a stream or playlist.
	if !strings.Contains(resp.ContentType, "html") && (audioReply(resp) ||
		strings.Contains(resp.ContentType, "mpegurl") || isHLS(resp.Body) || looksLikePlaylist(resp.ContentType, resp.Body, resp.URL)) {
		list := f.verifyAll(ctx, []found{{URL: base.String(), From: "given address", Score: 10}}, "", ua)
		return Result{Candidates: f.finish(ctx, list, siteHint{}, ua)}, nil
	}
	page := string(resp.Body)
	scan := extractPage(resp.URL, page)
	candidates := scan.candidates
	title := titleOf(page)
	hint := hintFromURL(resp.URL, scan.lang)
	scripts := scan.scripts
	apis := scan.apis
	for i, frame := range scan.frames {
		if i >= maxFrames {
			break
		}
		frameResp, err := f.Fetcher.get(ctx, frame, ua, pageLimit, 10*time.Second, "text/html,*/*;q=0.5")
		if err != nil {
			continue
		}
		more := extractPage(frameResp.URL, string(frameResp.Body))
		candidates = mergeFound(candidates, more.candidates, "embedded player")
		scripts = append(scripts, more.scripts...)
		apis = appendAll(apis, more.apis)
	}
	for i, script := range scripts {
		if i >= maxScripts {
			break
		}
		scriptResp, err := f.Fetcher.get(ctx, script, ua, scriptLimit, 10*time.Second, "*/*")
		if err != nil {
			continue
		}
		more := extractPage(scriptResp.URL, string(scriptResp.Body))
		candidates = mergeFound(candidates, more.candidates, "player script")
		apis = appendAll(apis, more.apis)
	}
	offset := max(opts.Offset, 0)
	batch, unchecked := window(candidates, offset, pageBatch)
	verified := f.verifyAll(ctx, batch, title, ua)
	if offset == 0 && !working(verified) {
		scan.apis = apis
		verified = append(verified, f.fallback(ctx, scan, verified, title, ua)...)
	}
	result := Result{Candidates: f.finish(ctx, verified, hint, ua), Unchecked: unchecked}
	if unchecked > 0 {
		result.NextOffset = offset + len(batch)
	}
	// A later batch (offset > 0) says nothing about the page as a whole:
	// earlier batches may have found working streams.
	if offset == 0 && !working(result.Candidates) {
		result.Notes = append(result.Notes, "No working stream address was found on the page or on the player pages it links to. Addresses that the page loads later with JavaScript cannot be seen; try the directories.")
	}
	return result, nil
}

// window returns the batch of list starting at offset and how many remain
// after it.
func window(list []found, offset, size int) ([]found, int) {
	if offset >= len(list) {
		return nil, 0
	}
	end := min(offset+size, len(list))
	return list[offset:end], len(list) - end
}

func working(list []Candidate) bool {
	for _, c := range list {
		if c.Verified && (c.Kind == "audio" || c.Kind == "hls") {
			return true
		}
	}
	return false
}

// fallback checks what the page points to when it has no working stream
// itself: linked player pages, further same-site scripts, station API
// addresses built from script settings, and the JSON status replies read
// so far. JSON replies found by this pass are read once more. It is bounded
// by maxPlayerPages, maxOtherScripts, maxAPIs and pageBatch per pass.
func (f *Finder) fallback(ctx context.Context, scan pageScan, checked []Candidate, title, ua string) []Candidate {
	var more []found
	apis := scan.apis
	kinds := map[string]string{}
	for _, c := range checked {
		kinds[c.URL] = c.Kind
	}
	followed := 0
	for _, link := range scan.players {
		// A link that was checked as a stream candidate is followed only
		// when it answered with a web page.
		if kind, ok := kinds[link]; ok && kind != "page" {
			continue
		}
		if followed >= maxPlayerPages {
			break
		}
		followed++
		resp, err := f.Fetcher.get(ctx, link, ua, pageLimit, 10*time.Second, "text/html,*/*;q=0.5")
		if err != nil || !strings.Contains(resp.ContentType, "html") {
			continue
		}
		player := extractPage(resp.URL, string(resp.Body))
		more = mergeFound(more, player.candidates, "player page")
		apis = appendAll(apis, player.apis)
		for j, script := range player.scripts {
			if j >= 2 {
				break
			}
			if scriptResp, err := f.Fetcher.get(ctx, script, ua, scriptLimit, 10*time.Second, "*/*"); err == nil {
				found := extractPage(scriptResp.URL, string(scriptResp.Body))
				more = mergeFound(more, found.candidates, "player script")
				apis = appendAll(apis, found.apis)
			}
		}
	}
	for i, script := range scan.otherScripts {
		if i >= maxOtherScripts {
			break
		}
		if resp, err := f.Fetcher.get(ctx, script, ua, scriptLimit, 10*time.Second, "*/*"); err == nil {
			found := extractPage(resp.URL, string(resp.Body))
			more = mergeFound(more, found.candidates, "site script")
			apis = appendAll(apis, found.apis)
		}
	}
	var api []found
	for i, address := range apis {
		if i >= maxAPIs {
			break
		}
		api = append(api, found{URL: address, Score: 2})
	}
	more = mergeFound(more, api, "site script")
	more = mergeFound(more, statusData(checked), "status data")
	done := map[string]bool{}
	for _, c := range checked {
		done[c.URL] = true
	}
	out := f.verifyAll(ctx, fresh(more, done, pageBatch), title, ua)
	if working(out) {
		return out
	}
	// The API replies just read may list the streams.
	for _, c := range out {
		done[c.URL] = true
	}
	return append(out, f.verifyAll(ctx, fresh(statusData(out), done, pageBatch), title, ua)...)
}

// statusData returns the addresses named in the JSON replies of checked
// candidates.
func statusData(checked []Candidate) []found {
	var more []found
	for _, c := range checked {
		if c.Kind == "metadata" && len(c.body) > 0 {
			if u, err := url.Parse(c.URL); err == nil {
				found, _, _ := extract(u, string(c.body))
				more = mergeFound(more, found, "status data")
			}
		}
	}
	return more
}

// fresh returns at most limit items that are not done yet.
func fresh(list []found, done map[string]bool, limit int) []found {
	var out []found
	for _, item := range list {
		if !done[item.URL] && len(out) < limit {
			out = append(out, item)
		}
	}
	return out
}

func appendAll(list, more []string) []string {
	for _, value := range more {
		list = appendUnique(list, value)
	}
	return list
}

func mergeFound(list, more []found, from string) []found {
	seen := make(map[string]bool, len(list))
	for _, item := range list {
		seen[item.URL] = true
	}
	for _, item := range more {
		if !seen[item.URL] {
			seen[item.URL] = true
			item.From = from
			list = append(list, item)
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Score > list[j].Score })
	return list
}

// verifyAll probes candidates in parallel and orders the result.
// A stream whose name shares words with the page title ranks first among
// otherwise equal streams, so a broadcaster page listing several channels
// offers its own channel on top.
func (f *Finder) verifyAll(ctx context.Context, list []found, title, ua string) []Candidate {
	ctx = probeContext(ctx)
	results := make([][]Candidate, len(list))
	sem := make(chan struct{}, f.parallel())
	var wg sync.WaitGroup
	for i, item := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = f.verify(ctx, item, true, ua)
		}()
	}
	wg.Wait()
	var out []Candidate
	seen := map[string]bool{}
	for _, group := range results {
		for _, c := range group {
			if !seen[c.URL] {
				seen[c.URL] = true
				c.match = nameMatch(title, c.Name)
				out = append(out, c)
			}
		}
	}
	rank(out)
	return out
}

// finish folds duplicate addresses, prefers working https addresses, marks
// streams on the station's own domain, groups channels and ranks the list.
func (f *Finder) finish(ctx context.Context, list []Candidate, hint siteHint, ua string) []Candidate {
	rank(list)
	list = foldDuplicates(list)
	f.upgradeHTTPS(ctx, list, ua)
	for i := range list {
		c := &list[i]
		c.body = nil
		site := siteOf(hostOf(c.URL))
		c.SameSite = c.Kind != "metadata" && ((hint.site != "" && site == hint.site) ||
			(c.Homepage != "" && site == siteOf(strings.TrimPrefix(hostOf(c.Homepage), "www."))))
	}
	assignGroups(list)
	rank(list)
	if list == nil {
		list = []Candidate{}
	}
	return list
}

// upgradeHTTPS checks whether working http streams are also served over
// https, on the same port or the default one, and then offers the https
// address with the http one as an alternate. Only a few are checked, with a
// short read. A different port may serve a different channel, so a move
// from a non-default http port to another https port is accepted only when
// the https reply probes as the same audio format, as sameMount requires;
// HLS is not moved to another port.
func (f *Finder) upgradeHTTPS(ctx context.Context, list []Candidate, ua string) {
	var wg sync.WaitGroup
	checked := 0
	for i := range list {
		c := &list[i]
		if checked >= maxUpgrades || !c.Verified || !strings.HasPrefix(c.URL, "http:") || (c.Kind != "audio" && c.Kind != "hls") {
			continue
		}
		hasHTTPS := false
		for _, alt := range c.Alternates {
			hasHTTPS = hasHTTPS || strings.HasPrefix(alt, "https:")
		}
		if hasHTTPS {
			continue
		}
		checked++
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic()
			u, err := url.Parse(c.URL)
			if err != nil {
				return
			}
			var tries []string
			if port := u.Port(); port != "" && port != "80" {
				tries = append(tries, port)
			}
			tries = append(tries, httpsPort)
			for _, port := range tries {
				secure := *u
				secure.Scheme, secure.Host = "https", u.Hostname()
				if port != "" && port != "443" {
					secure.Host = net.JoinHostPort(u.Hostname(), port)
				}
				resp, err := f.Fetcher.get(ctx, secure.String(), ua, 16<<10, 3*time.Second,
					"audio/*,application/vnd.apple.mpegurl;q=0.9,*/*;q=0.5")
				if err != nil || resp.ContentType != c.ContentType || len(resp.Body) == 0 {
					continue
				}
				if c.Kind == "hls" && !isHLS(resp.Body) {
					continue
				}
				httpPort := effectivePort(u)
				if port != httpPort && !(httpPort == "80" && (port == "" || port == "443")) {
					if c.Kind != "audio" {
						continue
					}
					info, err := f.probeBytes(ctx, resp.Body)
					if err != nil || info.Codec != c.Codec || info.SampleRate != c.SampleRate || info.Channels != c.Channels ||
						!closeRate(info.BitRate, c.BitRate) {
						continue
					}
				}
				c.Alternates = appendUnique(c.Alternates, c.URL)
				c.URL = secure.String()
				return
			}
		}()
	}
	wg.Wait()
}

func rank(list []Candidate) {
	weight := func(c Candidate) int {
		switch {
		case c.Verified && c.Live && (c.Kind == "audio" || c.Kind == "hls"):
			return 3
		case c.Verified:
			return 2
		case c.Problem == "":
			return 1
		}
		return 0
	}
	titles := func(c Candidate) int {
		switch c.Metadata {
		case MetadataICY, MetadataOgg, MetadataHLSDateRange, MetadataHLSID3:
			return 2
		case MetadataICYUnknown:
			return 1
		}
		return 0
	}
	sort.SliceStable(list, func(i, j int) bool {
		if wi, wj := weight(list[i]), weight(list[j]); wi != wj {
			return wi > wj
		}
		if list[i].match != list[j].match {
			return list[i].match > list[j].match
		}
		if list[i].relevance != list[j].relevance {
			return list[i].relevance > list[j].relevance
		}
		if ti, tj := titles(list[i]), titles(list[j]); ti != tj {
			return ti > tj
		}
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].BitRate > list[j].BitRate
	})
}

// looksJSON reports a reply that is JSON data rather than audio.
func looksJSON(contentType string, body []byte) bool {
	if strings.Contains(contentType, "json") {
		return true
	}
	if strings.HasPrefix(contentType, "audio/") || strings.HasPrefix(contentType, "video/") {
		return false
	}
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	return len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed)
}

// verify reads the first bytes of a candidate. Playlists are expanded one
// level; their entries are verified instead of the playlist itself. ICY
// metadata is requested, so the first StreamTitle can be sampled; the audio
// is separated from it before ffprobe reads it.
func (f *Finder) verify(ctx context.Context, item found, expand bool, ua string) []Candidate {
	c := Candidate{URL: item.URL, Found: item.From, Kind: "unknown", score: item.Score}
	resp, err := f.Fetcher.getWithHeader(ctx, item.URL, ua, probeLimit, probeWait,
		"audio/*,application/vnd.apple.mpegurl,audio/x-mpegurl,audio/x-scpls;q=0.9,*/*;q=0.5", http.Header{"Icy-Metadata": {"1"}})
	if err != nil {
		c.Problem = describeError(err)
		return []Candidate{c}
	}
	c.ContentType = resp.ContentType
	c.StreamServer = StreamServerKind(resp.Header)
	if name := resp.Header.Get("icy-name"); name != "" {
		c.Name = cleanText(name, 200)
	}
	switch {
	case isHLS(resp.Body):
		c.Kind, c.Verified, c.Container = "hls", true, "hls"
		c.Live = !bytes.Contains(resp.Body, []byte("#EXT-X-ENDLIST"))
		playlist := parseHLS(resp.URL, resp.Body)
		if len(playlist.Variants) > 0 {
			c.Variants = playlist.Variants
			c.BitRate, c.Codec = playlist.Variants[0].BitRate, playlist.Variants[0].Codecs
		}
		if c.Name == "" {
			c.Name = playlist.Name
		}
		if !c.Live {
			c.Problem = "Ended HLS playlist (not a live stream)"
			return []Candidate{c}
		}
		c.Metadata = f.hlsTitles(ctx, playlist, ua)
		return []Candidate{c}
	case looksLikePlaylist(resp.ContentType, resp.Body, resp.URL) && resp.ContentType != "audio/mpeg":
		c.Kind = "playlist"
		entries := parsePlaylist(resp.URL, string(resp.Body))
		if !expand || len(entries) == 0 {
			c.Problem = "Playlist without a valid entry"
			return []Candidate{c}
		}
		var out []Candidate
		for i, entry := range entries {
			if i >= 3 {
				break
			}
			for _, sub := range f.verify(ctx, found{URL: entry, From: "playlist", Score: item.Score}, false, ua) {
				if sub.Name == "" {
					sub.Name = c.Name
				}
				out = append(out, sub)
			}
		}
		return out
	case strings.Contains(resp.ContentType, "html"):
		c.Kind, c.Problem = "page", "Web page, not an audio stream"
		return []Candidate{c}
	case looksJSON(resp.ContentType, resp.Body):
		// A now-playing or station API: useful to know, but not audio.
		c.Kind = "metadata"
		if !resp.Truncated {
			c.body = resp.Body
		}
		return []Candidate{c}
	}
	data := resp.Body
	interval := icyInterval(resp.Header.Get("icy-metaint"))
	if interval > 0 {
		var titles []string
		data, titles = splitICY(data, interval)
		c.Metadata, c.MetadataSample = icyMetadata(titles, c.Name)
	}
	info, err := f.probeBytes(ctx, data)
	if err != nil {
		c.Problem = "No audio recognized in the first bytes"
		c.Metadata, c.MetadataSample = "", ""
		return []Candidate{c}
	}
	c.Kind, c.Verified = "audio", true
	c.Codec, c.Profile, c.BitRate, c.Channels, c.SampleRate = info.Codec, info.Profile, info.BitRate, info.Channels, info.SampleRate
	if strings.Contains(resp.ContentType, "ogg") || bytes.HasPrefix(data, []byte("OggS")) {
		c.Container = "ogg"
		if interval == 0 {
			c.Metadata = MetadataNone
			if sample, ok := oggComment(data); ok {
				c.Metadata, c.MetadataSample = MetadataOgg, sample
			}
		}
	}
	if c.Metadata == "" {
		c.Metadata = MetadataNone
	}
	icy := interval > 0
	for _, key := range []string{"Icy-Br", "Icy-Name"} {
		if _, ok := resp.Header[key]; ok {
			icy = true
		}
	}
	c.Live = icy || resp.Length < 0 || resp.Length > 512<<20
	if !c.Live {
		c.Problem = "Finite audio file, not a live stream"
	}
	return []Candidate{c}
}

// probeBytes runs ffprobe on downloaded bytes only; network and file
// protocols are disabled so a crafted stream cannot make ffprobe fetch
// anything itself.
func (f *Finder) probeBytes(ctx context.Context, data []byte) (recorder.SourceInfo, error) {
	if len(data) < 512 {
		return recorder.SourceInfo{}, errors.New("too little data")
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, f.FFprobe, "-v", "error", "-protocol_whitelist", "pipe",
		"-select_streams", "a:0", "-show_entries", "stream=codec_name,profile,bit_rate,channels,sample_rate:format=bit_rate",
		"-of", "json", "-i", "pipe:0")
	cmd.Stdin = bytes.NewReader(data)
	output, err := cmd.Output()
	if err != nil {
		return recorder.SourceInfo{}, err
	}
	return recorder.ParseProbe(output)
}

func describeError(err error) string {
	switch {
	case errors.Is(err, ErrBlockedAddress):
		return "Local or private network address; not checked, for security"
	case errors.Is(err, context.DeadlineExceeded):
		return "Timed out"
	case errors.Is(err, errDirectoryFormat):
		return "directory format not recognised"
	}
	text := err.Error()
	if strings.HasPrefix(text, "HTTP status ") {
		return "HTTP error: " + strings.TrimPrefix(text, "HTTP status ")
	}
	return "Not reachable"
}

// Search queries the enabled directories by station name and verifies the
// most relevant hits. The query is sent to those third-party services. A web
// address or domain as query is searched by the name its page gives (or the
// domain name), and hits on that site, country and language rank first.
func (f *Finder) Search(ctx context.Context, query string, opts Options) (Result, error) {
	address := cleanText(query, 2048)
	query = cleanText(query, 100)
	if utf8.RuneCountInString(query) < 2 {
		return Result{}, fmt.Errorf("%w: query is too short", ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var hint siteHint
	if opts.Hint != "" {
		if u, err := checkURL(opts.Hint); err == nil {
			hint = hintFromURL(u, "")
		}
	}
	searched := query
	fromDomain := false
	if site, ok := looksLikeDomain(address); ok {
		searched, hint = f.nameOfSite(ctx, site, opts.UserAgent)
		fromDomain = true
	}
	var (
		mu    sync.Mutex
		hits  = map[string][]Candidate{}
		notes []string
		wg    sync.WaitGroup
	)
	for _, name := range f.Directories {
		search, ok := map[string]func(context.Context, string) ([]Candidate, error){
			"radio-browser": f.searchRadioBrowser, "rcast": f.searchRcast, "onlinestream": f.searchOnlinestream}[name]
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic()
			found, err := search(ctx, searched)
			mu.Lock()
			defer mu.Unlock()
			if partial := (*partialError)(nil); errors.As(err, &partial) {
				notes = append(notes, name+": "+partial.Error())
				hits[name] = found
				return
			}
			if err != nil {
				notes = append(notes, fmt.Sprintf("%s: search failed (%s)", name, describeError(err)))
				return
			}
			hits[name] = found
		}()
	}
	wg.Wait()
	// A hint passed by the client (the page scanned last) applies only when
	// the search is about that site: the name resembles its domain, or a
	// directory lists a hit on it. A search for another station is not
	// ranked by an unrelated site's country and language.
	if hint.site != "" && !fromDomain && !hintApplies(hint, searched, hits) {
		hint = siteHint{}
	}
	// Interleave directories, so equally relevant hits alternate, then rank
	// by relevance to the name and the site hint.
	var merged []Candidate
	seen := map[string]int{}
	for i := 0; ; i++ {
		added := false
		for _, name := range f.Directories {
			if name == "onlinestream" {
				continue // its channels are added below, grouped by station
			}
			if i < len(hits[name]) {
				added = true
				c := hits[name][i]
				if index, ok := seen[c.URL]; ok {
					// Keep what a later directory knows about the same address,
					// such as the channel group.
					kept := &merged[index]
					kept.Group = firstNonEmpty(kept.Group, c.Group)
					kept.Homepage = firstNonEmpty(kept.Homepage, c.Homepage)
					kept.Country = firstNonEmpty(kept.Country, c.Country)
					continue
				}
				seen[c.URL] = len(merged)
				c.relevance = relevance(searched, hint, c)
				merged = append(merged, c)
			}
		}
		if !added {
			break
		}
	}
	// A multi-channel directory's channels come after the other hits (a
	// stream already found keeps its entry and gains the channel details);
	// they are ranked by relevance like every other hit.
	before := len(merged)
	merged = mergeChannelHits(merged, hits["onlinestream"])
	for i := before; i < len(merged); i++ {
		merged[i].relevance = relevance(searched, hint, merged[i])
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].relevance > merged[j].relevance })
	merged = dropUnrelated(merged, searched, hint)
	offset := max(opts.Offset, 0)
	var batch []Candidate
	unchecked := 0
	if offset < len(merged) {
		end := min(offset+searchBatch, len(merged))
		batch, unchecked = merged[offset:end], len(merged)-end
	}
	// Channels of one directory station stay together, in channel order.
	candidates := groupByStation(f.finish(ctx, f.verifyHits(ctx, batch, opts.UserAgent), hint, opts.UserAgent))
	sort.Strings(notes)
	result := Result{Candidates: candidates, Links: ManualLinks(searched), Notes: notes, Unchecked: unchecked}
	if unchecked > 0 {
		result.NextOffset = offset + len(batch)
	}
	if searched != query {
		result.Query = searched
	}
	result.Hint = hint.site
	return result, nil
}

// hintApplies reports whether a site hint is about the searched station:
// the searched name and the site's domain name contain one another, or a
// directory hit is on that site.
func hintApplies(hint siteHint, searched string, hits map[string][]Candidate) bool {
	domain, name := groupKey(strings.Split(hint.site, ".")[0]), groupKey(searched)
	if len(domain) >= 3 && len(name) >= 3 && (strings.Contains(domain, name) || strings.Contains(name, domain)) {
		return true
	}
	for _, list := range hits {
		for _, c := range list {
			if siteOf(hostOf(c.URL)) == hint.site || (c.Homepage != "" && siteOf(strings.TrimPrefix(hostOf(c.Homepage), "www.")) == hint.site) {
				return true
			}
		}
	}
	return false
}

// dropUnrelated removes hits that share no distinctive word with the
// searched name and are not on the hinted site, but only when enough
// related hits remain; directories match loosely and fill their pages.
func dropUnrelated(list []Candidate, searched string, hint siteHint) []Candidate {
	wanted := words(searched)
	if len(wanted) == 0 {
		return list
	}
	related := func(c Candidate) bool {
		if hint.site != "" && (siteOf(hostOf(c.URL)) == hint.site || siteOf(strings.TrimPrefix(hostOf(c.Homepage), "www.")) == hint.site) {
			return true
		}
		have := map[string]bool{}
		for _, word := range tokens(c.Name) {
			have[word] = true
		}
		for _, word := range wanted {
			if have[word] {
				return true
			}
		}
		// "KissFM" for "Kiss FM": compare without spaces too.
		return strings.Contains(strings.Join(tokens(c.Name), ""), strings.Join(tokens(searched), ""))
	}
	var keep, rest []Candidate
	for _, c := range list {
		if related(c) {
			keep = append(keep, c)
		} else {
			rest = append(rest, c)
		}
	}
	if len(keep) >= 8 {
		return keep
	}
	return append(keep, rest...)
}

var titleSeparator = regexp.MustCompile(`\s+[|–—:-]+\s+|\s*\|\s*`)

// nameOfSite reads a station's home page to name a directory search after
// it: the part of the page title that resembles the domain, else the
// domain's own name. The page's language and domain become the site hint.
func (f *Finder) nameOfSite(ctx context.Context, site *url.URL, ua string) (string, siteHint) {
	name := nameFromDomain(site)
	resp, err := f.Fetcher.get(ctx, site.String(), ua, pageLimit, 10*time.Second, "text/html,*/*;q=0.5")
	if err != nil || !strings.Contains(resp.ContentType, "html") {
		return name, hintFromURL(site, "")
	}
	page := string(resp.Body)
	hint := hintFromURL(resp.URL, extractPage(resp.URL, page).lang)
	parts := titleSeparator.Split(titleOf(page), -1)
	domain := groupKey(name)
	for _, part := range parts {
		key := groupKey(part)
		if key != "" && domain != "" && (strings.Contains(key, domain) || strings.Contains(domain, key)) {
			return cleanText(part, 100), hint
		}
	}
	if len(parts) > 0 && utf8.RuneCountInString(strings.TrimSpace(parts[0])) >= 2 && len(words(parts[0])) > 0 {
		return cleanText(parts[0], 100), hint
	}
	return name, hint
}

// verifyHits probes directory hits while keeping the directory's own data.
// Hits are probed in list order by a pool of workers; a list longer than one
// search batch gets twice the parallelism.
func (f *Finder) verifyHits(ctx context.Context, hits []Candidate, ua string) []Candidate {
	ctx = probeContext(ctx)
	out := make([][]Candidate, len(hits))
	next := make(chan int, len(hits))
	for i := range hits {
		next <- i
	}
	close(next)
	workers := f.parallel()
	if len(hits) > searchBatch {
		workers *= 2
	}
	var wg sync.WaitGroup
	for range min(workers, len(hits)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic()
			for i := range next {
				func() {
					defer logPanic()
					out[i] = f.verifyHit(ctx, hits[i], len(hits)-i, ua)
				}()
			}
		}()
	}
	wg.Wait()
	var flat []Candidate
	seen := map[string]bool{}
	for _, group := range out {
		for _, c := range group {
			if !seen[c.URL] {
				seen[c.URL] = true
				flat = append(flat, c)
			}
		}
	}
	return flat
}

// verifyHit probes one directory hit and keeps the directory's own data.
func (f *Finder) verifyHit(ctx context.Context, hit Candidate, score int, ua string) []Candidate {
	group := f.verify(ctx, found{URL: hit.URL, From: hit.Found, Score: score}, true, ua)
	for j := range group {
		group[j].Name = hit.Name
		group[j].Homepage, group[j].Country = hit.Homepage, hit.Country
		group[j].DirectoryCodec, group[j].DirectoryBitRate = hit.DirectoryCodec, hit.DirectoryBitRate
		group[j].Group, group[j].Directory = hit.Group, hit.Directory
		group[j].relevance, group[j].countryCode, group[j].language = hit.relevance, hit.countryCode, hit.language
	}
	return group
}

// ManualLinks are directories opened in the operator's own browser; the
// archiver does not read them.
func ManualLinks(query string) []Link {
	return []Link{
		{Name: "FMSTREAM search", URL: "https://fmstream.org/index.php?s=" + url.QueryEscape(query)},
		{Name: "Streaming Radio Directories (list of directories)", URL: "https://mw.rat.bz/srd/"},
	}
}

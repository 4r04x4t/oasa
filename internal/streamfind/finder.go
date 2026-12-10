package streamfind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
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
	maxVerified    = 12
	parallelProbes = 4
)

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
	score            int
	match            int

	// Directory holds per-channel details from a directory that lists
	// several channels per station (onlinestream.live).
	Directory *DirectoryInfo `json:"directory,omitempty"`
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
}

// NewFinder returns a finder using the public directory services.
func NewFinder(fetcher *Fetcher, ffprobe string, directories []string) *Finder {
	return &Finder{Fetcher: fetcher, FFprobe: ffprobe, Directories: directories,
		RadioBrowserURL: "https://all.api.radio-browser.info", RcastURL: "https://www.rcast.net",
		OnlinestreamURL: "https://onlinestream.live"}
}

func cleanText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "")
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
}

// FromPage scans a station web page, its frames and player scripts.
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
	if !strings.Contains(resp.ContentType, "html") && (strings.HasPrefix(resp.ContentType, "audio/") ||
		strings.Contains(resp.ContentType, "mpegurl") || isHLS(resp.Body) || looksLikePlaylist(resp.ContentType, resp.Body, resp.URL)) {
		return Result{Candidates: f.verifyAll(ctx, []found{{URL: base.String(), From: "given address", Score: 10}}, "", ua)}, nil
	}
	candidates, frames, scripts := extract(resp.URL, string(resp.Body))
	title := titleOf(string(resp.Body))
	var notes []string
	for i, frame := range frames {
		if i >= maxFrames {
			break
		}
		frameResp, err := f.Fetcher.get(ctx, frame, ua, pageLimit, 10*time.Second, "text/html,*/*;q=0.5")
		if err != nil {
			continue
		}
		more, _, moreScripts := extract(frameResp.URL, string(frameResp.Body))
		candidates = mergeFound(candidates, more, "embedded player")
		scripts = append(scripts, moreScripts...)
	}
	for i, script := range scripts {
		if i >= maxScripts {
			break
		}
		scriptResp, err := f.Fetcher.get(ctx, script, ua, scriptLimit, 10*time.Second, "*/*")
		if err != nil {
			continue
		}
		more, _, _ := extract(scriptResp.URL, string(scriptResp.Body))
		candidates = mergeFound(candidates, more, "player script")
	}
	verified := f.verifyAll(ctx, candidates, title, ua)
	working := false
	for _, c := range verified {
		working = working || c.Verified
	}
	if !working {
		notes = append(notes, "No working stream address was found on the page. This finder cannot see addresses loaded later by JavaScript; try the directories.")
	}
	return Result{Candidates: verified, Notes: notes}, nil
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

// verifyAll probes the best candidates in parallel and orders the result.
// A stream whose name shares words with the page title ranks first among
// otherwise equal streams, so a broadcaster page listing several channels
// offers its own channel on top.
func (f *Finder) verifyAll(ctx context.Context, list []found, title, ua string) []Candidate {
	if len(list) > maxVerified {
		list = list[:maxVerified]
	}
	results := make([][]Candidate, len(list))
	sem := make(chan struct{}, parallelProbes)
	var wg sync.WaitGroup
	for i, item := range list {
		wg.Add(1)
		go func() {
			defer wg.Done()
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
	if out == nil {
		out = []Candidate{}
	}
	return out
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
	sort.SliceStable(list, func(i, j int) bool {
		if wi, wj := weight(list[i]), weight(list[j]); wi != wj {
			return wi > wj
		}
		if list[i].match != list[j].match {
			return list[i].match > list[j].match
		}
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].BitRate > list[j].BitRate
	})
}

// verify reads the first bytes of a candidate. Playlists are expanded one
// level; their entries are verified instead of the playlist itself.
func (f *Finder) verify(ctx context.Context, item found, expand bool, ua string) []Candidate {
	c := Candidate{URL: item.URL, Found: item.From, Kind: "unknown", score: item.Score}
	resp, err := f.Fetcher.get(ctx, item.URL, ua, probeLimit, probeWait,
		"audio/*,application/vnd.apple.mpegurl,audio/x-mpegurl,audio/x-scpls;q=0.9,*/*;q=0.5")
	if err != nil {
		c.Problem = describeError(err)
		return []Candidate{c}
	}
	c.ContentType = resp.ContentType
	if name := resp.Header.Get("icy-name"); name != "" {
		c.Name = cleanText(name, 200)
	}
	switch {
	case isHLS(resp.Body):
		c.Kind, c.Verified = "hls", true
		c.Live = !bytes.Contains(resp.Body, []byte("#EXT-X-ENDLIST"))
		c.BitRate, c.Codec = hlsInfo(resp.Body)
		c.Codec = cleanText(c.Codec, 60)
		if !c.Live {
			c.Problem = "Ended HLS playlist (not a live stream)"
		}
		return []Candidate{c}
	case looksLikePlaylist(resp.ContentType, resp.Body, resp.URL) && !strings.HasPrefix(resp.ContentType, "audio/mpeg"):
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
	}
	info, err := f.probeBytes(ctx, resp.Body)
	if err != nil {
		c.Problem = "No audio recognized in the first bytes"
		return []Candidate{c}
	}
	c.Kind, c.Verified = "audio", true
	c.Codec, c.Profile, c.BitRate, c.Channels, c.SampleRate = info.Codec, info.Profile, info.BitRate, info.Channels, info.SampleRate
	_, icy := resp.Header["Icy-Br"]
	if _, ok := resp.Header["Icy-Name"]; ok {
		icy = true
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
// best hits. The query is sent to those third-party services.
func (f *Finder) Search(ctx context.Context, query string, opts Options) (Result, error) {
	query = cleanText(query, 100)
	if utf8.RuneCountInString(query) < 2 {
		return Result{}, fmt.Errorf("%w: query is too short", ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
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
			found, err := search(ctx, query)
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
	// Interleave directories so one cannot crowd out the other.
	var merged []Candidate
	seen := map[string]bool{}
	for i := 0; len(merged) < maxVerified; i++ {
		added := false
		for _, name := range f.Directories {
			if name == "onlinestream" {
				continue // its channels are added below, grouped by station
			}
			if i < len(hits[name]) {
				added = true
				if c := hits[name][i]; !seen[c.URL] && len(merged) < maxVerified {
					seen[c.URL] = true
					merged = append(merged, c)
				}
			}
		}
		if !added {
			break
		}
	}
	merged = mergeChannelHits(merged, hits["onlinestream"])
	candidates := groupByStation(f.verifyHits(ctx, merged, opts.UserAgent))
	sort.Strings(notes)
	return Result{Candidates: candidates, Links: ManualLinks(query), Notes: notes}, nil
}

// verifyHits probes directory hits while keeping the directory's own data.
// Hits are probed in list order, so the interleaved radio-browser and rcast
// hits come before the onlinestream.live channels appended after them; a
// list longer than maxVerified (those channels) gets twice the parallelism.
func (f *Finder) verifyHits(ctx context.Context, hits []Candidate, ua string) []Candidate {
	out := make([][]Candidate, len(hits))
	next := make(chan int, len(hits))
	for i := range hits {
		next <- i
	}
	close(next)
	workers := parallelProbes
	if len(hits) > maxVerified {
		workers *= 2
	}
	var wg sync.WaitGroup
	for range min(workers, len(hits)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				out[i] = f.verifyHit(ctx, hits[i], len(hits)-i, ua)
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
	rank(flat)
	if flat == nil {
		flat = []Candidate{}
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
		group[j].Directory = hit.Directory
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

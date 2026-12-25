package streamfind

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// onlinestream.live is a Hungarian directory that lists several numbered
// channels per station (for example SQ, HQ, LQ and Hi-Fi). OASA reads only
// two kinds of address there, both allowed by the site's robots.txt: the
// main.cgi search result page and the per-channel play.m3u playlists linked
// from it. The machine-readable lists (list.json, list.xml), the tracklist
// and song search pages, /redirect/, /hls/ and /js/ are disallowed and are
// never requested, even though they would be easier to read.

const (
	onlinestreamChannels = 20
	onlinestreamParallel = 4
	onlinestreamCacheTTL = 10 * time.Minute
	onlinestreamCacheMax = 64
	onlinestreamPageMax  = 2 << 20
	onlinestreamListMax  = 16 << 10
	onlinestreamFound    = "onlinestream.live"
)

// onlinestreamBudget bounds the whole directory search (page and
// playlists), so the other directories' hits keep most of Search's minute
// for their probes. Tests shorten it.
var onlinestreamBudget = 25 * time.Second

// onlinestreamPaths are the only paths of the directory OASA requests.
var onlinestreamPaths = map[string]bool{"/main.cgi": true, "/play.m3u": true}

// redirectGuardKey marks a context whose requests may only be redirected to
// addresses the stored func(*url.URL) bool accepts.
type redirectGuardKey struct{}

// errDisallowedRedirect is the error of a redirect the guard refused.
var errDisallowedRedirect = errors.New("redirect to a disallowed address")

// errDirectoryFormat means a directory answered, but not in a shape the
// parser recognises; the search fails soft with a note.
var errDirectoryFormat = errors.New("directory format not recognised")

// partialError means a search returned hits, but some channel playlists
// could not be read, so the list may be incomplete. Search keeps the hits
// and shows the message as a note; such a result is not cached.
type partialError struct{ failed, total int }

func (e *partialError) Error() string {
	return fmt.Sprintf("%d of %d channel playlists could not be read; the list may be incomplete", e.failed, e.total)
}

// DirectoryInfo describes one channel of a directory that lists several
// channels per station, so they can be compared side by side. StationID
// groups the channels of one station.
type DirectoryInfo struct {
	StationID    string `json:"station_id"`
	Station      string `json:"station"`
	Channel      int    `json:"channel"`
	Label        string `json:"label,omitempty"`
	Genre        string `json:"genre,omitempty"`
	SampleRate   int    `json:"sample_rate,omitempty"`
	Listeners    *int   `json:"listeners,omitempty"`
	ListenerPeak *int   `json:"listener_peak,omitempty"`
}

type onlinestreamEntry struct {
	at   time.Time
	hits []Candidate
}

// onlinestreamCache keeps resolved search results for ten minutes, so
// repeated searches for the same name do not hit the directory again.
type onlinestreamCache struct {
	mu      sync.Mutex
	entries map[string]onlinestreamEntry
}

func (c *onlinestreamCache) get(key string, now time.Time) ([]Candidate, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || now.Sub(entry.at) >= onlinestreamCacheTTL || now.Before(entry.at) {
		return nil, false
	}
	return cloneHits(entry.hits), true
}

func (c *onlinestreamCache) put(key string, hits []Candidate, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]onlinestreamEntry{}
	}
	for k, entry := range c.entries {
		if now.Sub(entry.at) >= onlinestreamCacheTTL {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= onlinestreamCacheMax {
		oldest := ""
		for k, entry := range c.entries {
			if oldest == "" || entry.at.Before(c.entries[oldest].at) {
				oldest = k
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = onlinestreamEntry{at: now, hits: cloneHits(hits)}
}

func cloneHits(hits []Candidate) []Candidate {
	out := make([]Candidate, len(hits))
	for i, hit := range hits {
		out[i] = hit
		if hit.Directory != nil {
			info := *hit.Directory
			out[i].Directory = &info
		}
	}
	return out
}

// onlinestreamUserAgent is the User-Agent of every request to the directory.
// "" means the fetcher's default, the honest finder User-Agent. A station's
// own User-Agent is never sent to a directory.
func (f *Finder) onlinestreamUserAgent() string {
	// Precedence: this directory's own override, then the Fetcher's default
	// (main sets it to OASA_SCRAPER_USER_AGENT), then oasa-stream-finder/1.0.
	// Returning "" lets Fetcher.get apply the last two.
	return f.OnlinestreamUserAgent
}

// onlinestreamURL checks that an address is on the directory's own host and
// uses one of the two allowed paths.
func onlinestreamURL(base, u *url.URL) bool {
	return u != nil && strings.EqualFold(u.Host, base.Host) && u.Scheme == base.Scheme && onlinestreamPaths[u.EscapedPath()]
}

// onlinestreamSite reports whether an address is on the directory's own
// host (any port, with or without www.). Stream addresses there are never
// probed: robots.txt disallows the site's own stream paths (/hls/,
// /redirect/), and probes would carry the station's User-Agent.
func onlinestreamSite(base, u *url.URL) bool {
	host := func(u *url.URL) string {
		h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		return strings.TrimPrefix(h, "www.")
	}
	return u != nil && host(u) == host(base)
}

// searchOnlinestream reads one search result page and resolves the
// playlists of up to 20 channels. Only a complete answer is cached; when
// some playlists could not be read it returns the hits with a
// *partialError.
func (f *Finder) searchOnlinestream(ctx context.Context, query string) ([]Candidate, error) {
	base, err := checkURL(f.OnlinestreamURL)
	if err != nil {
		return nil, err
	}
	base.Path, base.RawQuery = "", ""
	key := strings.ToLower(query)
	if hits, ok := f.onlinestream.get(key, time.Now()); ok {
		return hits, nil
	}
	ua := f.onlinestreamUserAgent()
	ctx, cancel := context.WithTimeout(ctx, onlinestreamBudget)
	defer cancel()
	// A redirect may never lead to a path robots.txt disallows.
	ctx = context.WithValue(ctx, redirectGuardKey{}, func(u *url.URL) bool { return onlinestreamURL(base, u) })
	search := *base
	search.Path = "/main.cgi"
	search.RawQuery = "search=" + url.QueryEscape(query) + "&broad=&feat=&chtype=&server=&format=&sort=&fp=20&p=1"
	resp, err := f.Fetcher.get(ctx, search.String(), ua, onlinestreamPageMax, 15*time.Second, "text/html")
	if err != nil {
		return nil, err
	}
	if !onlinestreamURL(base, resp.URL) {
		return nil, errDirectoryFormat
	}
	channels, err := parseOnlinestream(resp.URL, string(resp.Body))
	if err != nil {
		return nil, err
	}
	if len(channels) > onlinestreamChannels {
		channels = channels[:onlinestreamChannels]
	}
	hits, failed := f.resolveOnlinestream(ctx, base, channels, ua)
	if failed > 0 {
		return hits, &partialError{failed: failed, total: len(channels)}
	}
	if ctx.Err() != nil {
		return hits, nil // cancelled or out of time: do not cache
	}
	f.onlinestream.put(key, hits, time.Now())
	return hits, nil
}

// onlinestreamChannel is one parsed channel row before its playlist is read.
type onlinestreamChannel struct {
	hit      Candidate
	playlist *url.URL
	direct   *url.URL
}

// resolveOnlinestream reads the play.m3u of each channel, at most four at a
// time. A channel whose playlist cannot be read falls back to the direct
// address the same page lists; a channel with neither is left out. failed
// counts the playlists that could not be read for a reason that may pass
// (network error, timeout, 5xx, 408 or 429), so the result is not cached.
func (f *Finder) resolveOnlinestream(ctx context.Context, base *url.URL, channels []onlinestreamChannel, ua string) ([]Candidate, int) {
	results := make([]*Candidate, len(channels))
	var failed atomic.Int32
	sem := make(chan struct{}, onlinestreamParallel)
	var wg sync.WaitGroup
	for i, channel := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic()
			sem <- struct{}{}
			defer func() { <-sem }()
			stream, transient := f.readOnlinestreamPlaylist(ctx, base, channel.playlist, ua)
			if transient {
				failed.Add(1)
			}
			if stream == nil {
				stream = channel.direct
			}
			if stream == nil {
				return
			}
			hit := channel.hit
			hit.URL = stream.String()
			results[i] = &hit
		}()
	}
	wg.Wait()
	out := []Candidate{}
	seen := map[string]bool{}
	for _, hit := range results {
		if hit != nil && !seen[hit.URL] {
			seen[hit.URL] = true
			out = append(out, *hit)
		}
	}
	return out, int(failed.Load())
}

// readOnlinestreamPlaylist returns the first usable stream address of a
// channel playlist. transient reports a failure that may pass on a later
// try; a definite answer (4xx, an empty playlist, only addresses on the
// directory itself) is not transient.
func (f *Finder) readOnlinestreamPlaylist(ctx context.Context, base, playlist *url.URL, ua string) (stream *url.URL, transient bool) {
	if !onlinestreamURL(base, playlist) {
		return nil, false
	}
	// A channel playlist points at a stream, like a candidate probe
	// (probeContext); only the search page counts toward OASA_SCRAPE_RATE.
	resp, err := f.Fetcher.get(probeContext(ctx), playlist.String(), ua, onlinestreamListMax, 10*time.Second,
		"audio/x-mpegurl,application/vnd.apple.mpegurl;q=0.9,*/*;q=0.5")
	if err != nil {
		permanent := errors.Is(err, errDisallowedRedirect) ||
			(resp != nil && resp.Status >= 400 && resp.Status < 500 && resp.Status != 408 && resp.Status != 429)
		return nil, !permanent || ctx.Err() != nil
	}
	if resp.Truncated {
		return nil, true
	}
	if !onlinestreamURL(base, resp.URL) {
		return nil, false
	}
	for _, entry := range parsePlaylist(resp.URL, string(resp.Body)) {
		if u, err := checkURL(entry); err == nil && !onlinestreamSite(base, u) {
			return u, false
		}
	}
	return nil, false
}

var (
	osRowStart   = regexp.MustCompile(`(?i)<tr[\s>]`)
	osStationRow = regexp.MustCompile(`^\s*class="lista_(?:paratlan|paros)_sor"`)
	osHref       = regexp.MustCompile(`href="([^"]*)"`)
	osIDParam    = regexp.MustCompile(`[?&;]id=(\d{1,10})\b`)
	osDirect     = regexp.MustCompile(`href="([^"]+)"[^>]*>\s*<span class="direct"`)
	osInfoPage   = regexp.MustCompile(`href="(/[A-Za-z0-9_-]+/online/\d{1,10}-\d{1,4})"`)
	osTitle      = regexp.MustCompile(`class="allomasnev_allomasnev[^"]*"[^>]*>([^<]*)<`)
	osStationNum = regexp.MustCompile(`class="allomasnev_sorszam[^"]*"[^>]*>\s*\d{1,4}\.([^<]*)<`)
	osGenre      = regexp.MustCompile(`class="allomasnev_mufaj[^"]*"[^>]*>([^<]*)<`)
	osQuality    = regexp.MustCompile(`(?s)<td class="minoseg[^"]*"[^>]*>(.*?)</td>`)
	osFormat     = regexp.MustCompile(`<span class="([A-Z][A-Z0-9+]{1,7})"`)
	osBitRate    = regexp.MustCompile(`<b>(\d{1,4})</b>\s*k`)
	osSampleRate = regexp.MustCompile(`<b>(\d{1,3}(?:\.\d{1,3})?)</b>\s*<span class="khz"`)
	osListeners  = regexp.MustCompile(`(?s)<td class="kapcs[^"]*"[^>]*>(.*?)</td>`)
	osCount      = regexp.MustCompile(`^(\d{1,7})\s*/\s*(\d{1,7}|\?)$`)
	osNoResult   = regexp.MustCompile(`Nincs találat|No results`)
)

func osText(raw string, limit int) string {
	text := html.UnescapeString(stripTags.ReplaceAllString(raw, " "))
	return cleanText(strings.ReplaceAll(text, " ", " "), limit)
}

// channelPlaylist returns the per-channel play.m3u link of a row, if any.
// Links to any other path (including look-alikes under disallowed paths) and
// the all-channels playlist without ch= are ignored.
func channelPlaylist(page *url.URL, row string) (*url.URL, string, int) {
	for _, match := range osHref.FindAllStringSubmatch(row, -1) {
		ref := html.UnescapeString(match[1])
		if !strings.Contains(ref, "play.m3u") {
			continue
		}
		u, ok := resolve(page, ref)
		if !ok || u.EscapedPath() != "/play.m3u" || !strings.EqualFold(u.Host, page.Host) {
			continue
		}
		values := u.Query()
		id, ch := values.Get("id"), values.Get("ch")
		n, err := strconv.Atoi(ch)
		if err != nil || n < 1 || n > 999 || len(id) == 0 || len(id) > 10 || strings.Trim(id, "0123456789") != "" {
			continue
		}
		return u, id, n
	}
	return nil, "", 0
}

// parseOnlinestream reads the channel rows of a search result page. The
// page is a table of stations; a station with several channels has a nested
// table with one row per channel, while a single-channel station is one row.
// Unknown markup fails soft with errDirectoryFormat.
func parseOnlinestream(page *url.URL, body string) ([]onlinestreamChannel, error) {
	starts := osRowStart.FindAllStringIndex(body, -1)
	names := map[string]string{}
	var channels []onlinestreamChannel
	stationRows := 0
	for i, start := range starts {
		end := len(body)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		row := body[start[1]:end]
		if osStationRow.MatchString(row) {
			stationRows++
			if m := osIDParam.FindStringSubmatch(html.UnescapeString(row)); m != nil {
				if name := osStationNum.FindStringSubmatch(row); name != nil {
					names[m[1]] = osText(name[1], 200)
				}
			}
		}
		playlist, id, number := channelPlaylist(page, row)
		if playlist == nil {
			continue
		}
		info := &DirectoryInfo{StationID: id, Channel: number}
		hit := Candidate{Found: onlinestreamFound, Directory: info}
		title := ""
		if m := osTitle.FindStringSubmatch(row); m != nil {
			title = osText(m[1], 300)
		}
		info.Station = names[id]
		if info.Station == "" {
			info.Station, _, _ = strings.Cut(title, " - ")
		}
		info.Station = strings.TrimSpace(info.Station)
		info.Label = channelLabel(info.Station, title)
		hit.Name, hit.Group = info.Station, info.Station
		if info.Label != "" {
			hit.Name = cleanText(info.Station+" "+info.Label, 200)
		}
		if m := osGenre.FindStringSubmatch(row); m != nil {
			info.Genre = osText(m[1], 80)
		}
		if m := osQuality.FindStringSubmatch(row); m != nil {
			if f := osFormat.FindStringSubmatch(m[1]); f != nil {
				hit.DirectoryCodec = f[1]
			}
			if b := osBitRate.FindStringSubmatch(m[1]); b != nil {
				if kbps, err := strconv.ParseInt(b[1], 10, 64); err == nil && kbps > 0 {
					hit.DirectoryBitRate = kbps * 1000
				}
			}
			if s := osSampleRate.FindStringSubmatch(m[1]); s != nil {
				if khz, err := strconv.ParseFloat(s[1], 64); err == nil && khz >= 8 && khz <= 384 {
					info.SampleRate = int(khz*1000 + 0.5)
				}
			}
		}
		if m := osListeners.FindStringSubmatch(row); m != nil {
			if c := osCount.FindStringSubmatch(osText(m[1], 40)); c != nil {
				listeners, _ := strconv.Atoi(c[1])
				info.Listeners = &listeners
				if peak, err := strconv.Atoi(c[2]); err == nil {
					info.ListenerPeak = &peak
				}
			}
		}
		if m := osInfoPage.FindStringSubmatch(row); m != nil {
			if u, ok := resolve(page, m[1]); ok {
				hit.Homepage = u.String()
			}
		}
		channel := onlinestreamChannel{hit: hit, playlist: playlist}
		if m := osDirect.FindStringSubmatch(row); m != nil {
			if u, err := checkURL(html.UnescapeString(m[1])); err == nil && !onlinestreamSite(page, u) {
				channel.direct = u
			}
		}
		channels = append(channels, channel)
	}
	if len(channels) == 0 {
		// A page without rows is a real "no results" only when it says so
		// or still shows the result table; anything else is a changed page.
		if stationRows > 0 || (!osNoResult.MatchString(body) && !strings.Contains(body, `class="lista"`)) {
			return nil, errDirectoryFormat
		}
	}
	return channels, nil
}

// channelLabel derives a channel's own label ("SQ", "Hi-Fi") from its title,
// "Station Label - slogan". The station's main channel has no label.
func channelLabel(station, title string) string {
	if station == "" || len(title) < len(station) || !strings.EqualFold(title[:len(station)], station) {
		return ""
	}
	rest := strings.TrimSpace(title[len(station):])
	if strings.HasPrefix(rest, "-") {
		return ""
	}
	label, _, _ := strings.Cut(rest, " - ")
	return cleanText(strings.TrimSpace(label), 40)
}

// mergeChannelHits adds a multi-channel directory's hits after the other
// directories' hits. A stream another directory already found keeps its
// entry and gains the channel details.
func mergeChannelHits(merged, channels []Candidate) []Candidate {
	index := make(map[string]int, len(merged))
	for i, c := range merged {
		index[c.URL] = i
	}
	for _, hit := range channels {
		if i, ok := index[hit.URL]; ok {
			merged[i].Group = firstNonEmpty(merged[i].Group, hit.Group)
			if merged[i].Directory == nil {
				merged[i].Directory = hit.Directory
			}
			if merged[i].DirectoryCodec == "" && merged[i].DirectoryBitRate == 0 {
				merged[i].DirectoryCodec, merged[i].DirectoryBitRate = hit.DirectoryCodec, hit.DirectoryBitRate
			}
			continue
		}
		index[hit.URL] = len(merged)
		merged = append(merged, hit)
	}
	return merged
}

// groupByStation keeps the ranked order but moves every channel of a
// multi-channel station next to its best-ranked channel, ordered by channel
// number, so the channels can be compared side by side.
func groupByStation(list []Candidate) []Candidate {
	groups := map[string][]Candidate{}
	for _, c := range list {
		if c.Directory != nil {
			key := c.Directory.StationID
			groups[key] = append(groups[key], c)
		}
	}
	out := make([]Candidate, 0, len(list))
	done := map[string]bool{}
	for _, c := range list {
		if c.Directory == nil {
			out = append(out, c)
			continue
		}
		key := c.Directory.StationID
		if done[key] {
			continue
		}
		done[key] = true
		group := groups[key]
		sort.SliceStable(group, func(i, j int) bool { return group[i].Directory.Channel < group[j].Directory.Channel })
		out = append(out, group...)
	}
	return out
}

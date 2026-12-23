package streamfind

import (
	"html"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// found is a possible stream address with the reason it was picked up.
type found struct {
	URL   string
	From  string
	Score int
}

var (
	absoluteURL  = regexp.MustCompile(`https?://[^\s"'<>\\` + "`" + `(){}\[\]|^]{3,}`)
	attributeURL = regexp.MustCompile(`(?i)\b(src|href|data-[a-z0-9_-]+|content|value|stream|url|file)\s*=\s*["']([^"'<>]+)["']`)
	jsonURL      = regexp.MustCompile(`(?i)["'](?:src|url|file|stream|streamurl|stream_url|mp3|aac|ogg|hls|m3u8|audio)["']\s*:\s*["']([^"'\s]+)["']`)
	// jsonStreamKey is a setting whose name mentions a stream, such as
	// "highQualityStream", "stream_320" or "hlsUrl".
	jsonStreamKey = regexp.MustCompile(`(?i)["'][a-z0-9_-]*(?:stream|audio|listen|mp3|aac|hls|icecast)[a-z0-9_-]*["']\s*:\s*["'](https?://[^"'\s]+)["']`)
	tagSource     = regexp.MustCompile(`(?is)<(audio|source|video)\b[^>]*?\bsrc\s*=\s*["']([^"'<>]+)["']`)
	iframeSource  = regexp.MustCompile(`(?is)<iframe\b[^>]*?\bsrc\s*=\s*["']([^"'<>]+)["']`)
	scriptSource  = regexp.MustCompile(`(?is)<script\b[^>]*?\bsrc\s*=\s*["']([^"'<>]+)["']`)
	streamPath    = regexp.MustCompile(`(?i)(/stream|/live|/listen|/radio|;stream|/icecast|/shoutcast|/hls/|/aac|/mp3|/ogg|/opus|/high|/low|/hq|/lq|\.stream)`)
	scriptHint    = regexp.MustCompile(`(?i)(player|radio|stream|audio|live|listen|config|station)`)
	streamingHost = regexp.MustCompile(`(?i)(^|\.)(streamtheworld\.com|zeno\.fm|radio\.co|radiojar\.com|streamguys1\.com|securenetsystems\.net|laut\.fm|radioking\.com|infomaniak\.ch|shoutca\.st|icecast|shoutcast|stream\.|streaming\.|live\.|listen\.|ice\d*\.|radiostream|audio\.)`)
)

var (
	audioExtensions    = map[string]string{".mp3": "audio", ".aac": "audio", ".aacp": "audio", ".ogg": "audio", ".oga": "audio", ".opus": "audio", ".flac": "audio", ".m4a": "audio", ".adts": "audio"}
	playlistExtensions = map[string]bool{".m3u": true, ".pls": true, ".m3u8": true, ".xspf": false}
	ignoredExtensions  = map[string]bool{".js": true, ".css": true, ".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
		".webp": true, ".ico": true, ".woff": true, ".woff2": true, ".ttf": true, ".eot": true, ".json": true, ".xml": true,
		".html": true, ".htm": true, ".php": true, ".asp": true, ".aspx": true, ".pdf": true, ".zip": true, ".mp4": true, ".webm": true}
	ignoredHosts = regexp.MustCompile(`(?i)(^|\.)(facebook\.com|twitter\.com|x\.com|instagram\.com|youtube\.com|youtu\.be|tiktok\.com|linkedin\.com|google\.com|googleapis\.com|gstatic\.com|googletagmanager\.com|google-analytics\.com|doubleclick\.net|apple\.com|spotify\.com|w3\.org|schema\.org|cloudflare\.com|jsdelivr\.net|jquery\.com|unpkg\.com|fonts\.)$`)
)

// escapedEntity is a whole HTML entity whose & is escaped, as \u0026amp; is.
// Any other escaped & starts a parameter: \u0026region= is not the entity
// &reg.
var escapedEntity = regexp.MustCompile(`\\u0026(#?[0-9A-Za-z]+;)`)

// unescapePage undoes the escaping commonly found around URLs in HTML
// attributes and inline JSON/JavaScript.
func unescapePage(text string) string {
	text = escapedEntity.ReplaceAllString(text, `&$1`)
	text = strings.NewReplacer(`\/`, `/`, `\u002F`, `/`, `\u002f`, `/`, `\u0026`, `&amp;`, `\u003A`, `:`, `\u003a`, `:`,
		`\u003D`, `=`, `\u003d`, `=`, `\x2F`, `/`, `\x2f`, `/`).Replace(text)
	return html.UnescapeString(text)
}

func resolve(base *url.URL, raw string) (*url.URL, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(strings.ToLower(raw), "javascript:") ||
		strings.HasPrefix(strings.ToLower(raw), "data:") || strings.HasPrefix(strings.ToLower(raw), "mailto:") {
		return nil, false
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return nil, false
	}
	if strings.HasPrefix(raw, "//") {
		raw = base.Scheme + ":" + raw
	}
	u, err := base.Parse(raw)
	if err != nil {
		return nil, false
	}
	u.Fragment = ""
	checked, err := checkURL(u.String())
	return checked, err == nil
}

// plausibleReference filters attribute values that are text rather than
// addresses: meta content and form values must be absolute URLs, and a
// relative reference needs a path separator or a stream file extension (a
// bare word such as "radioparadise.com" is not a link).
func plausibleReference(attribute, raw string) bool {
	raw = strings.TrimSpace(raw)
	lower := strings.ToLower(raw)
	absolute := strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(raw, "//")
	if attribute == "content" || attribute == "value" {
		return absolute
	}
	if absolute || strings.Contains(raw, "/") {
		return true
	}
	ext := strings.ToLower(path.Ext(strings.SplitN(raw, "?", 2)[0]))
	return audioExtensions[ext] != "" || playlistExtensions[ext]
}

var (
	pageTitle = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	folding   = strings.NewReplacer("á", "a", "à", "a", "â", "a", "ä", "a", "ã", "a", "å", "a", "ą", "a",
		"é", "e", "è", "e", "ê", "e", "ë", "e", "ę", "e", "ě", "e", "í", "i", "ì", "i", "î", "i", "ï", "i",
		"ó", "o", "ò", "o", "ô", "o", "ö", "o", "õ", "o", "ő", "o", "ø", "o", "ú", "u", "ù", "u", "û", "u",
		"ü", "u", "ű", "u", "ů", "u", "ç", "c", "č", "c", "ć", "c", "ñ", "n", "ń", "n", "ň", "n", "ř", "r",
		"š", "s", "ś", "s", "ş", "s", "ß", "ss", "ž", "z", "ź", "z", "ż", "z", "ý", "y", "ł", "l", "đ", "d", "ď", "d", "ť", "t")
)

// stopWords are too common in station names to identify one.
var stopWords = map[string]bool{"radio": true, "live": true, "online": true, "the": true, "радио": true, "радіо": true}

// words lowercases, removes common Latin diacritics and splits text into
// words of at least three letters or digits, in any script.
func words(text string) []string {
	var out []string
	for _, word := range tokens(text) {
		if utf8.RuneCountInString(word) >= 3 && !stopWords[word] {
			out = append(out, word)
		}
	}
	return out
}

// titleOf returns the page title, if any.
func titleOf(page string) string {
	if match := pageTitle.FindStringSubmatch(page); match != nil {
		return cleanText(html.UnescapeString(match[1]), 300)
	}
	return ""
}

// nameMatch is the number of words of a stream name that also appear in the
// page title; generic words such as "radio" do not count.
func nameMatch(title, name string) int {
	if title == "" || name == "" {
		return 0
	}
	inTitle := map[string]bool{}
	for _, word := range words(title) {
		inTitle[word] = true
	}
	count := 0
	for _, word := range words(name) {
		if inTitle[word] {
			count++
		}
	}
	return count
}

// score rates how likely a URL is to be a live audio stream. Zero means it
// should not be probed at all.
func score(u *url.URL) int {
	host := strings.ToLower(u.Hostname())
	if ignoredHosts.MatchString(host) {
		return 0
	}
	ext := strings.ToLower(path.Ext(u.Path))
	if ignoredExtensions[ext] {
		return 0
	}
	points := 0
	if audioExtensions[ext] != "" {
		points += 3
	}
	if playlistExtensions[ext] {
		points += 3
	}
	if streamPath.MatchString(u.Path) {
		points += 2
	}
	if streamingHost.MatchString(host) {
		points += 2
	}
	if port := u.Port(); port != "" && port != "80" && port != "443" {
		points++
	}
	if strings.Contains(strings.ToLower(u.RawQuery), "stream") || strings.Contains(strings.ToLower(u.RawQuery), "listen") {
		points++
	}
	return points
}

var (
	// strongDataAttribute names data attributes that players use for stream
	// addresses (data-src-hd, data-stream, data-audio, ...). A plain
	// data-src is often a lazily loaded image and gets no bonus.
	strongDataAttribute = regexp.MustCompile(`^data-(src-[a-z0-9_-]+|stream[a-z0-9_-]*|audio[a-z0-9_-]*|mp3|aac|ogg|hls[a-z0-9_-]*|sound[a-z0-9_-]*|radio[a-z0-9_-]*|listen[a-z0-9_-]*|file-[a-z0-9_-]+|url-[a-z0-9_-]+)$`)
	// mountParameter is a mount point named in a status or now-playing URL,
	// as Icecast, Centova and MSCP panels use (mount=%2Flive.mp3).
	mountParameter = regexp.MustCompile(`(?i)[?&](?:mount|mountpoint|mount_point)=([^&#"'\s<>]+)`)
	anchorTag      = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	hrefAttribute  = regexp.MustCompile(`(?is)\bhref\s*=\s*["']([^"'<>]+)["']`)
	// playerWord marks a link to a web player or a "Listen" page, in some
	// common languages.
	playerWord     = regexp.MustCompile(`(?i)(listen|player|\bplay\b|hallgat|élő|слуша|слуха|почути|слухати|écout|ecout|hören|anhören|ascolta|escuch|ouvir|počúva|poslech|słuchaj|luister|lyssna|kuuntele)`)
	playerURL      = regexp.MustCompile(`(?i)(player|listen|(^|[./-])play([./-]|$))`)
	htmlLang       = regexp.MustCompile(`(?is)<html\b[^>]*?\blang\s*=\s*["']?([a-zA-Z]{2,3})`)
	pageExtensions = map[string]bool{"": true, ".html": true, ".htm": true, ".php": true, ".asp": true, ".aspx": true, ".jsp": true}
)

// ignored reports addresses that are never streams: social networks, CDNs
// of web libraries, images, styles and the like.
func ignored(u *url.URL) bool {
	return ignoredHosts.MatchString(strings.ToLower(u.Hostname())) || ignoredExtensions[strings.ToLower(path.Ext(u.Path))]
}

// pageScan is what one page or script yielded.
type pageScan struct {
	candidates []found
	frames     []string
	// scripts look like player code; otherScripts are further scripts of
	// the same site, read only when nothing else worked.
	scripts, otherScripts []string
	// players are links to a web player or "Listen" page, followed one
	// level when the page itself has no working stream.
	players []string
	// apis are station API addresses built from an API base address in a
	// script (RestApiUrl = "https://api.example:5002") and an API path
	// written in the same script ("/api/v1.0/radio/items/get").
	apis []string
	lang string
}

// extract returns ranked candidate stream URLs from page text, plus frames
// and player scripts worth reading next.
func extract(base *url.URL, page string) (candidates []found, frames, scripts []string) {
	scan := extractPage(base, page)
	return scan.candidates, scan.frames, scan.scripts
}

func extractPage(base *url.URL, page string) pageScan {
	var scan pageScan
	text := unescapePage(page)
	seen := map[string]int{}
	var candidates []found
	add := func(raw, from string, bonus int) {
		u, ok := resolve(base, raw)
		if !ok || (from != "audio tag" && ignored(u)) {
			return
		}
		points := score(u)
		if points == 0 && bonus < 3 {
			return
		}
		points += bonus
		if points < 2 {
			return
		}
		key := u.String()
		if index, ok := seen[key]; ok {
			if points > candidates[index].Score {
				candidates[index].Score = points
				candidates[index].From = from
			}
			return
		}
		seen[key] = len(candidates)
		candidates = append(candidates, found{URL: key, From: from, Score: points})
	}
	for _, match := range tagSource.FindAllStringSubmatch(text, -1) {
		add(match[2], strings.ToLower(match[1])+" tag", 3)
	}
	for _, match := range jsonURL.FindAllStringSubmatch(text, -1) {
		add(match[1], "player setting", 1)
	}
	for _, match := range jsonStreamKey.FindAllStringSubmatch(text, -1) {
		add(match[1], "player setting", 2)
	}
	for _, match := range attributeURL.FindAllStringSubmatch(text, -1) {
		attribute := strings.ToLower(match[1])
		if !plausibleReference(attribute, match[2]) {
			continue
		}
		if strongDataAttribute.MatchString(attribute) {
			add(match[2], "player setting", 3)
		} else {
			add(match[2], "link", 0)
		}
	}
	absolute := absoluteURL.FindAllString(text, -1)
	for _, match := range absolute {
		add(strings.TrimRight(match, ".,;:!?"), "page text", 0)
	}
	// A mount named in a status URL is tried on the stream servers of the
	// same host that the page uses (or on the status URL's own server).
	for _, match := range absolute {
		param := mountParameter.FindStringSubmatch(match)
		if param == nil {
			continue
		}
		mount, err := url.QueryUnescape(param[1])
		if err != nil || strings.ContainsAny(mount, "?#\\") {
			continue
		}
		mount = path.Clean("/" + strings.TrimLeft(mount, "/"))
		source, ok := resolve(base, strings.TrimRight(match, ".,;:!?"))
		if !ok || mount == "/" {
			continue
		}
		var origins []string
		for _, c := range candidates {
			u, err := url.Parse(c.URL)
			if err == nil && strings.EqualFold(u.Hostname(), source.Hostname()) && u.Host != source.Host {
				origins = appendUnique(origins, u.Scheme+"://"+u.Host)
			}
		}
		if len(origins) == 0 {
			origins = []string{source.Scheme + "://" + source.Host}
		}
		for _, origin := range origins {
			add(origin+mount, "mount in a status address", 2)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score > candidates[j].Score })
	scan.candidates = candidates

	unique := func(list []string, raw string) []string {
		u, ok := resolve(base, raw)
		if !ok {
			return list
		}
		for _, existing := range list {
			if existing == u.String() {
				return list
			}
		}
		return append(list, u.String())
	}
	for _, match := range iframeSource.FindAllStringSubmatch(text, -1) {
		if u, ok := resolve(base, match[1]); ok && !ignoredHosts.MatchString(u.Hostname()) {
			scan.frames = unique(scan.frames, match[1])
		}
	}
	for _, match := range scriptSource.FindAllStringSubmatch(text, -1) {
		u, ok := resolve(base, match[1])
		if !ok || ignoredHosts.MatchString(u.Hostname()) {
			continue
		}
		if scriptHint.MatchString(u.Path) {
			scan.scripts = unique(scan.scripts, match[1])
		} else if siteOf(u.Hostname()) == siteOf(base.Hostname()) {
			scan.otherScripts = unique(scan.otherScripts, match[1])
		}
	}
	// Links to a web player or a "Listen" page: on the same site, or to a
	// page whose address itself says player/listen.
	type link struct {
		url    string
		points int
	}
	var links []link
	for _, match := range anchorTag.FindAllStringSubmatch(text, -1) {
		href := hrefAttribute.FindStringSubmatch(match[1])
		if href == nil {
			continue
		}
		u, ok := resolve(base, href[1])
		if !ok || ignoredHosts.MatchString(u.Hostname()) || !pageExtensions[strings.ToLower(path.Ext(u.Path))] || u.String() == base.String() {
			continue
		}
		// A "Listen" link (/listen/, /live/, listen.example) is also a
		// stream candidate; it is still followed as a player page when it
		// turns out to be a web page.
		points := 0
		if playerURL.MatchString(u.Hostname() + u.Path) {
			points += 2
		}
		if playerWord.MatchString(match[1] + " " + stripTags.ReplaceAllString(match[2], " ")) {
			points++
		}
		sameSite := siteOf(u.Hostname()) == siteOf(base.Hostname())
		if points == 0 || (!sameSite && points < 2) {
			continue
		}
		duplicate := false
		for i := range links {
			if links[i].url == u.String() {
				links[i].points = max(links[i].points, points)
				duplicate = true
			}
		}
		if !duplicate {
			links = append(links, link{u.String(), points})
		}
	}
	sort.SliceStable(links, func(i, j int) bool { return links[i].points > links[j].points })
	for _, l := range links {
		scan.players = append(scan.players, l.url)
	}
	if match := htmlLang.FindStringSubmatch(page); match != nil {
		scan.lang = strings.ToLower(match[1])
	}
	scan.apis = apiAddresses(text)
	return scan
}

var (
	// apiBase is a setting naming the base address of a station API, as
	// single-page apps configure it: RestApiUrl="https://api.example:5002",
	// "apiBase": "https://...".
	apiBase = regexp.MustCompile(`(?i)["']?[a-z0-9_$]*api[a-z0-9_$]*(?:url|uri|base|host|root|endpoint|server)["']?\s*[:=]\s*["'](https?://[^"'\s<>]+)["']`)
	// apiPath is an API path written as a string in a script.
	apiPath = regexp.MustCompile("[\"'`](/(?:api|rest)/[A-Za-z0-9_.~/-]{1,120})[\"'`]")
	// apiTopic marks API paths that likely list stations or streams.
	apiTopic = regexp.MustCompile(`(?i)(radio|station|stream|channel|item|live|now|playing|config|mount)`)
)

// maxAPIs bounds the API addresses built from one script.
const maxAPIs = 4

// apiAddresses joins API base addresses and API paths found in the same
// script text. Paths that mention stations or streams are tried first.
func apiAddresses(text string) []string {
	var bases []*url.URL
	for _, match := range apiBase.FindAllStringSubmatch(text, -1) {
		u, err := checkURL(match[1])
		if err != nil || len(bases) >= 2 {
			continue
		}
		duplicate := false
		for _, b := range bases {
			duplicate = duplicate || b.String() == u.String()
		}
		if !duplicate {
			bases = append(bases, u)
		}
	}
	if len(bases) == 0 {
		return nil
	}
	var topical, other []string
	for _, match := range apiPath.FindAllStringSubmatch(text, -1) {
		p := strings.TrimRight(match[1], "/")
		if ignoredExtensions[strings.ToLower(path.Ext(p))] && !strings.HasSuffix(strings.ToLower(p), ".json") {
			continue
		}
		if apiTopic.MatchString(p) {
			topical = appendUnique(topical, p)
		} else {
			other = appendUnique(other, p)
		}
	}
	var out []string
	for _, p := range append(topical, other...) {
		for _, base := range bases {
			joined := *base
			basePath := strings.TrimRight(base.Path, "/")
			if basePath != "" && !strings.HasPrefix(p, basePath+"/") {
				joined.Path = basePath + p
			} else {
				joined.Path = p
			}
			joined.RawPath, joined.RawQuery, joined.Fragment = "", "", ""
			if u, err := checkURL(joined.String()); err == nil {
				out = appendUnique(out, u.String())
			}
			if len(out) >= maxAPIs {
				return out
			}
		}
	}
	return out
}

// plsBody marks a PLS playlist, whose lines are key=value pairs.
var plsBody = regexp.MustCompile(`(?im)^\s*(?:\[playlist\]|file\d+\s*=)`)

// parsePlaylist reads PLS and plain M3U playlists. HLS playlists are not
// expanded: the HLS URL itself is what the recorder should use.
func parsePlaylist(base *url.URL, body string) []string {
	var entries []string
	body = strings.ReplaceAll(body, "\r", "\n")
	pls := plsBody.MatchString(body)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); pls && ok && strings.HasPrefix(strings.ToLower(key), "file") {
			line = strings.TrimSpace(value)
		} else if pls && ok {
			continue
		}
		if u, ok := resolve(base, line); ok {
			entries = append(entries, u.String())
		}
		if len(entries) >= 10 {
			break
		}
	}
	return entries
}

func isHLS(body []byte) bool {
	text := string(body)
	return strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(text, "\ufeff")), "#EXTM3U") &&
		(strings.Contains(text, "#EXT-X-STREAM-INF") || strings.Contains(text, "#EXT-X-TARGETDURATION") || strings.Contains(text, "#EXT-X-MEDIA-SEQUENCE"))
}

func looksLikePlaylist(contentType string, body []byte, u *url.URL) bool {
	switch contentType {
	case "audio/x-scpls", "audio/scpls", "audio/x-mpegurl", "audio/mpegurl", "application/pls+xml":
		return true
	}
	ext := strings.ToLower(path.Ext(u.Path))
	if ext == ".pls" || ext == ".m3u" {
		return true
	}
	text := strings.TrimSpace(string(body))
	return strings.HasPrefix(text, "[playlist]") || strings.HasPrefix(text, "#EXTM3U")
}

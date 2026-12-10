package streamfind

import (
	"html"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

// found is a possible stream address with the reason it was picked up.
type found struct {
	URL   string
	From  string
	Score int
}

var (
	absoluteURL   = regexp.MustCompile(`https?://[^\s"'<>\\` + "`" + `(){}\[\]|^]{3,}`)
	attributeURL  = regexp.MustCompile(`(?i)\b(src|href|data-[a-z0-9_-]+|content|value|stream|url|file)\s*=\s*["']([^"'<>]+)["']`)
	jsonURL       = regexp.MustCompile(`(?i)["'](?:src|url|file|stream|streamurl|stream_url|mp3|aac|ogg|hls|m3u8|audio)["']\s*:\s*["']([^"'\s]+)["']`)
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

// unescapePage undoes the escaping commonly found around URLs in HTML
// attributes and inline JSON/JavaScript.
func unescapePage(text string) string {
	text = strings.NewReplacer(`\/`, `/`, `/`, `/`, `/`, `/`, `&`, `&`, `\x2F`, `/`, `\x2f`, `/`).Replace(text)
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
	nonWord = regexp.MustCompile(`[^a-z0-9]+`)
)

// words lowercases, removes common Latin diacritics and splits text into
// words of at least three characters.
func words(text string) []string {
	text = nonWord.ReplaceAllString(folding.Replace(strings.ToLower(text)), " ")
	var out []string
	for _, word := range strings.Fields(text) {
		if len(word) >= 3 && word != "radio" && word != "live" && word != "online" && word != "the" {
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

// extract returns ranked candidate stream URLs from page text, plus frames
// and player scripts worth reading next.
func extract(base *url.URL, page string) (candidates []found, frames, scripts []string) {
	text := unescapePage(page)
	seen := map[string]int{}
	add := func(raw, from string, bonus int) {
		u, ok := resolve(base, raw)
		if !ok {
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
	for _, match := range attributeURL.FindAllStringSubmatch(text, -1) {
		if !plausibleReference(strings.ToLower(match[1]), match[2]) {
			continue
		}
		add(match[2], "link", 0)
	}
	for _, match := range absoluteURL.FindAllString(text, -1) {
		add(strings.TrimRight(match, ".,;:!?"), "page text", 0)
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score > candidates[j].Score })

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
			frames = unique(frames, match[1])
		}
	}
	for _, match := range scriptSource.FindAllStringSubmatch(text, -1) {
		if u, ok := resolve(base, match[1]); ok && !ignoredHosts.MatchString(u.Hostname()) && scriptHint.MatchString(u.Path) {
			scripts = unique(scripts, match[1])
		}
	}
	return candidates, frames, scripts
}

// parsePlaylist reads PLS and plain M3U playlists. HLS playlists are not
// expanded: the HLS URL itself is what the recorder should use.
func parsePlaylist(base *url.URL, body string) []string {
	var entries []string
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok && strings.HasPrefix(strings.ToLower(key), "file") {
			line = strings.TrimSpace(value)
		} else if ok {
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

// hlsInfo summarizes the best variant of an HLS master playlist.
func hlsInfo(body []byte) (bandwidth int64, codecs string) {
	attribute := regexp.MustCompile(`(BANDWIDTH|CODECS)=("[^"]*"|[^,]*)`)
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		var rate int64
		var codec string
		for _, match := range attribute.FindAllStringSubmatch(line, -1) {
			value := strings.Trim(match[2], `"`)
			if match[1] == "BANDWIDTH" {
				for _, r := range value {
					if r < '0' || r > '9' {
						rate = 0
						break
					}
					rate = rate*10 + int64(r-'0')
					if rate > 1e9 {
						break
					}
				}
			} else {
				codec = value
			}
		}
		if rate > bandwidth {
			bandwidth, codecs = rate, codec
		}
	}
	return bandwidth, codecs
}

package streamfind

import (
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// genericSegments are URL path parts that say nothing about the channel.
var genericSegments = map[string]bool{"": true, "playlist": true, "index": true, "master": true, "stream": true, "live": true,
	"listen": true, "chunklist": true, "hls": true, "audio": true, "radio": true, "icecast": true, "mount": true, "play": true,
	"main": false, "media": true, "api": true, "v1": true}

// pathLabel derives a readable label from a stream URL path: the last part
// that is not generic or a number, without its file extension.
func pathLabel(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(segments) - 1; i >= 0; i-- {
		segment, err := url.PathUnescape(segments[i])
		if err != nil {
			continue
		}
		segment = strings.Trim(segment, ";")
		if ext := path.Ext(segment); ext != "" && len(ext) <= 6 {
			segment = strings.TrimSuffix(segment, ext)
		}
		if genericSegments[strings.ToLower(segment)] || strings.Trim(segment, "0123456789") == "" {
			continue
		}
		return cleanText(segment, 80)
	}
	return ""
}

var (
	qualityWords = map[string]bool{"hq": true, "lq": true, "sq": true, "mq": true, "hd": true, "sd": true, "hi": true, "lo": true,
		"high": true, "low": true, "mid": true, "medium": true, "mobile": true, "normal": true, "standard": true, "hifi": true,
		"lossless": true, "kbps": true, "kbit": true, "kbits": true, "mp3": true, "aac": true, "aacp": true,
		"ogg": true, "opus": true, "flac": true, "hls": true, "m3u8": true, "stereo": true, "mono": true}
	// attachedRate is a bit rate glued to a name: "phonk96", "rr_main64".
	attachedRate = regexp.MustCompile(`(?i)^(.*\pL.*?)(24|32|48|64|96|112|128|192|256|320)$`)
	// bareRate is a word that is only a bit rate: "128k", "320kbps", "192".
	// Smaller bare numbers are kept: "Hot 96" is a frequency.
	bareRate     = regexp.MustCompile(`(?i)^(\d{2,3}(k|kbps|kbit)|128|160|192|256|320)$`)
	hifiSpelling = regexp.MustCompile(`(?i)\bhi[\s_-]?fi\b`)
	separators   = " _-()[]|"
)

func qualityToken(token string) bool {
	token = strings.ToLower(token)
	return qualityWords[token] || bareRate.MatchString(token)
}

// tokens splits text into lower-case letter/digit runs, removing common
// Latin diacritics; any script is kept.
func tokens(text string) []string {
	text = folding.Replace(strings.ToLower(text))
	return strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// groupKey is the comparison key of a channel name: its words without
// quality, codec and bit rate markers, joined without spaces, so "Kiss FM"
// equals "KissFM_HD", "Danubius Rádió HQ" equals "Danubius Rádió Hi-Fi" and
// "phonk96" equals "phonk64".
func groupKey(name string) string {
	var out []string
	for _, token := range tokens(hifiSpelling.ReplaceAllString(name, "hifi")) {
		if qualityToken(token) {
			continue
		}
		if match := attachedRate.FindStringSubmatch(token); match != nil {
			token = match[1]
		}
		out = append(out, token)
	}
	return strings.Join(out, "")
}

// displayGroup trims trailing quality words and a glued bit rate from a
// name for display: "Danubius Rádió HQ" -> "Danubius Rádió".
func displayGroup(name string) string {
	name = strings.TrimSpace(hifiSpelling.ReplaceAllString(name, "HiFi"))
	for {
		name = strings.TrimRight(name, separators)
		cut := strings.LastIndexAny(name, separators)
		if cut <= 0 || !qualityToken(name[cut+1:]) {
			break
		}
		name = name[:cut]
	}
	cut := strings.LastIndexAny(name, separators)
	if match := attachedRate.FindStringSubmatch(name[cut+1:]); match != nil {
		name = name[:cut+1] + match[1]
	}
	return strings.TrimRight(name, separators)
}

// assignGroups gives every stream candidate a channel group, so variants of
// one channel (bit rates, codecs, http/https) can be shown together. A
// Group set earlier (for example by a directory that knows the channel) is
// kept. Candidates without a name are grouped by their URL label. Stations
// of different countries that share a name ("Kiss FM" in Germany and in
// Ukraine) are different groups; clients group by Group and Country.
func assignGroups(list []Candidate) {
	names := map[string]string{}
	keyOf := func(name, country string) string {
		key := groupKey(name)
		if key == "" {
			return ""
		}
		return key + "\x00" + strings.ToLower(strings.TrimSpace(country))
	}
	for i := range list {
		c := &list[i]
		if c.Name == "" && c.Label == "" && c.Kind != "page" && c.Kind != "metadata" {
			c.Label = pathLabel(c.URL)
		}
		if c.Group != "" {
			if key := keyOf(c.Group, c.Country); key != "" {
				if _, ok := names[key]; !ok {
					names[key] = c.Group
				}
			}
		}
	}
	for i := range list {
		c := &list[i]
		if c.Group != "" || c.Kind == "page" || c.Kind == "metadata" {
			continue
		}
		base := c.Name
		if base == "" {
			base = c.Label
		}
		key := keyOf(base, c.Country)
		if key == "" {
			continue
		}
		if existing, ok := names[key]; ok {
			c.Group = existing
			continue
		}
		c.Group = displayGroup(base)
		if c.Group == "" {
			c.Group = base
		}
		names[key] = c.Group
	}
}

// effectivePort is the port a URL connects to.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// sameMount reports whether two candidates are the same mount reached by
// http/https or another port: the host, path and query match, and either
// both use their scheme's default port, or both were verified with the same
// audio format (a server may run different channels on different ports).
func sameMount(a, b Candidate) bool {
	ua, errA := url.Parse(a.URL)
	ub, errB := url.Parse(b.URL)
	if errA != nil || errB != nil || !strings.EqualFold(ua.Hostname(), ub.Hostname()) || ua.EscapedPath() != ub.EscapedPath() || ua.RawQuery != ub.RawQuery {
		return false
	}
	if effectivePort(ua) == effectivePort(ub) || (ua.Port() == "" && ub.Port() == "") {
		return true
	}
	return a.Verified && b.Verified && a.Kind == b.Kind && a.Codec == b.Codec && a.SampleRate == b.SampleRate &&
		a.Channels == b.Channels && closeRate(a.BitRate, b.BitRate)
}

func closeRate(a, b int64) bool {
	if a == 0 || b == 0 {
		return a == b
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return diff*10 <= max(a, b)
}

// better reports whether a should be kept over b when both are the same
// mount: working first, then https, then the earlier (better ranked) one.
func better(a, b Candidate) bool {
	if a.Verified != b.Verified {
		return a.Verified
	}
	return strings.HasPrefix(a.URL, "https:") && !strings.HasPrefix(b.URL, "https:")
}

// foldDuplicates merges candidates that are the same mount, keeping the
// preferred address and listing the others as alternates. The order of the
// kept candidates does not change.
func foldDuplicates(list []Candidate) []Candidate {
	var out []Candidate
	for _, c := range list {
		merged := false
		for i := range out {
			if !sameMount(out[i], c) {
				continue
			}
			keep, drop := out[i], c
			if better(c, out[i]) {
				keep, drop = c, out[i]
				keep.Found = firstNonEmpty(keep.Found, drop.Found)
			}
			keep.Alternates = appendUnique(keep.Alternates, drop.URL)
			for _, alt := range drop.Alternates {
				keep.Alternates = appendUnique(keep.Alternates, alt)
			}
			keep.Name = firstNonEmpty(keep.Name, drop.Name)
			keep.Homepage = firstNonEmpty(keep.Homepage, drop.Homepage)
			keep.Country = firstNonEmpty(keep.Country, drop.Country)
			keep.Group = firstNonEmpty(keep.Group, drop.Group)
			keep.Metadata = firstNonEmpty(keep.Metadata, drop.Metadata)
			keep.MetadataSample = firstNonEmpty(keep.MetadataSample, drop.MetadataSample)
			keep.StreamServer = firstNonEmpty(keep.StreamServer, drop.StreamServer)
			if keep.Directory == nil {
				keep.Directory = drop.Directory
			}
			if keep.DirectoryCodec == "" && keep.DirectoryBitRate == 0 {
				keep.DirectoryCodec, keep.DirectoryBitRate = drop.DirectoryCodec, drop.DirectoryBitRate
			}
			keep.score, keep.match, keep.relevance = max(keep.score, drop.score), max(keep.match, drop.match), max(keep.relevance, drop.relevance)
			out[i] = keep
			merged = true
			break
		}
		if !merged {
			out = append(out, c)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func appendUnique(list []string, value string) []string {
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	if len(list) >= 8 {
		return list
	}
	return append(list, value)
}

// siteOf returns the registrable part of a host name, approximately: the
// last two labels, or three under a two-letter country domain with a
// generic second level ("example.co.uk", "radio.com.ua").
func siteOf(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if net.ParseIP(host) != nil {
		return host
	}
	labels := strings.Split(host, ".")
	if len(labels) <= 2 {
		return host
	}
	n := 2
	switch labels[len(labels)-2] {
	case "co", "com", "net", "org", "gov", "edu", "ac", "or", "ne", "go", "in":
		if len(labels[len(labels)-1]) == 2 {
			n = 3
		}
	}
	return strings.Join(labels[len(labels)-n:], ".")
}

// hostOf returns the host name of a URL, or "".
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

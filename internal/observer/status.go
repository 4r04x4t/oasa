// Package observer reads the public status pages of other people's Icecast
// and SHOUTcast servers: their mounts, listener counts and current titles.
// It never uses /admin/ pages or credentials, and never reads audio.
package observer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/metadata"
)

// Status page kinds, detected from the base URL.
const (
	KindAuto          = "auto"
	KindIcecastJSON   = "icecast-json"
	KindIcecastHTML   = "icecast-html"
	KindShoutcast2    = "shoutcast2"
	KindShoutcast2SID = "shoutcast2-sid"
	KindShoutcast1    = "shoutcast1"
	KindCentova       = "centova"
)

// Kinds lists the detectable kinds in detection order (Centova is only used
// when the base URL names its rpc.php).
var Kinds = []string{KindIcecastJSON, KindShoutcast2, KindShoutcast2SID, KindIcecastHTML, KindShoutcast1}

// ValidKind reports whether kind may be stored.
func ValidKind(kind string) bool {
	switch kind {
	case KindAuto, KindIcecastJSON, KindIcecastHTML, KindShoutcast2, KindShoutcast2SID, KindShoutcast1, KindCentova:
		return true
	}
	return false
}

// Mount is one stream as a status page describes it. Unknown numbers are 0
// and unknown text is "".
type Mount struct {
	Mount       string `json:"mount"`
	ListenURL   string `json:"listen_url"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Genre       string `json:"genre"`
	Codec       string `json:"codec"`
	ContentType string `json:"content_type"`
	// Bitrate is in kbit/s.
	Bitrate     int    `json:"bitrate"`
	SampleRate  int    `json:"sample_rate"`
	Channels    int    `json:"channels"`
	Listeners   int    `json:"listeners"`
	Peak        int    `json:"peak"`
	Title       string `json:"title"`
	StreamStart string `json:"stream_start"`
	ServerURL   string `json:"server_url"`
}

// ErrNotRecognized means the body is not a status page of the expected kind.
var ErrNotRecognized = errors.New("not a recognized status page")

// maxMounts bounds what one status page may add.
const maxMounts = 500

// Parse reads a status page body of the given kind. base is the server's
// base URL; listen URLs are built from it.
func Parse(kind string, base *url.URL, body []byte) ([]Mount, error) {
	body = utf8Page(body)
	var mounts []Mount
	var err error
	switch kind {
	case KindIcecastJSON:
		mounts, err = ParseIcecastJSON(base, body)
	case KindIcecastHTML:
		mounts, err = ParseIcecastHTML(base, body)
	case KindShoutcast2, KindShoutcast2SID:
		mounts, err = ParseShoutcast2(base, body)
	case KindShoutcast1:
		mounts, err = ParseShoutcast1(base, body)
	case KindCentova:
		mounts, err = ParseCentova(base, body)
	default:
		return nil, fmt.Errorf("unknown status kind %q", kind)
	}
	if err != nil {
		return nil, err
	}
	if len(mounts) > maxMounts {
		mounts = mounts[:maxMounts]
	}
	for i := range mounts {
		mounts[i].clean()
	}
	sort.SliceStable(mounts, func(i, j int) bool { return mounts[i].Mount < mounts[j].Mount })
	return mounts, nil
}

// utf8Page returns a status page as UTF-8. Servers repeat title bytes as the
// source sent them, so a page may hold a title in Windows-1252: each piece of
// text between quotes, tags and line breaks is decoded on its own by the rule
// for titles read from the audio, which leaves the UTF-8 titles of the
// page's other mounts alone.
func utf8Page(body []byte) []byte {
	if utf8.Valid(body) {
		return body
	}
	out := make([]byte, 0, len(body)+len(body)/8)
	for len(body) > 0 {
		n := bytes.IndexAny(body, "\"<>\n")
		if n < 0 {
			n = len(body)
		}
		out = append(out, metadata.DecodeBytes(body[:n])...)
		if n < len(body) {
			out = append(out, body[n])
			n++
		}
		body = body[n:]
	}
	return out
}

func cleanText(value string, limit int) string {
	value = strings.ToValidUTF8(value, "�")
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > limit {
		value = value[:limit]
		for !utf8.ValidString(value) {
			value = value[:len(value)-1]
		}
	}
	return value
}

func (m *Mount) clean() {
	m.Mount = cleanText(m.Mount, 300)
	m.ListenURL = cleanText(m.ListenURL, 2048)
	m.Name = cleanText(m.Name, 300)
	m.Description = cleanText(m.Description, 1000)
	m.Genre = cleanText(m.Genre, 200)
	m.ContentType = strings.ToLower(cleanText(m.ContentType, 100))
	m.Title = cleanText(m.Title, 1000)
	m.StreamStart = cleanText(m.StreamStart, 100)
	m.ServerURL = cleanText(m.ServerURL, 2048)
	if m.ServerURL != "" {
		if u, err := url.Parse(m.ServerURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
			m.ServerURL = ""
		}
	}
	if m.Codec == "" {
		m.Codec = CodecOf(m.ContentType)
	}
	m.Codec = cleanText(m.Codec, 40)
	for _, n := range []*int{&m.Bitrate, &m.SampleRate, &m.Channels, &m.Listeners, &m.Peak} {
		if *n < 0 || *n > 100_000_000 {
			*n = 0
		}
	}
	if m.Bitrate > 100_000 {
		m.Bitrate /= 1000 // reported in bit/s
	}
}

// CodecOf names the codec of a stream content type.
func CodecOf(contentType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0])) {
	case "audio/mpeg", "audio/mp3", "audio/mpeg3":
		return "mp3"
	case "audio/aac", "audio/aacp", "audio/x-aac", "audio/mp4", "audio/x-m4a":
		return "aac"
	case "application/ogg", "audio/ogg", "audio/x-ogg", "audio/vorbis":
		return "ogg"
	case "audio/opus":
		return "opus"
	case "audio/flac", "audio/x-flac":
		return "flac"
	case "audio/webm", "video/webm":
		return "webm"
	}
	return ""
}

// listenURL builds a mount's address: the reported one when it is on the
// base URL's host, otherwise the mount path under the base URL (Icecast
// often reports its internal "localhost" address).
func listenURL(base *url.URL, reported, mount string) string {
	if reported != "" {
		if u, err := url.Parse(reported); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil &&
			strings.EqualFold(u.Hostname(), base.Hostname()) {
			return u.String()
		}
	}
	if mount == "" {
		return ""
	}
	dir := base.Path[:strings.LastIndex(base.Path, "/")+1]
	if dir == "" {
		dir = "/"
	}
	u := url.URL{Scheme: base.Scheme, Host: base.Host, Path: dir + strings.TrimPrefix(mount, "/")}
	return u.String()
}

func mountOf(listen string) string {
	u, err := url.Parse(listen)
	if err != nil || u.Path == "" {
		return ""
	}
	return u.Path
}

// ---- Icecast 2.4+ status-json.xsl ----

// ParseIcecastJSON reads status-json.xsl. "source" may be one object or an
// array, or missing when no source is connected. Older Icecast versions
// write invalid JSON for empty fields; RepairJSON fixes the known forms.
func ParseIcecastJSON(base *url.URL, body []byte) ([]Mount, error) {
	body = bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if !json.Valid(body) {
		body = RepairJSON(body)
	}
	var doc struct {
		Icestats map[string]json.RawMessage `json:"icestats"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Icestats == nil {
		return nil, ErrNotRecognized
	}
	raw, ok := doc.Icestats["source"]
	if !ok || string(raw) == "null" {
		return []Mount{}, nil
	}
	var sources []map[string]any
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
		if err := json.Unmarshal(raw, &sources); err != nil {
			return nil, ErrNotRecognized
		}
	} else {
		var one map[string]any
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, ErrNotRecognized
		}
		sources = []map[string]any{one}
	}
	mounts := make([]Mount, 0, len(sources))
	for _, s := range sources {
		if s == nil {
			continue
		}
		reported := str(s, "listenurl")
		m := Mount{
			Mount:       mountOf(reported),
			Name:        str(s, "server_name"),
			Description: str(s, "server_description"),
			Genre:       str(s, "genre"),
			ContentType: str(s, "server_type"),
			Bitrate:     num(s, "bitrate", "audio_bitrate", "ice-bitrate"),
			SampleRate:  num(s, "samplerate", "audio_samplerate", "ice-samplerate"),
			Channels:    num(s, "channels", "audio_channels", "ice-channels"),
			Listeners:   num(s, "listeners"),
			Peak:        num(s, "listener_peak"),
			Title:       str(s, "title"),
			StreamStart: str(s, "stream_start_iso8601", "stream_start"),
			ServerURL:   str(s, "server_url"),
		}
		if artist := str(s, "artist"); artist != "" && m.Title != "" && !strings.Contains(m.Title, artist) {
			m.Title = artist + " - " + m.Title
		} else if m.Title == "" {
			m.Title = str(s, "yp_currently_playing")
		}
		if info := str(s, "audio_info"); info != "" {
			for _, part := range strings.Split(info, ";") {
				key, value, _ := strings.Cut(part, "=")
				n, _ := strconv.Atoi(strings.TrimSpace(value))
				switch strings.TrimSpace(strings.ToLower(key)) {
				case "bitrate", "ice-bitrate":
					if m.Bitrate == 0 {
						m.Bitrate = n
					}
				case "samplerate", "ice-samplerate":
					if m.SampleRate == 0 {
						m.SampleRate = n
					}
				case "channels", "ice-channels":
					if m.Channels == 0 {
						m.Channels = n
					}
				}
			}
		}
		if m.Mount == "" {
			continue
		}
		m.ListenURL = listenURL(base, reported, m.Mount)
		mounts = append(mounts, m)
	}
	return mounts, nil
}

// str returns the first non-empty value among keys as text.
func str(m map[string]any, keys ...string) string {
	for _, key := range keys {
		switch v := m[key].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return v
			}
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	return ""
}

// num returns the first numeric value among keys; numbers may be strings.
func num(m map[string]any, keys ...string) int {
	for _, key := range keys {
		switch v := m[key].(type) {
		case float64:
			if !math.IsNaN(v) && v >= 0 && v < 1e9 {
				return int(v)
			}
		case string:
			v = strings.TrimSpace(v)
			if i := strings.IndexFunc(v, func(r rune) bool { return r < '0' || r > '9' }); i > 0 {
				v = v[:i]
			}
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				return n
			}
		}
	}
	return 0
}

// RepairJSON fixes the invalid JSON older Icecast status-json.xsl writes:
// empty values (`"title":,`), a bare `-`, unescaped quotes and control
// characters inside strings, invalid escapes and trailing commas. Valid
// input passes through unchanged.
//
// An unescaped quote is told from a closing one by what follows: a key ends
// before ":", a value before "}" or "]", or before "," when a well-formed
// next member follows (a `"key":` in an object, a value in an array). So
// `"title":"Song "Live", 2020",` keeps the whole title.
func RepairJSON(in []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(in) + 64)
	skip := func(i int) int {
		for ; i < len(in); i++ {
			switch in[i] {
			case ' ', '\t', '\r', '\n':
				continue
			}
			return i
		}
		return i
	}
	at := func(i int) byte {
		if i < len(in) {
			return in[i]
		}
		return 0
	}
	nextSignificant := func(i int) byte { return at(skip(i)) }
	// nextKey reports whether a `"key":` starts at i (after spaces).
	nextKey := func(i int) bool {
		i = skip(i)
		if at(i) != '"' {
			return false
		}
		for j := i + 1; j < len(in) && j < i+200; j++ {
			switch in[j] {
			case '\\':
				j++
			case '"':
				return nextSignificant(j+1) == ':'
			case '\n', '{', '}', '[', ']':
				return false
			}
		}
		return false
	}
	// closes reports whether the quote at i ends the current string.
	var stack []byte
	isKey := false
	closes := func(i int) bool {
		j := skip(i + 1)
		next := at(j)
		inArray := len(stack) > 0 && stack[len(stack)-1] == '['
		if isKey {
			return next == ':'
		}
		switch next {
		case 0:
			return true
		case '}', ']':
			after := nextSignificant(j + 1)
			return after == ',' || after == '}' || after == ']' || after == 0
		case ',':
			if after := nextSignificant(j + 1); after == '}' || after == ']' || after == 0 {
				return true // a trailing comma
			}
			if inArray {
				after := nextSignificant(j + 1)
				return after != 0 && strings.IndexByte(`{["-0123456789tfn`, after) >= 0
			}
			return nextKey(j + 1)
		}
		return false
	}
	inString := false
	expectKey := false
	for i := 0; i < len(in); i++ {
		c := in[i]
		if inString {
			switch {
			case c == '\\':
				if i+1 < len(in) && strings.IndexByte(`"\/bfnrtu`, in[i+1]) >= 0 {
					out.WriteByte(c)
					out.WriteByte(in[i+1])
					i++
				} else {
					out.WriteString(`\\`)
				}
			case c == '"':
				if closes(i) {
					inString = false
					out.WriteByte(c)
				} else {
					out.WriteString(`\"`)
				}
			case c < 0x20:
				fmt.Fprintf(&out, `\u%04x`, c)
			default:
				out.WriteByte(c)
			}
			continue
		}
		switch c {
		case '"':
			inString = true
			isKey = expectKey && len(stack) > 0 && stack[len(stack)-1] == '{'
			expectKey = false
			out.WriteByte(c)
		case '{', '[':
			stack = append(stack, c)
			expectKey = c == '{'
			out.WriteByte(c)
		case '}', ']':
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			out.WriteByte(c)
		case ':':
			expectKey = false
			out.WriteByte(c)
			next := nextSignificant(i + 1)
			if next == ',' || next == '}' || next == ']' || next == 0 {
				out.WriteString("null")
			} else if next == '-' {
				// A bare "-" (no digits) is an empty value too.
				j := i + 1
				for j < len(in) && in[j] != '-' {
					j++
				}
				if after := nextSignificant(j + 1); after == ',' || after == '}' || after == ']' || after == 0 {
					out.WriteString("null")
					i = j
				}
			}
		case ',':
			if next := nextSignificant(i + 1); next == '}' || next == ']' {
				continue
			}
			expectKey = len(stack) > 0 && stack[len(stack)-1] == '{'
			out.WriteByte(c)
		default:
			out.WriteByte(c)
		}
	}
	return out.Bytes()
}

// ---- Older Icecast status.xsl (HTML) ----

var (
	mountHeading = regexp.MustCompile(`(?i)<h3[^>]*>\s*Mount\s*Point\s*:?\s*([^<]*?)\s*</h3>`)
	labelValue   = regexp.MustCompile(`(?is)<td[^>]*>\s*([A-Za-z][A-Za-z ()]{1,40}?)\s*:\s*</td>\s*<td[^>]*>(.*?)</td>`)
	anyTag       = regexp.MustCompile(`(?s)<[^>]*>`)
	// icecastPage is the title or heading of Icecast's own status page; an
	// empty page is accepted only with it, not for any page that mentions
	// Icecast (a station's web site saying "powered by Icecast").
	icecastPage = regexp.MustCompile(`(?is)<(title|h1|h2)[^>]*>[^<]*(icecast streaming media server|icecast2? status)[^<]*</`)
)

// ParseIcecastHTML reads the HTML table of status.xsl in Icecast 2.3 and
// 2.4. It looks only for "Mount Point" headings and "Label:" / value cells,
// so layout changes between versions do not matter.
func ParseIcecastHTML(base *url.URL, body []byte) ([]Mount, error) {
	text := string(body)
	if !strings.Contains(strings.ToLower(text), "icecast") && !mountHeading.MatchString(text) {
		return nil, ErrNotRecognized
	}
	headings := mountHeading.FindAllStringSubmatchIndex(text, -1)
	if len(headings) == 0 {
		if icecastPage.MatchString(text) {
			return []Mount{}, nil
		}
		return nil, ErrNotRecognized
	}
	var mounts []Mount
	for i, h := range headings {
		end := len(text)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		mount := html.UnescapeString(text[h[2]:h[3]])
		if !strings.HasPrefix(mount, "/") {
			continue
		}
		m := Mount{Mount: mount}
		for _, kv := range labelValue.FindAllStringSubmatch(text[h[1]:end], -1) {
			value := strings.TrimSpace(html.UnescapeString(anyTag.ReplaceAllString(kv[2], " ")))
			n, _ := strconv.Atoi(strings.Fields(value + " 0")[0])
			switch strings.ToLower(strings.Join(strings.Fields(kv[1]), " ")) {
			case "stream name", "stream title":
				m.Name = value
			case "stream description", "stream desc":
				m.Description = value
			case "content type":
				m.ContentType = value
			case "stream genre", "genre":
				m.Genre = value
			case "stream url", "stream homepage":
				m.ServerURL = value
			case "current song", "currently playing", "current track":
				m.Title = value
			case "current listeners", "listeners", "listeners (current)":
				m.Listeners = n
			case "peak listeners", "listeners (peak)":
				m.Peak = n
			case "bitrate":
				m.Bitrate = n
			case "mount started", "stream started", "mount start":
				m.StreamStart = value
			}
		}
		m.ListenURL = listenURL(base, "", mount)
		mounts = append(mounts, m)
	}
	return mounts, nil
}

// ---- SHOUTcast v2 /statistics?json=1 and /stats?sid=N&json=1 ----

// ParseShoutcast2 reads both SHOUTcast v2 JSON forms: the "streams" array of
// /statistics and the single stream object of /stats?sid=N. /statistics also
// lists configured streams that are off the air; those are left out.
func ParseShoutcast2(base *url.URL, body []byte) ([]Mount, error) {
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(body), &doc); err != nil {
		return nil, ErrNotRecognized
	}
	var streams []map[string]any
	single := false
	if list, ok := doc["streams"].([]any); ok {
		for _, item := range list {
			if s, ok := item.(map[string]any); ok {
				streams = append(streams, s)
			}
		}
	} else if _, ok := doc["songtitle"]; ok {
		streams, single = append(streams, doc), true
	} else if _, ok := doc["currentlisteners"]; ok {
		if _, total := doc["totalstreams"]; !total {
			streams, single = append(streams, doc), true
		}
	} else {
		return nil, ErrNotRecognized
	}
	mounts := make([]Mount, 0, len(streams))
	for i, s := range streams {
		if strings.TrimSpace(str(s, "streamstatus")) == "0" && num(s, "backupstatus") != 1 {
			continue // no source connected, not even a backup one
		}
		sid := num(s, "id")
		if n, err := strconv.Atoi(base.Query().Get("sid")); single && sid == 0 && err == nil && n > 0 {
			// /stats?sid=N describes stream N.
			sid = n
		}
		if sid == 0 {
			sid = i + 1
		}
		path := str(s, "streampath")
		mount := path
		if mount == "" || mount == "/" {
			mount = "/stream/" + strconv.Itoa(sid) + "/"
		}
		m := Mount{
			Mount:       mount,
			Name:        str(s, "servertitle"),
			Genre:       str(s, "servergenre"),
			ContentType: str(s, "content"),
			Bitrate:     num(s, "bitrate"),
			SampleRate:  num(s, "samplerate"),
			Listeners:   num(s, "currentlisteners"),
			Peak:        num(s, "peaklisteners"),
			Title:       str(s, "songtitle"),
			ServerURL:   str(s, "serverurl"),
		}
		m.ListenURL = listenURL(base, "", mount)
		mounts = append(mounts, m)
	}
	return mounts, nil
}

// ---- SHOUTcast v1 /7.html ----

var bodyText = regexp.MustCompile(`(?is)<body[^>]*>(.*?)</body>`)

// ParseShoutcast1 reads /7.html: CURRENTLISTENERS, STREAMSTATUS,
// PEAKLISTENERS, MAXLISTENERS, UNIQUELISTENERS, BITRATE, SONGTITLE. The
// title may itself contain commas.
func ParseShoutcast1(base *url.URL, body []byte) ([]Mount, error) {
	text := string(body)
	if match := bodyText.FindStringSubmatch(text); match != nil {
		text = match[1]
	}
	text = strings.TrimSpace(html.UnescapeString(anyTag.ReplaceAllString(text, "")))
	fields := strings.SplitN(text, ",", 7)
	if len(fields) != 7 {
		return nil, ErrNotRecognized
	}
	numbers := make([]int, 6)
	for i := 0; i < 6; i++ {
		n, err := strconv.Atoi(strings.TrimSpace(fields[i]))
		if err != nil || n < 0 {
			return nil, ErrNotRecognized
		}
		numbers[i] = n
	}
	if numbers[1] == 0 {
		return []Mount{}, nil // no source connected
	}
	mount := "/;"
	return []Mount{{Mount: mount, ListenURL: listenURL(base, "", mount), Listeners: numbers[0], Peak: numbers[2],
		Bitrate: numbers[5], Title: fields[6]}}, nil
}

// ---- Centova Cast rpc.php?m=streaminfo.get ----

// ParseCentova reads the public Centova Cast stream information.
func ParseCentova(base *url.URL, body []byte) ([]Mount, error) {
	var doc struct {
		Type string           `json:"type"`
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &doc); err != nil || doc.Type != "result" {
		return nil, ErrNotRecognized
	}
	var mounts []Mount
	for _, d := range doc.Data {
		listen := str(d, "tuneinurl", "directtuneinurl", "proxytuneinurl")
		mount := str(d, "mountpoint")
		if mount == "" {
			mount = mountOf(listen)
		}
		if mount == "" {
			mount = "/"
		}
		title := str(d, "song")
		if track, ok := d["track"].(map[string]any); ok && title == "" {
			title = strings.Trim(str(track, "artist")+" - "+str(track, "title"), " -")
		}
		m := Mount{Mount: mount, Name: str(d, "title"), Bitrate: num(d, "bitrate"), Listeners: num(d, "listeners"),
			Peak: num(d, "listenerpeak", "peaklisteners"), Title: title, Codec: strings.ToLower(str(d, "tuneinformat")),
			ServerURL: str(d, "url")}
		if m.Codec == "aacplus" || m.Codec == "aacpp" {
			m.Codec = "aac"
		}
		u, err := url.Parse(listen)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil && u.Host != "" &&
			(strings.EqualFold(u.Hostname(), base.Hostname()) || !internalHost(u.Hostname()) || internalHost(base.Hostname())) {
			m.ListenURL = u.String()
		}
		mounts = append(mounts, m)
	}
	if mounts == nil {
		mounts = []Mount{}
	}
	return mounts, nil
}

// internalHost reports whether a host is plainly not on the public internet:
// a loopback, private, link-local, shared or unspecified IP address, or a
// local name. Centova reports its listen URLs on other hosts than the panel,
// so they cannot be held to the panel's host; this keeps a hostile panel
// from pointing OASA (and the stations made from its mounts) inward. A panel
// that is itself internal (OASA_STREAM_FINDER_ALLOW_PRIVATE) may name
// internal hosts.
func internalHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() ||
			addr.IsMulticast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
			netip.MustParsePrefix("100.64.0.0/10").Contains(addr) || netip.MustParsePrefix("0.0.0.0/8").Contains(addr)
	}
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa", ".intranet", ".corp"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

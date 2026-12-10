package streamfind

import (
	"bytes"
	"context"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Variant is one rendition of an HLS master playlist.
type Variant struct {
	URL            string `json:"url,omitempty"`
	BitRate        int64  `json:"bit_rate,omitempty"`
	AverageBitRate int64  `json:"average_bit_rate,omitempty"`
	Codecs         string `json:"codecs,omitempty"`
	Name           string `json:"name,omitempty"`
}

// hlsAttributes splits an HLS attribute list (RFC 8216, section 4.2) into
// upper-case keys and unquoted values. Keys are matched whole, so
// AVERAGE-BANDWIDTH is never read as BANDWIDTH.
func hlsAttributes(list string) map[string]string {
	out := map[string]string{}
	for strings.TrimSpace(list) != "" {
		eq := strings.IndexByte(list, '=')
		if eq < 0 {
			break
		}
		key := strings.ToUpper(strings.TrimSpace(list[:eq]))
		rest := strings.TrimLeft(list[eq+1:], " ")
		var value string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				value, rest = rest[1:], ""
			} else {
				value, rest = rest[1:1+end], rest[2+end:]
			}
			if comma := strings.IndexByte(rest, ','); comma >= 0 {
				rest = rest[comma+1:]
			} else {
				rest = ""
			}
		} else if comma := strings.IndexByte(rest, ','); comma >= 0 {
			value, rest = rest[:comma], rest[comma+1:]
		} else {
			value, rest = rest, ""
		}
		if _, duplicate := out[key]; !duplicate && key != "" {
			out[key] = strings.TrimSpace(value)
		}
		list = rest
	}
	return out
}

// decimalRate parses a decimal bit rate; anything malformed or above
// 1 Gbit/s is treated as unknown.
func decimalRate(value string) int64 {
	if value == "" || len(value) > 10 {
		return 0
	}
	var n int64
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int64(r-'0')
	}
	if n > 1e9 {
		return 0
	}
	return n
}

// hlsPlaylist is what was learned from a master or media playlist.
type hlsPlaylist struct {
	Variants []Variant
	// Name comes from a NAME attribute or a title in EXT-X-SESSION-DATA.
	Name string
	// Titles is true when a media playlist carries track titles in
	// EXT-X-DATERANGE attributes.
	Titles   bool
	Segments []string
}

// parseHLS reads an HLS playlist. Variants are ordered best first.
func parseHLS(base *url.URL, body []byte) hlsPlaylist {
	var out hlsPlaylist
	lines := strings.Split(strings.ReplaceAll(string(body), "\r", ""), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := hlsAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := Variant{BitRate: decimalRate(attrs["BANDWIDTH"]), AverageBitRate: decimalRate(attrs["AVERAGE-BANDWIDTH"]),
				Codecs: cleanText(attrs["CODECS"], 60), Name: cleanText(attrs["NAME"], 100)}
			for j := i + 1; j < len(lines); j++ {
				next := strings.TrimSpace(lines[j])
				if strings.HasPrefix(next, "#EXT-X-STREAM-INF:") {
					break
				}
				if next == "" || strings.HasPrefix(next, "#") {
					continue
				}
				if u, ok := resolve(base, next); ok {
					v.URL = u.String()
				}
				i = j
				break
			}
			if len(out.Variants) < 20 {
				out.Variants = append(out.Variants, v)
			}
			if out.Name == "" && v.Name != "" {
				out.Name = v.Name
			}
		case strings.HasPrefix(line, "#EXT-X-SESSION-DATA:"):
			attrs := hlsAttributes(strings.TrimPrefix(line, "#EXT-X-SESSION-DATA:"))
			id := strings.ToLower(attrs["DATA-ID"])
			if strings.HasSuffix(id, ".title") || strings.HasSuffix(id, ".name") {
				if value := cleanText(attrs["VALUE"], 100); value != "" {
					out.Name = value
				}
			}
		case strings.HasPrefix(line, "#EXT-X-DATERANGE:"):
			upper := strings.ToUpper(line)
			if strings.Contains(upper, "X-TITLE=") || strings.Contains(upper, "X-ARTIST=") || strings.Contains(upper, "X-STREAMTITLE=") {
				out.Titles = true
			}
		case line != "" && !strings.HasPrefix(line, "#"):
			if u, ok := resolve(base, line); ok && len(out.Segments) < 3 {
				out.Segments = append(out.Segments, u.String())
			}
		}
	}
	sort.SliceStable(out.Variants, func(a, b int) bool { return out.Variants[a].BitRate > out.Variants[b].BitRate })
	return out
}

// hlsInfo summarizes the best variant of an HLS master playlist.
func hlsInfo(body []byte) (bandwidth int64, codecs string) {
	list := parseHLS(&url.URL{Scheme: "https", Host: "hls.invalid", Path: "/"}, body).Variants
	if len(list) == 0 {
		return 0, ""
	}
	return list[0].BitRate, list[0].Codecs
}

// hlsTitles looks for track titles in an HLS stream at bounded cost: at
// most two more playlists (a variant's media playlist, following one more
// master level, as some servers add a session id that way) and the first
// 32 KiB of one segment, where an ID3 tag with a title frame may sit. It
// returns "" when the check could not be completed.
func (f *Finder) hlsTitles(ctx context.Context, playlist hlsPlaylist, ua string) string {
	for level := 0; level < 3; level++ {
		if playlist.Titles {
			return MetadataHLSDateRange
		}
		if len(playlist.Variants) > 0 {
			if level == 2 {
				return ""
			}
			// The smallest variant is the cheapest to read.
			next := playlist.Variants[len(playlist.Variants)-1].URL
			if next == "" {
				return ""
			}
			resp, err := f.Fetcher.get(ctx, next, ua, 128<<10, 4*time.Second, "application/vnd.apple.mpegurl,*/*;q=0.5")
			if err != nil || !isHLS(resp.Body) {
				return ""
			}
			playlist = parseHLS(resp.URL, resp.Body)
			continue
		}
		if len(playlist.Segments) == 0 {
			return ""
		}
		segment, err := f.Fetcher.get(ctx, playlist.Segments[0], ua, 32<<10, 4*time.Second, "*/*")
		if err != nil {
			return ""
		}
		if id3HasTitle(segment.Body) {
			return MetadataHLSID3
		}
		return MetadataNone
	}
	return ""
}

// id3HasTitle reports whether data contains an ID3v2 tag with a title or
// stream title frame. Timestamp-only tags (PRIV) do not count.
func id3HasTitle(data []byte) bool {
	start := bytes.Index(data, []byte("ID3"))
	if start < 0 || start+10 > len(data) {
		return false
	}
	size := int(data[start+6]&0x7f)<<21 | int(data[start+7]&0x7f)<<14 | int(data[start+8]&0x7f)<<7 | int(data[start+9]&0x7f)
	end := min(start+10+size, len(data))
	tag := data[start+10 : end]
	return bytes.Contains(tag, []byte("TIT2")) || bytes.Contains(tag, []byte("TPE1")) || bytes.Contains(tag, []byte("StreamTitle"))
}

package streamfind

import (
	"bytes"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Values of Candidate.Metadata: where track titles can be read, as far as the
// probe could tell.
const (
	// MetadataICY: ICY StreamTitle with text (OASA records these).
	MetadataICY = "icy"
	// MetadataICYEmpty: ICY metadata is sent but StreamTitle was empty.
	MetadataICYEmpty = "icy-empty"
	// MetadataICYStation: StreamTitle holds only the station name or a web
	// address, not a track.
	MetadataICYStation = "icy-station"
	// MetadataICYUnknown: icy-metaint is announced but no title block was
	// seen within the probe.
	MetadataICYUnknown = "icy-unknown"
	// MetadataOgg: titles in Ogg (Vorbis comment) headers.
	MetadataOgg = "ogg"
	// MetadataHLSDateRange: titles in EXT-X-DATERANGE playlist tags.
	MetadataHLSDateRange = "hls-daterange"
	// MetadataHLSID3: titles in ID3 tags of HLS segments.
	MetadataHLSID3 = "hls-id3"
	// MetadataNone: the stream carries no title metadata that was found.
	MetadataNone = "none"
)

// latin1 turns bytes that are not valid UTF-8 into text, reading them as
// ISO 8859-1, which many ICY servers send.
func latin1(value string) string {
	if utf8.ValidString(value) {
		return value
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		b.WriteRune(rune(value[i]))
	}
	return b.String()
}

// splitICY separates audio from interleaved ICY metadata blocks. It returns
// the audio bytes and the StreamTitle values seen in order (an empty string
// when StreamTitle is sent but empty).
func splitICY(data []byte, interval int) (audio []byte, titles []string) {
	if interval <= 0 {
		return data, nil
	}
	audio = make([]byte, 0, len(data))
	for len(data) > 0 {
		n := min(interval, len(data))
		audio = append(audio, data[:n]...)
		data = data[n:]
		if len(data) == 0 {
			break
		}
		size := int(data[0]) * 16
		data = data[1:]
		if size > len(data) {
			break
		}
		if title, ok := icyStreamTitle(data[:size]); ok {
			titles = append(titles, title)
		}
		data = data[size:]
	}
	return audio, titles
}

func icyStreamTitle(block []byte) (string, bool) {
	block = bytes.TrimRight(block, "\x00")
	const prefix = "StreamTitle='"
	i := bytes.Index(block, []byte(prefix))
	if i < 0 {
		return "", false
	}
	value := block[i+len(prefix):]
	if end := bytes.Index(value, []byte("';")); end >= 0 {
		value = value[:end]
	} else {
		value = bytes.TrimSuffix(value, []byte("'"))
	}
	return cleanText(string(value), 200), true
}

var webAddress = regexp.MustCompile(`(?i)^(https?://)?(www\.)?[a-z0-9-]+(\.[a-z0-9-]+)+(:\d+)?(/\S*)?$`)

// placeholderTitle reports a StreamTitle that names the station or a web
// address instead of a track.
func placeholderTitle(title, station string) bool {
	title = strings.TrimSpace(title)
	if webAddress.MatchString(title) {
		return true
	}
	if station == "" {
		return false
	}
	a, b := strings.Join(words(title), " "), strings.Join(words(station), " ")
	return a != "" && a == b
}

// icyMetadata classifies the StreamTitles found in a probe.
func icyMetadata(titles []string, station string) (kind, sample string) {
	for _, title := range titles {
		if title != "" && !placeholderTitle(title, station) {
			return MetadataICY, title
		}
	}
	for _, title := range titles {
		if title != "" {
			return MetadataICYStation, title
		}
	}
	if len(titles) > 0 {
		return MetadataICYEmpty, ""
	}
	return MetadataICYUnknown, ""
}

// icyInterval reads the icy-metaint header; 0 means none.
func icyInterval(value string) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || n <= 0 || n > 1<<20 {
		return 0
	}
	return n
}

// oggComment returns "artist - title" (or the title alone) from the first
// Vorbis comment header in Ogg data, which covers Vorbis, Opus and FLAC
// streams. ok is false when no TITLE field was found.
func oggComment(data []byte) (sample string, ok bool) {
	field := func(name string) string {
		key := []byte(name + "=")
		for offset := 0; offset+len(key) <= len(data); {
			i := indexFoldASCII(data[offset:], key)
			if i < 0 {
				return ""
			}
			i += offset
			offset = i + 1
			if i < 4 {
				continue
			}
			length := int(binary.LittleEndian.Uint32(data[i-4 : i]))
			if length < len(key) || length > 4096 || length > len(data)-i {
				continue
			}
			return cleanText(latin1(string(data[i+len(key):i+length])), 200)
		}
		return ""
	}
	title := field("TITLE")
	if title == "" {
		return "", false
	}
	if artist := field("ARTIST"); artist != "" {
		return artist + " - " + title, true
	}
	return title, true
}

// indexFoldASCII is bytes.Index ignoring ASCII letter case. Unlike
// bytes.ToUpper it never changes the length of binary data, so the index is
// valid in data itself. key must be upper case ASCII.
func indexFoldASCII(data, key []byte) int {
	if len(key) == 0 {
		return 0
	}
	for i := 0; i+len(key) <= len(data); i++ {
		match := true
		for j, want := range key {
			b := data[i+j]
			if 'a' <= b && b <= 'z' {
				b -= 'a' - 'A'
			}
			if b != want {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

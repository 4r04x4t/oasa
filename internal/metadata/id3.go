package metadata

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Limits of the ID3 reader.
const (
	MaxID3Size   = 256 << 10
	maxID3Frames = 64
	maxID3Value  = 1024
	maxTSTags    = 8
)

// ErrID3Short means the buffer holds only the start of a tag; the size
// returned with it is the whole tag's length.
var ErrID3Short = errors.New("the ID3 tag continues past the data read")

var errID3 = errors.New("invalid ID3 tag")

func synchsafe(b []byte) (int, bool) {
	if len(b) != 4 || b[0]|b[1]|b[2]|b[3] >= 0x80 {
		return 0, false
	}
	return int(b[0])<<21 | int(b[1])<<14 | int(b[2])<<7 | int(b[3]), true
}

// ParseID3 reads an ID3v2.3 or v2.4 tag at the start of b and returns its
// TIT2, TPE1, TALB, TXXX:<description>, COMM, WXXX and PRIV:<owner> values
// (PRIV only for printable text of "com.*" owners, as Triton sends) with
// the total tag size. Tags
// using unsynchronisation, compressed or encrypted frames are not read. When
// b holds only part of the tag, it returns ErrID3Short with the full size.
func ParseID3(b []byte) (map[string]string, int, error) {
	if len(b) < 10 || string(b[:3]) != "ID3" || (b[3] != 3 && b[3] != 4) || b[4] == 0xff {
		return nil, 0, errID3
	}
	version, flags := b[3], b[5]
	size, ok := synchsafe(b[6:10])
	if !ok {
		return nil, 0, errID3
	}
	total := 10 + size
	if flags&0x10 != 0 {
		total += 10
	}
	if total > MaxID3Size {
		return nil, total, errors.New("the ID3 tag is too large")
	}
	if flags&0x80 != 0 {
		return nil, total, errors.New("ID3 unsynchronisation is not supported")
	}
	if len(b) < total {
		return nil, total, ErrID3Short
	}
	pos, end := 10, 10+size
	if flags&0x40 != 0 {
		if pos+4 > end {
			return nil, total, errID3
		}
		var ext int
		if version == 4 {
			if ext, ok = synchsafe(b[pos : pos+4]); !ok || ext < 6 {
				return nil, total, errID3
			}
		} else {
			ext = int(binary.BigEndian.Uint32(b[pos:pos+4])) + 4
		}
		if ext > end-pos {
			return nil, total, errID3
		}
		pos += ext
	}
	frames := map[string]string{}
	count := 0
	for pos+10 <= end && count < maxID3Frames {
		id := b[pos : pos+4]
		if id[0] == 0 {
			break // padding
		}
		for _, c := range id {
			if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
				return frames, total, errID3
			}
		}
		var frameSize int
		if version == 4 {
			if frameSize, ok = synchsafe(b[pos+4 : pos+8]); !ok {
				return frames, total, errID3
			}
		} else {
			frameSize = int(binary.BigEndian.Uint32(b[pos+4 : pos+8]))
		}
		format := b[pos+9]
		pos += 10
		if frameSize < 0 || frameSize > end-pos {
			return frames, total, errID3
		}
		data := b[pos : pos+frameSize]
		pos += frameSize
		count++
		if version == 4 {
			if format&0x0e != 0 { // compressed, encrypted or unsynchronised
				continue
			}
			if format&0x01 != 0 { // data length indicator
				if len(data) < 4 {
					continue
				}
				data = data[4:]
			}
		} else {
			if format&0xc0 != 0 { // compressed or encrypted
				continue
			}
			if format&0x20 != 0 { // grouping identity
				if len(data) < 1 {
					continue
				}
				data = data[1:]
			}
		}
		switch name := string(id); name {
		case "TIT2", "TPE1", "TALB":
			// An empty title frame is kept as "": a source that clears its
			// title (an ad, a station ID) ends the previous track.
			if value := id3Text(data); value != "" {
				frames[name] = value
			} else if _, seen := frames[name]; !seen {
				frames[name] = ""
			}
		case "TXXX":
			if description, value, ok := id3UserText(data); ok && description != "" {
				frames["TXXX:"+description] = value
			}
		case "COMM":
			// Encoding, a 3-byte language, then description and text.
			if len(data) > 4 {
				if _, value, ok := id3UserText(append([]byte{data[0]}, data[4:]...)); ok && value != "" {
					frames["COMM"] = value
				}
			}
		case "WXXX":
			// The description uses the encoding; the URL is Latin-1.
			if len(data) > 1 {
				if _, rest, ok := splitTerminated(data[0], data[1:]); ok {
					if value, ok := decodeID3(0, bytes.TrimRight(rest, "\x00")); ok && value != "" {
						frames["WXXX"] = value
					}
				}
			}
		case "PRIV":
			// Only printable text of Triton-style "com.*" owners.
			if owner, value, ok := bytes.Cut(data, []byte{0}); ok && bytes.HasPrefix(owner, []byte("com.")) && len(owner) <= 64 {
				if text, ok := printableText(value); ok {
					frames["PRIV:"+string(owner)] = text
				}
			}
		}
	}
	return frames, total, nil
}

// printableText returns b as text when it is valid UTF-8 without control
// characters (a trailing NUL is allowed).
func printableText(b []byte) (string, bool) {
	b = bytes.TrimRight(b, "\x00")
	if len(b) == 0 || len(b) > maxID3Value || !utf8.Valid(b) {
		return "", false
	}
	for _, r := range string(b) {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return cleanID3(string(b)), true
}

// splitTerminated splits data at the first terminator of the encoding.
func splitTerminated(encoding byte, data []byte) ([]byte, []byte, bool) {
	if encoding == 1 || encoding == 2 {
		for i := 0; i+1 < len(data); i += 2 {
			if data[i] == 0 && data[i+1] == 0 {
				return data[:i], data[i+2:], true
			}
		}
		return data, nil, false
	}
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return data[:i], data[i+1:], true
	}
	return data, nil, false
}

// decodeDeclaredUTF8 decodes the text of a frame that declares UTF-8. Text
// with a multi-byte character is UTF-8 and loses only its broken bytes. Any
// other text follows the rule of the other title sources (Latin-1 under the
// wrong label), unless all that is wrong is a character cut at its end.
func decodeDeclaredUTF8(data []byte) string {
	if text := strings.ToValidUTF8(string(data), ""); utf8.RuneCountInString(text) < len(text) {
		return text
	}
	head := bytes.IndexFunc(data, func(r rune) bool { return r >= utf8.RuneSelf })
	if head < 0 {
		return string(data)
	}
	// A single byte left of a character counts as cut when it starts an
	// accented Latin letter (C2 to C5) or typographic punctuation (E2); the
	// others are far more likely Latin-1 letters ("Beyoncé").
	cut := bytes.TrimRight(data[head:], " ")
	if !utf8.FullRune(cut) && (len(cut) > 1 || bytes.IndexByte([]byte("\xc2\xc3\xc4\xc5\xe2"), cut[0]) >= 0) {
		return string(data[:head])
	}
	return DecodeBytes(data)
}

func decodeID3(encoding byte, data []byte) (string, bool) {
	var text string
	switch encoding {
	case 0:
		// Tags often call UTF-8 or Windows-1252 text Latin-1.
		text = DecodeBytes(data)
	case 3:
		text = decodeDeclaredUTF8(data)
	case 1, 2:
		bigEndian := encoding == 2
		if encoding == 1 {
			if len(data) < 2 {
				return "", len(data) == 0
			}
			switch {
			case data[0] == 0xff && data[1] == 0xfe:
				data = data[2:]
			case data[0] == 0xfe && data[1] == 0xff:
				bigEndian, data = true, data[2:]
			}
		}
		if len(data)%2 != 0 {
			data = data[:len(data)-1]
		}
		units := make([]uint16, len(data)/2)
		for i := range units {
			if bigEndian {
				units[i] = binary.BigEndian.Uint16(data[2*i:])
			} else {
				units[i] = binary.LittleEndian.Uint16(data[2*i:])
			}
		}
		text = string(utf16.Decode(units))
	default:
		return "", false
	}
	return cleanID3(text), true
}

// cleanID3 removes control characters, collapses whitespace and limits the
// value to 1024 runes.
func cleanID3(text string) string {
	text = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) > maxID3Value {
		text = string([]rune(text)[:maxID3Value])
	}
	return text
}

// id3Text decodes a text frame; several values (v2.4) are joined with "/".
func id3Text(data []byte) string {
	if len(data) < 1 {
		return ""
	}
	encoding, rest := data[0], data[1:]
	var values []string
	for len(rest) > 0 && len(values) < 16 {
		part, next, _ := splitTerminated(encoding, rest)
		if value, ok := decodeID3(encoding, part); ok && value != "" {
			values = append(values, value)
		}
		rest = next
	}
	return cleanID3(strings.Join(values, "/"))
}

func id3UserText(data []byte) (string, string, bool) {
	if len(data) < 1 {
		return "", "", false
	}
	encoding := data[0]
	description, value, ok := splitTerminated(encoding, data[1:])
	if !ok {
		return "", "", false
	}
	desc, ok1 := decodeID3(encoding, description)
	val, ok2 := decodeID3(encoding, value)
	if part, _, found := splitTerminated(encoding, value); found {
		val, ok2 = decodeID3(encoding, part)
	}
	if utf8.RuneCountInString(desc) > 64 {
		desc = string([]rune(desc)[:64])
	}
	return desc, val, ok1 && ok2
}

// TSID3 finds timed ID3 tags in the start of an MPEG-TS segment: it walks
// 188-byte packets, reads the PAT and PMT, and reassembles the PES packets
// of streams with stream_type 0x15 (metadata). At most 8 tags are returned.
func TSID3(ts []byte) [][]byte {
	tags, _ := tsID3(ts)
	return tags
}

// tsID3 is TSID3 that also reports whether the PMT declares such a stream,
// with or without a tag in this segment.
func tsID3(ts []byte) ([][]byte, bool) {
	start := -1
	for i := 0; i+188 < len(ts) && i < 188; i++ {
		if ts[i] == 0x47 && ts[i+188] == 0x47 {
			start = i
			break
		}
	}
	if start < 0 {
		if len(ts) >= 188 && ts[0] == 0x47 {
			start = 0
		} else {
			return nil, false
		}
	}
	pmtPIDs := map[int]bool{}
	metaPIDs := map[int]bool{}
	pes := map[int][]byte{}
	var tags [][]byte
	finish := func(pid int) {
		if buf := pes[pid]; len(buf) > 0 {
			if tag := pesID3(buf); tag != nil && len(tags) < maxTSTags {
				tags = append(tags, tag)
			}
		}
		delete(pes, pid)
	}
	for pos := start; pos+188 <= len(ts); pos += 188 {
		packet := ts[pos : pos+188]
		if packet[0] != 0x47 {
			break
		}
		unitStart := packet[1]&0x40 != 0
		pid := int(packet[1]&0x1f)<<8 | int(packet[2])
		control := packet[3] >> 4 & 3
		offset := 4
		if control&2 != 0 {
			offset += 1 + int(packet[4])
		}
		if control&1 == 0 || offset >= 188 {
			continue
		}
		payload := packet[offset:]
		switch {
		case pid == 0 && unitStart:
			if section := psiSection(payload, 0); section != nil {
				for i := 8; i+4 <= len(section)-4; i += 4 {
					program := int(section[i])<<8 | int(section[i+1])
					if program != 0 {
						pmtPIDs[int(section[i+2]&0x1f)<<8|int(section[i+3])] = true
					}
				}
			}
		case pmtPIDs[pid] && unitStart:
			if section := psiSection(payload, 2); section != nil && len(section) >= 12 {
				infoLength := int(section[10]&0x0f)<<8 | int(section[11])
				for i := 12 + infoLength; i+5 <= len(section)-4; {
					streamType := section[i]
					elementary := int(section[i+1]&0x1f)<<8 | int(section[i+2])
					esLength := int(section[i+3]&0x0f)<<8 | int(section[i+4])
					if streamType == 0x15 {
						metaPIDs[elementary] = true
					}
					i += 5 + esLength
				}
			}
		case metaPIDs[pid]:
			if unitStart {
				finish(pid)
				pes[pid] = append([]byte(nil), payload...)
			} else if pes[pid] != nil && len(pes[pid]) < MaxID3Size+64 {
				pes[pid] = append(pes[pid], payload...)
			}
		}
	}
	for pid := range pes {
		finish(pid)
	}
	return tags, len(metaPIDs) > 0
}

// psiSection returns a PSI section with the given table_id from a payload
// that starts a unit (pointer field first), or nil.
func psiSection(payload []byte, tableID byte) []byte {
	if len(payload) < 1 {
		return nil
	}
	pointer := int(payload[0])
	if 1+pointer+3 > len(payload) {
		return nil
	}
	section := payload[1+pointer:]
	if section[0] != tableID {
		return nil
	}
	length := int(section[1]&0x0f)<<8 | int(section[2])
	if 3+length > len(section) || length < 9 {
		return nil
	}
	return section[:3+length]
}

// pesID3 returns the ID3 tag carried by a PES packet, or nil.
func pesID3(buf []byte) []byte {
	if len(buf) < 9 || buf[0] != 0 || buf[1] != 0 || buf[2] != 1 {
		return nil
	}
	length := int(buf[4])<<8 | int(buf[5])
	payloadStart := 9 + int(buf[8])
	if payloadStart > len(buf) {
		return nil
	}
	end := len(buf)
	if length > 0 && 6+length < end {
		end = 6 + length
	}
	if payloadStart >= end {
		return nil
	}
	payload := buf[payloadStart:end]
	if len(payload) < 10 || string(payload[:3]) != "ID3" {
		return nil
	}
	return payload
}

package metadata

import "bytes"

// ID3Scanner finds ID3v2 tags inserted into an MP3 or ADTS byte stream
// (Triton and iHeart style in-band metadata). Bytes that are not part of a
// tag are dropped as they arrive; at most one tag (256 KiB) plus a few bytes
// are held, whatever the input. Candidates are checked strictly: "ID3",
// version 3 or 4, a revision other than 0xFF, no unknown flags, syncsafe
// size bytes below 0x80, a size of at most 256 KiB and a plausible first
// frame.
type ID3Scanner struct {
	// tail holds the last bytes of the previous input that may start a
	// header; tag holds a candidate tag being collected, need its size.
	tail []byte
	tag  []byte
	need int
}

// id3Total returns the full size of the tag whose header starts h (at least
// 10 bytes), or false when h is not a strict ID3v2.3/2.4 header.
func id3Total(h []byte) (int, bool) {
	if len(h) < 10 || h[0] != 'I' || h[1] != 'D' || h[2] != '3' || (h[3] != 3 && h[3] != 4) || h[4] == 0xff {
		return 0, false
	}
	flags := h[5]
	if h[3] == 3 && flags&0x1f != 0 || h[3] == 4 && flags&0x0f != 0 {
		return 0, false
	}
	size, ok := synchsafe(h[6:10])
	if !ok || size == 0 {
		return 0, false
	}
	total := 10 + size
	if flags&0x10 != 0 {
		total += 10
	}
	if total > MaxID3Size {
		return 0, false
	}
	return total, true
}

// plausibleFrame checks the first frame ID of a tag when it is available:
// four capitals or digits, or padding.
func plausibleFrame(b []byte) bool {
	if len(b) < 14 || b[5]&0x40 != 0 {
		return true // not known yet, or behind an extended header
	}
	id := b[10:14]
	if id[0] == 0 && id[1] == 0 && id[2] == 0 && id[3] == 0 {
		return true
	}
	for _, c := range id {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// Feed scans the next bytes of the stream and calls onTag with the frames
// of every complete tag found (see ParseID3); tags that do not parse are
// skipped.
func (s *ID3Scanner) Feed(p []byte, onTag func(map[string]string)) {
	for len(p) > 0 {
		if s.need > 0 {
			n := min(s.need-len(s.tag), len(p))
			s.tag = append(s.tag, p[:n]...)
			p = p[n:]
			if len(s.tag) == s.need {
				s.emit(s.tag, onTag)
				s.tag, s.need = s.tag[:0], 0
			}
			continue
		}
		data := p
		if len(s.tail) > 0 {
			data = append(append(make([]byte, 0, len(s.tail)+len(p)), s.tail...), p...)
			s.tail = s.tail[:0]
		}
		p = nil
		for from := 0; ; {
			i := bytes.Index(data[from:], []byte("ID3"))
			if i < 0 {
				// Keep a possible "I" or "ID" at the end for the next input.
				keep := 0
				if n := len(data); n >= 2 && data[n-2] == 'I' && data[n-1] == 'D' {
					keep = 2
				} else if n >= 1 && data[n-1] == 'I' {
					keep = 1
				}
				s.tail = append(s.tail[:0], data[len(data)-keep:]...)
				break
			}
			i += from
			if len(data)-i < 14 {
				s.tail = append(s.tail[:0], data[i:]...)
				break
			}
			total, ok := id3Total(data[i : i+10])
			if !ok || !plausibleFrame(data[i:]) {
				from = i + 1
				continue
			}
			if len(data)-i >= total {
				s.emit(data[i:i+total], onTag)
				from = i + total
				continue
			}
			if cap(s.tag) < total {
				s.tag = make([]byte, 0, total)
			}
			s.tag = append(s.tag[:0], data[i:]...)
			s.need = total
			break
		}
	}
}

// Buffered is how many bytes the scanner holds (for tests).
func (s *ID3Scanner) Buffered() int { return len(s.tail) + len(s.tag) }

func (s *ID3Scanner) emit(tag []byte, onTag func(map[string]string)) {
	frames, _, err := ParseID3(tag)
	if err == nil && len(frames) > 0 && onTag != nil {
		onTag(frames)
	}
}

// id3Observation turns the frames of an in-band tag into an observation:
// TPE1 and TIT2 are the artist and title, WXXX the stream URL. Tags without
// a title or artist frame (timestamps, ad markers) give false; a tag whose
// title and artist frames are empty is a "no title" observation, which ends
// the previous track.
func id3Observation(frames map[string]string) (Observation, bool) {
	artist, hasArtist := frames["TPE1"]
	title, hasTitle := frames["TIT2"]
	if !hasArtist && !hasTitle {
		return Observation{}, false
	}
	return Observation{Artist: artist, Title: title, StreamURL: frames["WXXX"], Source: "id3"}, true
}

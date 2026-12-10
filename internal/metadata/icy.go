// Package metadata provides ICY metadata parsing for stream ingestion.
package metadata

import (
	"bytes"
	"errors"
	"fmt"
	"io"
)

// Track is an observed title. Raw is the text as received (decoded and
// cleaned); "" means no title.
type Track struct {
	Raw    string `json:"raw_text"`
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

// ReadICY consumes interleaved audio and ICY metadata until EOF or error.
// Audio bytes are discarded; this is intended for a separate metadata
// connection, not the recorder's audio input. The caller must bound and
// cancel the underlying network connection. An empty StreamTitle is
// reported as Track{}.
func ReadICY(r io.Reader, interval int, onTrack func(Track) error) error {
	if interval < 1 || interval > 16*1024*1024 || onTrack == nil {
		return errors.New("invalid ICY interval or callback")
	}
	return readICY(r, interval, func(block *icyMeta, _ int64) error {
		if block != nil && block.hasTitle {
			track := Track{Raw: block.title}
			track.Artist, track.Title = SplitTitle(block.title, OrderArtistTitle)
			if block.title == "" {
				track.Title = ""
			}
			return onTrack(track)
		}
		return nil
	})
}

// icyMeta is one parsed ICY metadata block.
type icyMeta struct {
	title     string
	hasTitle  bool
	streamURL string
}

// readICY calls onBlock for every metadata block (nil for an empty block)
// with the number of audio bytes received before it.
func readICY(r io.Reader, interval int, onBlock func(*icyMeta, int64) error) error {
	var audio int64
	for {
		if _, err := io.CopyN(io.Discard, r, int64(interval)); err != nil {
			return fmt.Errorf("ICY audio block: %w", err)
		}
		audio += int64(interval)
		var length [1]byte
		if _, err := io.ReadFull(r, length[:]); err != nil {
			return fmt.Errorf("ICY metadata length: %w", err)
		}
		if length[0] == 0 {
			if err := onBlock(nil, audio); err != nil {
				return err
			}
			continue
		}
		block := make([]byte, int(length[0])*16)
		if _, err := io.ReadFull(r, block); err != nil {
			return fmt.Errorf("ICY metadata block: %w", err)
		}
		meta := parseICYBlock(block)
		if err := onBlock(&meta, audio); err != nil {
			return err
		}
	}
}

// parseICYBlock reads StreamTitle and StreamUrl from a metadata block. NUL
// padding is removed first, and nothing but the parsed values is kept.
func parseICYBlock(block []byte) icyMeta {
	// The block ends at the first NUL that follows a closed value ("';"):
	// some servers reuse their metadata buffer, so stale text of an older,
	// longer title can follow the padding. A NUL inside a value is removed
	// by DecodeText instead, so the text after it is not lost.
	block = cutAfterClosedValue(block)
	block = bytes.TrimRight(block, "\x00")
	var meta icyMeta
	if raw, ok := icyValue(block, "StreamTitle"); ok {
		meta.title, meta.hasTitle = DecodeText(raw), true
	}
	if raw, ok := icyValue(block, "StreamUrl"); ok {
		meta.streamURL = DecodeText(raw)
	}
	return meta
}

// cutAfterClosedValue cuts block at the first NUL that comes right after
// "';" (spaces allowed in between), the end of the last real value.
func cutAfterClosedValue(block []byte) []byte {
	for from := 0; from < len(block); {
		i := bytes.IndexByte(block[from:], 0)
		if i < 0 {
			break
		}
		i += from
		if bytes.HasSuffix(bytes.TrimRight(block[:i], " "), []byte("';")) {
			return block[:i]
		}
		from = i + 1
	}
	return block
}

// streamTitle returns the decoded StreamTitle of a block.
func streamTitle(block []byte) (string, bool) {
	meta := parseICYBlock(block)
	return meta.title, meta.hasTitle
}

// icyValue returns the value of key in an ICY metadata block such as
// "StreamTitle='Don't Stop Me Now';StreamUrl=”;". A value ends at the
// first "';" that is followed by the next "Key=" or by the end of the block,
// so apostrophes and semicolons inside titles are kept. \' and \\ escapes
// are honoured. A value whose closing quote is missing runs to the next
// ";Key=" or the end of the block.
func icyValue(block []byte, key string) ([]byte, bool) {
	start := -1
	for from := 0; from < len(block); {
		i := bytes.Index(block[from:], []byte(key+"="))
		if i < 0 {
			break
		}
		i += from
		// The key must start the block or follow a ';'.
		if i == 0 || block[i-1] == ';' || block[i-1] == ' ' {
			start = i + len(key) + 1
			break
		}
		from = i + 1
	}
	if start < 0 {
		return nil, false
	}
	value := block[start:]
	quoted := len(value) > 0 && value[0] == '\''
	if !quoted {
		if end := bytes.IndexByte(value, ';'); end >= 0 {
			value = value[:end]
		}
		return bytes.TrimSpace(value), true
	}
	value = value[1:]
	var out []byte
	for i := 0; i < len(value); i++ {
		c := value[i]
		// A backslash right before the closing quote is a literal one
		// (StreamTitle='C:\';StreamUrl='';), never an escape that would let
		// the next key leak into the title.
		if c == '\\' && i+1 < len(value) && (value[i+1] == '\\' || value[i+1] == '\'' && !closesValue(value[i+2:])) {
			i++
			out = append(out, value[i])
			continue
		}
		if c == '\'' && closesValue(value[i+1:]) {
			return out, true
		}
		if c == ';' && startsQuotedKey(value[i+1:]) {
			// A missing closing quote before the next "Key='".
			return bytes.TrimRight(out, "'"), true
		}
		out = append(out, c)
	}
	// No closing quote: stop at the next ";Key=" if there is one.
	for i := 0; i < len(out); i++ {
		if out[i] == ';' && startsKey(out[i+1:]) {
			out = out[:i]
			break
		}
	}
	out = bytes.TrimRight(out, "';")
	return out, true
}

// closesValue reports whether rest, the bytes after a quote, make that
// quote the end of a value: the end of the block, or ";" followed by the
// end of the block (spaces allowed) or by the next key.
func closesValue(rest []byte) bool {
	if len(bytes.TrimSpace(rest)) == 0 {
		return true
	}
	if rest[0] != ';' {
		return false
	}
	rest = bytes.TrimLeft(rest[1:], " ")
	return len(rest) == 0 || startsKey(rest)
}

// startsKey reports whether b starts with "Key=" (letters, digits and _).
func startsKey(b []byte) bool {
	for i, c := range b {
		switch {
		case c == '=' && i > 0:
			return true
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c == '_', i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
		if i > 32 {
			return false
		}
	}
	return false
}

// startsQuotedKey reports whether b starts with "Key='".
func startsQuotedKey(b []byte) bool {
	i := bytes.IndexByte(b, '=')
	return i > 0 && i+1 < len(b) && b[i+1] == '\'' && startsKey(b[:i+1])
}

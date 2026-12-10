package metadata

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Ogg comment reading. A chained Ogg stream (Icecast Ogg Vorbis, Opus or
// FLAC) starts a new logical stream for every track; its header packets
// carry Vorbis comments with TITLE and ARTIST. Only the header packets are
// assembled; audio pages are dropped as they arrive.

const (
	maxOggHeaderPackets = 16
	maxOggPacket        = 512 << 10
	maxOggResync        = 1 << 20
	maxOggStreams       = 16
)

// errNotOgg means the bytes are not an Ogg stream.
var errNotOgg = errors.New("not an Ogg stream")

type oggStream struct {
	codec   string
	packets int
	buf     []byte
	done    bool
}

// OggComments is a set of Vorbis comments of one logical stream.
type OggComments struct {
	Artist, Title string
}

// ReadOgg reads Ogg pages until the reader ends and calls onComments with
// the TITLE and ARTIST comments of every logical stream; both are empty
// for a stream (a chain) without them, which ends the previous title.
func ReadOgg(r io.Reader, onComments func(OggComments) error) error {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReaderSize(r, 64<<10)
	}
	streams := map[uint32]*oggStream{}
	var header [27]byte
	var table [255]byte
	body := make([]byte, 255*255)
	skipped := 0
	for {
		if _, err := io.ReadFull(br, header[:4]); err != nil {
			return fmt.Errorf("Ogg page: %w", err)
		}
		for string(header[:4]) != "OggS" {
			// Lost sync: move one byte on.
			if skipped++; skipped > maxOggResync {
				return errNotOgg
			}
			copy(header[:3], header[1:4])
			c, err := br.ReadByte()
			if err != nil {
				return fmt.Errorf("Ogg page: %w", err)
			}
			header[3] = c
		}
		if _, err := io.ReadFull(br, header[4:]); err != nil {
			return fmt.Errorf("Ogg page: %w", err)
		}
		if header[4] != 0 {
			skipped++
			continue
		}
		flags := header[5]
		serial := binary.LittleEndian.Uint32(header[14:18])
		segments := int(header[26])
		if _, err := io.ReadFull(br, table[:segments]); err != nil {
			return fmt.Errorf("Ogg page: %w", err)
		}
		size := 0
		for _, lace := range table[:segments] {
			size += int(lace)
		}
		if _, err := io.ReadFull(br, body[:size]); err != nil {
			return fmt.Errorf("Ogg page: %w", err)
		}
		skipped = 0
		if flags&0x02 != 0 { // beginning of a logical stream
			if len(streams) >= maxOggStreams {
				for key := range streams {
					delete(streams, key)
				}
			}
			streams[serial] = &oggStream{}
		}
		stream := streams[serial]
		if stream != nil && !stream.done {
			if err := stream.page(flags, table[:segments], body[:size], onComments); err != nil {
				return err
			}
		}
		if flags&0x04 != 0 { // end of the logical stream
			delete(streams, serial)
		}
	}
}

// page assembles the packets of one page.
func (s *oggStream) page(flags byte, laces, body []byte, onComments func(OggComments) error) error {
	if flags&0x01 == 0 && len(s.buf) > 0 {
		s.buf = s.buf[:0] // a lost continuation
	}
	pos := 0
	for _, lace := range laces {
		n := int(lace)
		if room := maxOggPacket - len(s.buf); room > 0 {
			s.buf = append(s.buf, body[pos:pos+min(n, room)]...)
		}
		pos += n
		if lace == 255 {
			continue
		}
		if err := s.packet(s.buf, onComments); err != nil {
			return err
		}
		s.buf = s.buf[:0]
		if s.done {
			return nil
		}
	}
	return nil
}

// packet handles one header packet of the stream.
func (s *oggStream) packet(p []byte, onComments func(OggComments) error) error {
	index := s.packets
	s.packets++
	if s.packets > maxOggHeaderPackets {
		s.done = true
		return nil
	}
	if index == 0 {
		switch {
		case bytes.HasPrefix(p, []byte("\x01vorbis")):
			s.codec = "vorbis"
		case bytes.HasPrefix(p, []byte("OpusHead")):
			s.codec = "opus"
		case bytes.HasPrefix(p, []byte("\x7fFLAC")):
			s.codec = "flac"
		default:
			s.done = true
		}
		return nil
	}
	var comments []byte
	switch s.codec {
	case "vorbis":
		if index != 1 || !bytes.HasPrefix(p, []byte("\x03vorbis")) {
			s.done = true
			return nil
		}
		comments = p[7:]
	case "opus":
		if index != 1 || !bytes.HasPrefix(p, []byte("OpusTags")) {
			s.done = true
			return nil
		}
		comments = p[8:]
	case "flac":
		if len(p) < 4 {
			s.done = true
			return nil
		}
		if p[0]&0x80 != 0 {
			s.done = true // the last metadata block
		}
		if p[0]&0x7f != 4 {
			return nil
		}
		comments = p[4:]
	default:
		s.done = true
		return nil
	}
	s.done = true
	found, ok, complete := parseVorbisComments(comments)
	if !ok {
		return nil
	}
	if !complete && found.Title == "" && found.Artist == "" {
		// A cut or partial block (a large cover picture before TITLE, a
		// lost page) says nothing about the title: it is not a "no title".
		return nil
	}
	// A new chain without TITLE or ARTIST (a jingle, an ad) is reported
	// with both empty: a "no title" entry that ends the previous track.
	return onComments(found)
}

// parseVorbisComments reads TITLE and ARTIST from a Vorbis comment block
// (little-endian lengths). A truncated block yields what was read, with
// complete false.
func parseVorbisComments(b []byte) (out OggComments, ok, complete bool) {
	read32 := func() (int, bool) {
		if len(b) < 4 {
			return 0, false
		}
		n := binary.LittleEndian.Uint32(b)
		b = b[4:]
		if n > uint32(len(b)) && n > maxOggPacket {
			return 0, false
		}
		return int(n), true
	}
	vendor, ok := read32()
	if !ok || vendor > len(b) {
		return out, false, false
	}
	b = b[vendor:]
	count, ok := read32()
	if !ok {
		return out, false, false
	}
	read := 0
	for ; read < count && read < 1000; read++ {
		n, ok := read32()
		if !ok || n > len(b) {
			break
		}
		key, value, found := strings.Cut(string(b[:n]), "=")
		b = b[n:]
		if !found {
			continue
		}
		switch strings.ToUpper(key) {
		case "TITLE":
			if out.Title == "" {
				out.Title = DecodeText([]byte(value))
			}
		case "ARTIST":
			if out.Artist == "" {
				out.Artist = DecodeText([]byte(value))
			}
		}
	}
	return out, true, read == count
}

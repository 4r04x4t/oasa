// Package metadata provides ICY metadata parsing for stream ingestion.
package metadata

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

type Track struct {
	Raw    string `json:"raw_text"`
	Artist string `json:"artist"`
	Title  string `json:"title"`
}

// ReadICY consumes interleaved audio and ICY metadata until EOF or error.
// Audio bytes are discarded; this is intended for a separate metadata
// connection, not the recorder's audio input. The caller must bound and
// cancel the underlying network connection.
func ReadICY(r io.Reader, interval int, onTrack func(Track) error) error {
	if interval < 1 || interval > 16*1024*1024 || onTrack == nil {
		return errors.New("invalid ICY interval or callback")
	}
	return readICY(r, interval, func(track *Track) error {
		if track != nil {
			return onTrack(*track)
		}
		return nil
	})
}

func readICY(r io.Reader, interval int, onBlock func(*Track) error) error {
	for {
		if _, err := io.CopyN(io.Discard, r, int64(interval)); err != nil {
			return fmt.Errorf("ICY audio block: %w", err)
		}
		var length [1]byte
		if _, err := io.ReadFull(r, length[:]); err != nil {
			return fmt.Errorf("ICY metadata length: %w", err)
		}
		if length[0] == 0 {
			if err := onBlock(nil); err != nil {
				return err
			}
			continue
		}
		block := make([]byte, int(length[0])*16)
		if _, err := io.ReadFull(r, block); err != nil {
			return fmt.Errorf("ICY metadata block: %w", err)
		}
		raw, ok := streamTitle(bytes.TrimRight(block, "\x00"))
		if !ok {
			if err := onBlock(nil); err != nil {
				return err
			}
			continue
		}
		track := Track{Raw: raw, Title: raw}
		if artist, title, found := strings.Cut(raw, " - "); found && strings.TrimSpace(artist) != "" && strings.TrimSpace(title) != "" {
			track.Artist, track.Title = strings.TrimSpace(artist), strings.TrimSpace(title)
		}
		if err := onBlock(&track); err != nil {
			return err
		}
	}
}

func streamTitle(block []byte) (string, bool) {
	const prefix = "StreamTitle='"
	i := bytes.Index(block, []byte(prefix))
	if i < 0 {
		return "", false
	}
	value := block[i+len(prefix):]
	var result []byte
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) && (value[i+1] == '\\' || value[i+1] == '\'') {
			i++
			result = append(result, value[i])
			continue
		}
		if value[i] == '\'' && (i+1 == len(value) || value[i+1] == ';') {
			if utf8.Valid(result) {
				return strings.TrimSpace(string(result)), true
			}
			var b strings.Builder
			for _, c := range result {
				b.WriteRune(rune(c))
			}
			return strings.TrimSpace(b.String()), true
		}
		result = append(result, value[i])
	}
	return "", false
}

package metadata

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

type tinyReader struct{ io.Reader }

func (r tinyReader) Read(p []byte) (int, error) {
	if len(p) > 2 {
		p = p[:2]
	}
	return r.Reader.Read(p)
}

func icyBlock(audio, text string) []byte {
	out := []byte(audio)
	size := (len(text) + 15) / 16
	out = append(out, byte(size))
	out = append(out, text...)
	return append(out, make([]byte, size*16-len(text))...)
}

func TestReadICYAcrossBoundaries(t *testing.T) {
	var data []byte
	data = append(data, icyBlock("abcd", "StreamTitle='Björk - Jóga';")...)
	data = append(data, icyBlock("efgh", "StreamTitle='Björk - Jóga';")...)
	data = append(data, icyBlock("ijkl", "StreamTitle='Another';")...)
	data = append(data, icyBlock("mnop", "StreamTitle='';")...)
	var got []Track
	err := ReadICY(tinyReader{bytes.NewReader(data)}, 4, func(t Track) error { got = append(got, t); return nil })
	if !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected end: %v", err)
	}
	want := []Track{
		{Raw: "Björk - Jóga", Artist: "Björk", Title: "Jóga"},
		{Raw: "Björk - Jóga", Artist: "Björk", Title: "Jóga"},
		{Raw: "Another", Title: "Another"},
		{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestReadICYTruncationAndQuotes(t *testing.T) {
	raw, ok := streamTitle([]byte(`StreamTitle='Guns N\' Roses - Song';`))
	if !ok || raw != "Guns N' Roses - Song" {
		t.Fatalf("title %q ok %v", raw, ok)
	}
	// A missing closing quote keeps the value (metadata-dynamics); only the
	// title is kept, never the rest of the block.
	if raw, ok := streamTitle([]byte("StreamTitle='unfinished")); !ok || raw != "unfinished" {
		t.Fatalf("unterminated metadata: %q %v", raw, ok)
	}
	data := []byte("abcd\x02StreamTitle='unfinished")
	calls := 0
	err := ReadICY(strings.NewReader(string(data)), 4, func(Track) error { calls++; return nil })
	if !errors.Is(err, io.ErrUnexpectedEOF) || calls != 0 {
		t.Fatalf("error %v, calls %d", err, calls)
	}
}

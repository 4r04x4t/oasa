// Package useragent validates the custom User-Agent a station may send to its
// stream server. An empty value means the caller's built-in default: FFmpeg's
// own Lavf/<version>, the metadata tracker's oasa-archiver/1.0 or the stream
// finder's oasa-stream-finder/1.0.
//
// Only printable ASCII is accepted, so a value can never break an HTTP header
// (no CR, LF, TAB, NUL or DEL) and FFmpeg and Icecast/SHOUTcast servers do not
// have to cope with non-ASCII bytes. The package imports only the standard
// library so the recorder, metadata, stream finder and server packages can all
// use it.
package useragent

import (
	"errors"
	"strings"
)

// MaxLength is the longest accepted User-Agent, in bytes.
const MaxLength = 256

// ErrInvalid is returned for a value that is too long or contains bytes
// other than printable ASCII. It never includes the value, which can be an
// access token issued by a provider.
var ErrInvalid = errors.New("invalid User-Agent")

// Normalize trims surrounding spaces and checks the result. It returns ""
// (the default) for an empty or all-space value.
func Normalize(value string) (string, error) {
	value = strings.Trim(value, " ")
	if !Valid(value) {
		return "", ErrInvalid
	}
	return value, nil
}

// Valid reports whether an already normalized value may be used: "" or 1 to
// MaxLength bytes, each 0x20 to 0x7E.
func Valid(value string) bool {
	if len(value) > MaxLength {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] > 0x7e {
			return false
		}
	}
	return true
}

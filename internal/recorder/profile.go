// Package recorder contains recording profiles for the Go migration.
package recorder

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Profile selects source copy or an explicitly chosen Opus encoding profile.
type Profile string

const (
	Copy     Profile = "copy"
	Music64  Profile = "music-64"
	Music96  Profile = "music-96"
	Music128 Profile = "music-128"
	Speech24 Profile = "speech-mono-24"
	Speech32 Profile = "speech-mono-32"
)

// Encoding returns FFmpeg output arguments and the output extension.
// Copy requires a codec determined by probing the input; unknown codecs fail
// explicitly rather than being mislabeled as MP3.
func (p Profile) Encoding(sourceCodec string) ([]string, string, error) {
	if p == Copy {
		var ext string
		switch sourceCodec {
		case "mp3":
			ext = ".mp3"
		case "aac":
			ext = ".aac"
		case "opus":
			ext = ".opus"
		case "vorbis":
			ext = ".ogg"
		case "flac":
			ext = ".flac"
		default:
			return nil, "", fmt.Errorf("unsupported source codec for copy: %q", sourceCodec)
		}

		return []string{"-c:a", "copy"}, ext, nil
	}
	var rate string
	var mono bool
	switch p {
	case Music64:
		rate = "64k"
	case Music96:
		rate = "96k"
	case Music128:
		rate = "128k"
	case Speech24:
		rate, mono = "24k", true
	case Speech32:
		rate, mono = "32k", true
	default:
		return nil, "", fmt.Errorf("unknown recording profile %q", p)
	}
	args := []string{"-c:a", "libopus", "-b:a", rate, "-vbr", "on"}
	if mono {
		args = append(args, "-ac", "1")
	}
	return args, ".opus", nil
}

var legacyBitrate = regexp.MustCompile(`^[0-9]{2,3}k$`)

// LegacyEncoding preserves an existing station's mode, codec and bitrate.
func LegacyEncoding(mode, codec, bitrate, sourceCodec string) ([]string, string, error) {
	if mode == "bypass" {
		return Copy.Encoding(sourceCodec)
	}
	if mode != "transcode" || !legacyBitrate.MatchString(bitrate) {
		return nil, "", fmt.Errorf("invalid legacy recording settings")
	}
	rate, _ := strconv.Atoi(strings.TrimSuffix(bitrate, "k"))
	if rate < 16 || rate > 512 {
		return nil, "", fmt.Errorf("legacy bitrate outside supported range")
	}
	var encoder, ext string
	switch codec {
	case "opus":
		encoder, ext = "libopus", ".opus"
	case "mp3":
		encoder, ext = "libmp3lame", ".mp3"
	case "aac":
		encoder, ext = "aac", ".m4a"
	default:
		return nil, "", fmt.Errorf("unsupported legacy codec %q", codec)
	}
	return []string{"-c:a", encoder, "-b:a", bitrate}, ext, nil
}

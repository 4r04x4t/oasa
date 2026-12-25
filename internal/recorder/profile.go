// Package recorder contains recording profiles for the Go migration.
package recorder

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"onlineaudiostreamarchiver/internal/archive"
)

// Profile selects how a station's audio is stored: an unchanged copy of the
// source, an automatic choice based on the probed source, or an explicitly
// chosen Opus encoding.
type Profile string

const (
	Copy        Profile = "copy"
	Efficient   Profile = "efficient"
	Lossless    Profile = "lossless"
	Auto        Profile = "auto"
	AutoCompact Profile = "auto-compact"
	Music64     Profile = "music-64"
	Music96     Profile = "music-96"
	Music128    Profile = "music-128"
	Speech24    Profile = "speech-mono-24"
	Speech32    Profile = "speech-mono-32"
)

// SourceInfo describes the probed first audio stream. Zero values mean the
// property is unknown; live streams frequently omit the bit rate.
type SourceInfo struct {
	Codec string `json:"codec"`
	// Profile is the codec profile when known, e.g. "LC", "HE-AAC" or
	// "HE-AACv2" for AAC.
	Profile    string `json:"profile,omitempty"`
	BitRate    int64  `json:"bit_rate"`
	Channels   int    `json:"channels"`
	SampleRate int    `json:"sample_rate"`
}

// Plan is the FFmpeg output encoding chosen for a source.
type Plan struct {
	Args []string
	Ext  string
	// Decision is a short operator-facing explanation, e.g. "copy" or
	// "opus 64k (capped at source bit rate)".
	Decision string
}

// Copy keeps the source frames unchanged; these extensions select a
// container whose partially written file remains readable up to the last
// complete frame or page after an interruption.
var copyExtensions = map[string]string{"mp3": ".mp3", "aac": ".aac", "opus": ".opus", "vorbis": ".ogg", "flac": ".flac"}

// compactThreshold is the highest source bit rate auto-compact keeps as an
// unchanged copy; higher rates are re-encoded to compactRate.
func compactThreshold(channels int) int64 {
	if channels == 1 {
		return 96000
	}
	return 160000
}

func compactRate(channels int) int64 {
	if channels == 1 {
		return 64000
	}
	return 128000
}

func opusLimits(channels int) (int64, int64, int64) {
	if channels == 1 {
		return 24000, 64000, 48000
	}
	return 32000, 128000, 96000
}

func opusArgs(rate int64, channels int, forceMono bool, effort Effort) []string {
	args := []string{"-c:a", "libopus", "-b:a", strconv.FormatInt(rate/1000, 10) + "k", "-vbr", "on",
		"-application", "audio", "-compression_level", strconv.Itoa(effort.opus())}
	switch {
	case forceMono || channels == 1:
		args = append(args, "-ac", "1")
	case channels > 2:
		args = append(args, "-ac", "2")
	}
	return append(args, archive.ThreadArgs()...)
}

// autoOpusRate follows the source bit rate within Opus' useful range so that
// re-encoding does not inflate a low-rate source or waste space.
func autoOpusRate(info SourceInfo) int64 {
	low, high, fallback := opusLimits(info.Channels)
	if info.BitRate <= 0 {
		return fallback
	}
	rate := info.BitRate / 1000 * 1000
	if rate < low {
		return low
	}
	if rate > high {
		return high
	}
	return rate
}

// efficientRate is the Opus rate used for an MP3 source: about half the MP3
// rate, because Opus reaches comparable quality at roughly half the bit rate
// of MP3. It is limited to a range where Opus stays transparent-sounding for
// music (stereo) or speech (mono). An unknown MP3 rate uses the fallback.
func efficientRate(info SourceInfo) int64 {
	low, high, fallback := int64(48000), int64(128000), int64(96000)
	if info.Channels == 1 {
		low, high, fallback = 24000, 64000, 48000
	}
	if info.BitRate <= 0 {
		return fallback
	}
	rate := info.BitRate / 2 / 8000 * 8000
	return min(max(rate, low), high)
}

func flacArgs(effort Effort) []string {
	return append([]string{"-c:a", "flac", "-compression_level", strconv.Itoa(effort.flac())}, archive.ThreadArgs()...)
}

// Plan chooses the encoding for a probed source with the default encoder
// effort.
func (p Profile) Plan(info SourceInfo) (Plan, error) {
	return p.PlanWith(info, DefaultEffort())
}

// PlanWith chooses the encoding for a probed source. Copy and the automatic
// profiles need the source codec; fixed Opus profiles never exceed a known
// source bit rate, because a higher rate only adds size, not quality. The
// effort sets the encoders' compression level; it changes CPU use and size,
// never the selected bit rate.
func (p Profile) PlanWith(info SourceInfo, effort Effort) (Plan, error) {
	plan, err := p.planWith(info, effort)
	if err == nil && plan.Decision == "copy" && info.Codec == "flac" {
		plan = Plan{Args: flacArgs(effort), Ext: ".flac", Decision: flacRecode}
	}
	if err == nil && info.Codec == "flac" {
		plan.Args = append([]string{"-af", sampleClock}, plan.Args...)
	}
	return plan, err
}

// sampleClock times a decoded FLAC source by its sample count. At every Ogg
// chain boundary (a title change) FFmpeg's timestamp correction loses one
// FLAC frame (4096 samples, 93 ms at 44.1 kHz) of media time while every
// sample is still decoded and written, so out_time and the segment list fell
// behind the audio by about 4 s an hour: segments were placed early and
// long runs ended with "media clock diverged". Counting samples keeps the
// media clock equal to the audio written; the samples themselves are
// unchanged.
const sampleClock = "asetpts=N/SR/TB"

// flacRecode is the decision for a FLAC source that a profile would copy.
// FLAC frames carry their own frame numbers; copied from a chained Ogg FLAC
// stream (the usual way FLAC is broadcast: a new chain at every title
// change) into a .flac file, the numbers restart at every chain boundary,
// so the file's timestamps jump backwards, it has no total sample count and
// players, seeking, indexing and salvage stumble over it. Decoding and
// encoding again with FLAC is lossless (the decoded samples are
// bit-identical to the source's) and writes continuous frame numbers; it
// costs well under 1% of one CPU core for CD-quality stereo.
const flacRecode = "flac (lossless re-encode of flac for continuous timestamps)"

func (p Profile) planWith(info SourceInfo, effort Effort) (Plan, error) {
	ext, copyable := copyExtensions[info.Codec]
	switch p {
	case Efficient:
		switch {
		case info.Codec == "":
			return Plan{}, errors.New("efficient profile requires a probed source codec")
		case info.Codec == "mp3":
			rate := efficientRate(info)
			source := "mp3"
			if info.BitRate > 0 {
				source = fmt.Sprintf("mp3 %dk", info.BitRate/1000)
			}
			return Plan{Args: opusArgs(rate, info.Channels, false, effort), Ext: ".opus",
				Decision: fmt.Sprintf("opus %dk (efficient re-encode of %s)", rate/1000, source)}, nil
		case info.Codec == "flac":
			rate := compactRate(info.Channels)
			return Plan{Args: opusArgs(rate, info.Channels, false, effort), Ext: ".opus",
				Decision: fmt.Sprintf("opus %dk (efficient re-encode of flac)", rate/1000)}, nil
		case copyable:
			return Plan{Args: []string{"-c:a", "copy"}, Ext: ext, Decision: "copy"}, nil
		}
		rate := autoOpusRate(info)
		return Plan{Args: opusArgs(rate, info.Channels, false, effort), Ext: ".opus",
			Decision: fmt.Sprintf("opus %dk (source codec %s cannot be copied)", rate/1000, info.Codec)}, nil
	case Lossless:
		if info.Codec == "" {
			return Plan{}, errors.New("lossless profile requires a probed source codec")
		}
		if copyable {
			return Plan{Args: []string{"-c:a", "copy"}, Ext: ext, Decision: "copy"}, nil
		}
		return Plan{Args: flacArgs(effort), Ext: ".flac",
			Decision: fmt.Sprintf("flac (lossless; source codec %s cannot be copied)", info.Codec)}, nil
	case Copy:
		if !copyable {
			return Plan{}, fmt.Errorf("unsupported source codec for copy: %q", info.Codec)
		}
		return Plan{Args: []string{"-c:a", "copy"}, Ext: ext, Decision: "copy"}, nil
	case Auto, AutoCompact:
		if info.Codec == "" {
			return Plan{}, errors.New("automatic profile requires a probed source codec")
		}
		if copyable {
			if p == Auto {
				return Plan{Args: []string{"-c:a", "copy"}, Ext: ext, Decision: "copy"}, nil
			}
			high := info.Codec == "flac" || info.BitRate > compactThreshold(info.Channels)
			if !high {
				return Plan{Args: []string{"-c:a", "copy"}, Ext: ext, Decision: "copy"}, nil
			}
			rate := compactRate(info.Channels)
			return Plan{Args: opusArgs(rate, info.Channels, false, effort), Ext: ".opus",
				Decision: fmt.Sprintf("opus %dk (compacted high-rate source)", rate/1000)}, nil
		}
		rate := autoOpusRate(info)
		return Plan{Args: opusArgs(rate, info.Channels, false, effort), Ext: ".opus",
			Decision: fmt.Sprintf("opus %dk (source codec %s cannot be copied)", rate/1000, info.Codec)}, nil
	}
	var rate int64
	var mono bool
	switch p {
	case Music64:
		rate = 64000
	case Music96:
		rate = 96000
	case Music128:
		rate = 128000
	case Speech24:
		rate, mono = 24000, true
	case Speech32:
		rate, mono = 32000, true
	default:
		return Plan{}, fmt.Errorf("unknown recording profile %q", p)
	}
	decision := fmt.Sprintf("opus %dk", rate/1000)
	if info.BitRate > 0 {
		channels := info.Channels
		if mono {
			channels = 1
		}
		low, _, _ := opusLimits(channels)
		if capped := info.BitRate / 1000 * 1000; capped < rate {
			if capped < low {
				capped = low
			}
			if capped < rate {
				rate = capped
				decision = fmt.Sprintf("opus %dk (capped at source bit rate)", rate/1000)
			}
		}
	}
	args := opusArgs(rate, 2, mono, effort)
	if !mono && info.Channels > 2 {
		args = opusArgs(rate, info.Channels, false, effort)
	}
	return Plan{Args: args, Ext: ".opus", Decision: decision}, nil
}

// Encoding returns FFmpeg output arguments and the output extension for a
// source whose only known property is its codec. Copy requires a probed codec;
// unknown codecs fail explicitly rather than being mislabeled as MP3.
func (p Profile) Encoding(sourceCodec string) ([]string, string, error) {
	plan, err := p.PlanWith(SourceInfo{Codec: sourceCodec}, DefaultEffort())
	if err != nil {
		return nil, "", err
	}
	return plan.Args, plan.Ext, nil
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
		// ADTS rather than MP4: a partially written MP4 segment has no index
		// and cannot be read after an interruption.
		encoder, ext = "aac", ".aac"
	case "flac":
		return flacArgs(DefaultEffort()), ".flac", nil
	default:
		return nil, "", fmt.Errorf("unsupported legacy codec %q", codec)
	}
	return []string{"-c:a", encoder, "-b:a", bitrate}, ext, nil
}

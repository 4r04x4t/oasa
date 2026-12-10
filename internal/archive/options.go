package archive

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ExportOptions are the conversion settings of one clip. Format is "mp3",
// "opus", "flac" or "copy" (the recorded codec without re-encoding).
// BitrateK is in kbit/s (mp3 and opus only), Channels is "keep", "mono" or
// "stereo", and SampleRate is in Hz (0 keeps the source rate).
type ExportOptions struct {
	Format     string
	BitrateK   int
	Channels   string
	SampleRate int
}

// ErrInvalidOptions is wrapped by every option validation error.
var ErrInvalidOptions = errors.New("invalid export options")

var (
	ErrFormat         = fmt.Errorf("%w: unsupported format", ErrInvalidOptions)
	ErrBitrate        = fmt.Errorf("%w: bit rate not available for the format", ErrInvalidOptions)
	ErrSampleRate     = fmt.Errorf("%w: sample rate not available for the format", ErrInvalidOptions)
	ErrChannels       = fmt.Errorf("%w: invalid channel setting", ErrInvalidOptions)
	ErrCopyConversion = fmt.Errorf("%w: the original format cannot be combined with conversion settings", ErrInvalidOptions)
)

// Errors of a copy ("original format") clip over unsuitable recordings.
var (
	ErrMixedFormats = errors.New("the selected recordings use more than one format")
	ErrNotCopyable  = errors.New("recordings in this format cannot be cut without re-encoding")
	ErrMixedSources = errors.New("the selected recordings use different codecs or audio settings")
)

// ExportFormats lists the clip formats in display order.
var ExportFormats = []string{"mp3", "opus", "flac", "copy"}

// ExportChannels lists the channel settings.
var ExportChannels = []string{"keep", "mono", "stereo"}

var (
	mp3Bitrates  = []int{64, 96, 128, 160, 192, 256, 320}
	opusBitrates = []int{24, 32, 48, 64, 96, 128, 160, 192, 256}
	clipRates    = []int{16000, 22050, 24000, 32000, 44100, 48000}
)

// MP3LowRateMaxBitrateK is the highest MP3 bit rate at the MPEG-2 sample
// rates (24 kHz and below); libmp3lame silently caps higher requests.
const MP3LowRateMaxBitrateK = 160

// DefaultBitrateK is the bit rate used when a clip does not choose one.
func DefaultBitrateK(format string) int {
	switch format {
	case "mp3":
		return 192
	case "opus":
		return 96
	}
	return 0
}

// ClipBitratesK returns the bit rates offered for format (none for FLAC and
// copy).
func ClipBitratesK(format string) []int {
	switch format {
	case "mp3":
		return slices.Clone(mp3Bitrates)
	case "opus":
		return slices.Clone(opusBitrates)
	}
	return []int{}
}

// ClipSampleRates returns the fixed sample rates offered for format. Opus
// always decodes at 48 kHz, so it offers none; copy keeps the source.
func ClipSampleRates(format string) []int {
	switch format {
	case "mp3", "flac":
		return slices.Clone(clipRates)
	}
	return []int{}
}

// ClipChannels returns the channel settings offered for format.
func ClipChannels(format string) []string {
	if format == "copy" {
		return []string{"keep"}
	}
	return slices.Clone(ExportChannels)
}

var bitratePattern = regexp.MustCompile(`^[0-9]{2,3}k$`)

// ParseBitrate reads "" (0, the default) or a bit rate such as "128k".
func ParseBitrate(text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	if !bitratePattern.MatchString(text) {
		return 0, ErrBitrate
	}
	value, err := strconv.Atoi(strings.TrimSuffix(text, "k"))
	if err != nil || value <= 0 {
		return 0, ErrBitrate
	}
	return value, nil
}

// Normalize fills the defaults and checks the options against the format
// matrix.
func (o ExportOptions) Normalize() (ExportOptions, error) {
	if !slices.Contains(ExportFormats, o.Format) {
		return o, ErrFormat
	}
	if o.Format == "copy" {
		if o.BitrateK != 0 || o.SampleRate != 0 || o.Channels != "" && o.Channels != "keep" {
			return o, ErrCopyConversion
		}
		o.Channels = "keep"
		return o, nil
	}
	if o.Channels == "" {
		o.Channels = "keep"
	}
	if !slices.Contains(ExportChannels, o.Channels) {
		return o, ErrChannels
	}
	switch o.Format {
	case "flac":
		if o.BitrateK != 0 {
			return o, ErrBitrate
		}
	default:
		if o.BitrateK == 0 {
			o.BitrateK = DefaultBitrateK(o.Format)
		}
		if !slices.Contains(ClipBitratesK(o.Format), o.BitrateK) {
			return o, ErrBitrate
		}
	}
	if o.SampleRate != 0 && !slices.Contains(ClipSampleRates(o.Format), o.SampleRate) {
		return o, ErrSampleRate
	}
	if o.Format == "mp3" && o.SampleRate != 0 && o.SampleRate <= 24000 && o.BitrateK > MP3LowRateMaxBitrateK {
		return o, ErrBitrate
	}
	return o, nil
}

// BitrateText is the canonical stored bit rate ("128k"), or "" without one.
func (o ExportOptions) BitrateText() string {
	if o.BitrateK <= 0 {
		return ""
	}
	return strconv.Itoa(o.BitrateK) + "k"
}

// CopyExtension returns the extension of a clip that keeps the recorded
// codec: every span must use the same extension, and that codec must be one
// that can be cut and joined unchanged. DayExtension keeps its own messages.
func CopyExtension(spans []Span) (string, error) {
	if len(spans) == 0 {
		return "", errors.New("no audio")
	}
	ext := strings.ToLower(filepath.Ext(spans[0].Segment.Path))
	for _, span := range spans {
		if strings.ToLower(filepath.Ext(span.Segment.Path)) != ext {
			return "", ErrMixedFormats
		}
	}
	if dayMuxers[ext] == "" {
		return "", fmt.Errorf("%w: %q", ErrNotCopyable, ext)
	}
	return ext, nil
}

// IsCopyExtension reports whether ext is an extension a copy clip can have.
func IsCopyExtension(ext string) bool {
	return dayMuxers[ext] != ""
}

// Extension returns the output file extension of a clip over spans.
func (o ExportOptions) Extension(spans []Span) (string, error) {
	switch o.Format {
	case "mp3", "opus", "flac":
		return "." + o.Format, nil
	case "copy":
		return CopyExtension(spans)
	}
	return "", ErrFormat
}

// encodingArgs are the FFmpeg output codec arguments of a conversion.
func (o ExportOptions) encodingArgs() []string {
	var args []string
	switch o.Format {
	case "mp3":
		args = []string{"-c:a", "libmp3lame", "-b:a", o.BitrateText()}
	case "opus":
		args = []string{"-c:a", "libopus", "-b:a", o.BitrateText()}
	default:
		args = []string{"-c:a", "flac", "-compression_level", "8"}
	}
	switch o.Channels {
	case "mono":
		args = append(args, "-ac", "1")
	case "stereo":
		args = append(args, "-ac", "2")
	}
	if o.SampleRate > 0 {
		args = append(args, "-ar", strconv.Itoa(o.SampleRate))
	}
	return args
}

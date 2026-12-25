package recorder

import (
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Sound are a source's own encoder choices for the formats of the station
// form (Opus, MP3, AAC and FLAC). The zero value keeps the encoders' defaults
// and the sound as received. Profiles and copies do not use it.
type Sound struct {
	// RateMode is "vbr" (the bit rate follows the sound and is met on average)
	// or "cbr" (always the same); "" is the encoder's default: vbr for Opus,
	// cbr for MP3. AAC and FLAC have no choice.
	RateMode string `json:"rate_mode"`
	// Channels is "mono" or "stereo"; "" keeps the source's.
	Channels string `json:"channels"`
	// SampleRate in Hz; 0 keeps the source's. Opus is always 48 kHz.
	SampleRate int `json:"sample_rate"`
	// Effort is "low" (less CPU) or "high" (a little better or smaller); ""
	// leaves the choice to the server.
	Effort string `json:"effort"`
}

// SoundSampleRates are the sample rates offered for MP3, AAC and FLAC.
var SoundSampleRates = []int{22050, 24000, 32000, 44100, 48000}

// ErrSound is an invalid sound setting; ErrSoundRate a bit rate that the format
// cannot have.
var (
	ErrSound     = errors.New("invalid sound settings")
	ErrSoundRate = errors.New("the bit rate does not fit the format")
)

// RateLimits returns the lowest and highest bit rate (kbit/s) of a form format
// with these settings; 0, 0 for a format without a bit rate.
func (s Sound) RateLimits(codec string) (int, int) {
	switch codec {
	case "opus":
		if s.Channels == "mono" {
			return 16, 256
		}
		return 16, 512
	case "mp3":
		if s.SampleRate > 0 && s.SampleRate < 32000 {
			return 16, 160
		}
		return 32, 320
	case "aac":
		return 16, 512
	}
	return 0, 0
}

// Check validates the settings for a form format ("opus", "mp3", "aac" or
// "flac") and its bit rate ("96k"; not used for FLAC).
func (s Sound) Check(codec, bitrate string) error {
	if s.RateMode != "" && s.RateMode != "vbr" && s.RateMode != "cbr" ||
		s.RateMode != "" && codec != "opus" && codec != "mp3" ||
		s.Channels != "" && s.Channels != "mono" && s.Channels != "stereo" ||
		s.SampleRate != 0 && (codec == "opus" || !slices.Contains(SoundSampleRates, s.SampleRate)) ||
		s.Effort != "" && s.Effort != "low" && s.Effort != "high" ||
		s.Effort != "" && codec == "aac" {
		return ErrSound
	}
	low, high := s.RateLimits(codec)
	if high == 0 {
		if codec != "flac" {
			return ErrSound
		}
		return nil
	}
	rate, err := strconv.Atoi(strings.TrimSuffix(bitrate, "k"))
	if err != nil || !strings.HasSuffix(bitrate, "k") || rate < low || rate > high {
		return ErrSoundRate
	}
	return nil
}

// args are the FFmpeg output options of the settings for a form format.
func (s Sound) args(codec string) []string {
	var args []string
	switch {
	case codec == "opus" && s.RateMode == "cbr":
		args = append(args, "-vbr", "off")
	case codec == "opus" && s.RateMode == "vbr":
		args = append(args, "-vbr", "on")
	case codec == "mp3" && s.RateMode == "vbr":
		args = append(args, "-abr", "1")
	}
	// The levels run from fast to thorough for Opus (0-10) and FLAC (0-12) and
	// the other way round for LAME (9-0).
	level := map[string]string{"opus low": "3", "opus high": "10", "flac low": "2", "flac high": "12", "mp3 low": "7", "mp3 high": "2"}[codec+" "+s.Effort]
	if level != "" {
		args = append(args, "-compression_level", level)
	}
	switch s.Channels {
	case "mono":
		args = append(args, "-ac", "1")
	case "stereo":
		args = append(args, "-ac", "2")
	}
	if s.SampleRate > 0 && codec != "opus" {
		args = append(args, "-ar", strconv.Itoa(s.SampleRate))
	}
	return args
}

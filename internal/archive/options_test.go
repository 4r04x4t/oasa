package archive

import (
	"errors"
	"strings"
	"testing"
)

func TestExportOptionsNormalize(t *testing.T) {
	for _, test := range []struct {
		name string
		in   ExportOptions
		want ExportOptions
		err  error
	}{
		{"mp3 default", ExportOptions{Format: "mp3"}, ExportOptions{Format: "mp3", BitrateK: 192, Channels: "keep"}, nil},
		{"opus default", ExportOptions{Format: "opus"}, ExportOptions{Format: "opus", BitrateK: 96, Channels: "keep"}, nil},
		{"flac default", ExportOptions{Format: "flac"}, ExportOptions{Format: "flac", Channels: "keep"}, nil},
		{"copy default", ExportOptions{Format: "copy"}, ExportOptions{Format: "copy", Channels: "keep"}, nil},
		{"mp3 full", ExportOptions{Format: "mp3", BitrateK: 128, Channels: "mono", SampleRate: 22050},
			ExportOptions{Format: "mp3", BitrateK: 128, Channels: "mono", SampleRate: 22050}, nil},
		{"mp3 160k at 24 kHz", ExportOptions{Format: "mp3", BitrateK: 160, SampleRate: 24000},
			ExportOptions{Format: "mp3", BitrateK: 160, Channels: "keep", SampleRate: 24000}, nil},
		{"mp3 320k at 22.05 kHz", ExportOptions{Format: "mp3", BitrateK: 320, SampleRate: 22050}, ExportOptions{}, ErrBitrate},
		{"mp3 192k at 16 kHz", ExportOptions{Format: "mp3", SampleRate: 16000}, ExportOptions{}, ErrBitrate},
		{"mp3 odd bit rate", ExportOptions{Format: "mp3", BitrateK: 100}, ExportOptions{}, ErrBitrate},
		{"mp3 odd sample rate", ExportOptions{Format: "mp3", SampleRate: 8000}, ExportOptions{}, ErrSampleRate},
		{"opus 44.1 kHz", ExportOptions{Format: "opus", SampleRate: 44100}, ExportOptions{}, ErrSampleRate},
		{"opus 48 kHz", ExportOptions{Format: "opus", SampleRate: 48000}, ExportOptions{}, ErrSampleRate},
		{"opus 320k", ExportOptions{Format: "opus", BitrateK: 320}, ExportOptions{}, ErrBitrate},
		{"flac bit rate", ExportOptions{Format: "flac", BitrateK: 192}, ExportOptions{}, ErrBitrate},
		{"flac 16 kHz mono", ExportOptions{Format: "flac", Channels: "mono", SampleRate: 16000},
			ExportOptions{Format: "flac", Channels: "mono", SampleRate: 16000}, nil},
		{"copy mono", ExportOptions{Format: "copy", Channels: "mono"}, ExportOptions{}, ErrCopyConversion},
		{"copy bit rate", ExportOptions{Format: "copy", BitrateK: 128}, ExportOptions{}, ErrCopyConversion},
		{"copy sample rate", ExportOptions{Format: "copy", SampleRate: 44100}, ExportOptions{}, ErrCopyConversion},
		{"surround", ExportOptions{Format: "mp3", Channels: "surround"}, ExportOptions{}, ErrChannels},
		{"unknown format", ExportOptions{Format: "wav"}, ExportOptions{}, ErrFormat},
	} {
		got, err := test.in.Normalize()
		if test.err != nil {
			if !errors.Is(err, test.err) || !errors.Is(err, ErrInvalidOptions) {
				t.Errorf("%s: err=%v, want %v", test.name, err, test.err)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Errorf("%s: got %+v %v, want %+v", test.name, got, err, test.want)
		}
	}
	for _, bad := range []string{"0k", "1000k", "128", "k", "12.5k", "00k"} {
		if _, err := ParseBitrate(bad); !errors.Is(err, ErrBitrate) {
			t.Errorf("ParseBitrate(%q) accepted", bad)
		}
	}
	for text, want := range map[string]int{"": 0, "64k": 64, "320k": 320} {
		if got, err := ParseBitrate(text); err != nil || got != want {
			t.Errorf("ParseBitrate(%q)=%d %v", text, got, err)
		}
	}
	if got := (ExportOptions{Format: "opus", BitrateK: 64}).BitrateText(); got != "64k" {
		t.Errorf("bit rate text %q", got)
	}
	if got := (ExportOptions{Format: "flac"}).BitrateText(); got != "" {
		t.Errorf("flac bit rate text %q", got)
	}
	args := strings.Join(ExportOptions{Format: "mp3", BitrateK: 128, Channels: "mono", SampleRate: 22050}.encodingArgs(), " ")
	if args != "-c:a libmp3lame -b:a 128k -ac 1 -ar 22050" {
		t.Errorf("encoding args %q", args)
	}
}

func TestCopyExtension(t *testing.T) {
	spans := func(paths ...string) []Span {
		var result []Span
		for _, path := range paths {
			result = append(result, Span{Segment: Segment{Path: path}})
		}
		return result
	}
	if ext, err := CopyExtension(spans("a.aac", "b.AAC")); err != nil || ext != ".aac" {
		t.Fatalf("aac: %q %v", ext, err)
	}
	if _, err := CopyExtension(spans("a.mp3", "b.aac")); !errors.Is(err, ErrMixedFormats) {
		t.Fatalf("mixed: %v", err)
	}
	if _, err := CopyExtension(spans("a.wav")); !errors.Is(err, ErrNotCopyable) {
		t.Fatalf("wav: %v", err)
	}
	if ext, err := (ExportOptions{Format: "opus"}).Extension(spans("a.mp3")); err != nil || ext != ".opus" {
		t.Fatalf("opus extension: %q %v", ext, err)
	}
	// dayFailure in the server matches this text.
	if _, err := DayExtension("original", spans("a.mp3", "b.aac")); err == nil || !strings.Contains(err.Error(), "more than one format") {
		t.Fatalf("day extension: %v", err)
	}
}

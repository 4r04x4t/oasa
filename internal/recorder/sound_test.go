package recorder

import (
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestSoundCheck(t *testing.T) {
	for _, tc := range []struct {
		name, codec, bitrate string
		sound                Sound
		want                 error
	}{
		{"typed rate", "opus", "73k", Sound{}, nil},
		{"mono opus above its limit", "opus", "300k", Sound{Channels: "mono"}, ErrSoundRate},
		{"stereo opus", "opus", "300k", Sound{Channels: "stereo"}, nil},
		{"mp3 above its limit", "mp3", "384k", Sound{}, ErrSoundRate},
		{"mp3 at a low sample rate", "mp3", "192k", Sound{SampleRate: 22050}, ErrSoundRate},
		{"mp3 vbr", "mp3", "100k", Sound{RateMode: "vbr", SampleRate: 44100, Effort: "high"}, nil},
		{"zero", "aac", "0k", Sound{}, ErrSoundRate},
		{"empty", "aac", "", Sound{}, ErrSoundRate},
		{"no unit", "aac", "96", Sound{}, ErrSoundRate},
		{"aac has no rate type", "aac", "96k", Sound{RateMode: "vbr"}, ErrSound},
		{"opus has no sample rate", "opus", "96k", Sound{SampleRate: 44100}, ErrSound},
		{"odd sample rate", "mp3", "96k", Sound{SampleRate: 12345}, ErrSound},
		{"flac needs no rate", "flac", "", Sound{Channels: "mono", SampleRate: 48000, Effort: "low"}, nil},
		{"unknown codec", "wma", "96k", Sound{}, ErrSound},
	} {
		if err := tc.sound.Check(tc.codec, tc.bitrate); !errors.Is(err, tc.want) || (err == nil) != (tc.want == nil) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
}

// Stations saved before the settings existed are recorded exactly as before.
func TestSoundDefaultsKeepTheCommand(t *testing.T) {
	for _, codec := range []string{"opus", "mp3", "aac"} {
		plan, err := Station{Mode: "transcode", Codec: codec, Bitrate: "96k"}.plan(SourceInfo{Codec: "mp3"}, DefaultEffort())
		if err != nil {
			t.Fatal(err)
		}
		encoder := map[string]string{"opus": "libopus", "mp3": "libmp3lame", "aac": "aac"}[codec]
		if !slices.Equal(plan.Args, []string{"-c:a", encoder, "-b:a", "96k"}) {
			t.Errorf("%s: %q", codec, plan.Args)
		}
	}
}

// The settings are checked on real files: channels, sample rate and size.
func TestSoundSettingsShapeTheRecording(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	run := func(args ...string) string {
		out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	source := filepath.Join(dir, "source.wav")
	run("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=d=10:c=pink:r=44100:a=0.3,aformat=channel_layouts=stereo", source)
	for _, tc := range []struct {
		codec, bitrate, want string
		sound                Sound
		low, high            int
	}{
		{"opus", "100k", "48000,1", Sound{RateMode: "cbr", Channels: "mono", Effort: "low"}, 95, 105},
		{"opus", "73k", "48000,2", Sound{RateMode: "vbr"}, 35, 90},
		{"mp3", "100k", "44100,2", Sound{RateMode: "cbr"}, 94, 98},
		{"mp3", "64k", "22050,1", Sound{Channels: "mono", SampleRate: 22050, Effort: "high"}, 60, 68},
		{"aac", "100k", "32000,2", Sound{SampleRate: 32000}, 80, 115},
		{"flac", "", "48000,1", Sound{Channels: "mono", SampleRate: 48000, Effort: "low"}, 100, 800},
	} {
		if err := tc.sound.Check(tc.codec, tc.bitrate); err != nil {
			t.Fatal(err)
		}
		plan, err := Station{Mode: "transcode", Codec: tc.codec, Bitrate: "96k", Sound: tc.sound}.plan(SourceInfo{Codec: "mp3"}, DefaultEffort())
		if tc.bitrate != "" {
			plan, err = Station{Mode: "transcode", Codec: tc.codec, Bitrate: tc.bitrate, Sound: tc.sound}.plan(SourceInfo{Codec: "mp3"}, DefaultEffort())
		}
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "out"+plan.Ext)
		run(slices.Concat([]string{"ffmpeg", "-v", "error", "-y", "-i", source}, plan.Args, []string{out})...)
		if got := run("ffprobe", "-v", "error", "-show_entries", "stream=sample_rate,channels", "-of", "csv=p=0", out); got != tc.want {
			t.Errorf("%s %+v: %s, want %s", tc.codec, tc.sound, got, tc.want)
		}
		size, err := strconv.Atoi(run("ffprobe", "-v", "error", "-show_entries", "format=size", "-of", "csv=p=0", out))
		if rate := size * 8 / 10 / 1000; err != nil || rate < tc.low || rate > tc.high {
			t.Errorf("%s %+v: %d kbit/s, want %d to %d", tc.codec, tc.sound, rate, tc.low, tc.high)
		}
	}
}

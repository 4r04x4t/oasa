package archive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func requireFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
}

// recordSegments writes a sine as 2-second segments the way the recorder
// does and returns the first count of them as contiguous Segments.
func recordSegments(t *testing.T, dir, prefix, encoder, ext, muxer string, extra []string, count int) []Segment {
	t.Helper()
	args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=6"}
	args = append(args, extra...)
	args = append(args, "-c:a", encoder, "-f", "segment", "-segment_time", "2", "-reset_timestamps", "1",
		"-segment_format", muxer, filepath.Join(dir, prefix+"%d"+ext))
	if output, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture %s: %v: %s", encoder, err, output)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var segments []Segment
	for i := 0; i < count; i++ {
		start := base.Add(time.Duration(i) * 2 * time.Second)
		segments = append(segments, Segment{ID: int64(i + 1), StationID: 1, Path: filepath.Join(dir, prefix+strconv.Itoa(i)+ext),
			Start: start, End: start.Add(2 * time.Second)})
	}
	return segments
}

func probeStream(t *testing.T, path string) (codec string, rate, channels int, duration, bitRate float64) {
	t.Helper()
	output, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries",
		"stream=codec_name,sample_rate,channels:format=duration,bit_rate", "-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	for _, line := range strings.Split(string(output), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "codec_name":
			codec = value
		case "sample_rate":
			rate, _ = strconv.Atoi(value)
		case "channels":
			channels, _ = strconv.Atoi(value)
		case "duration":
			duration, _ = strconv.ParseFloat(value, 64)
		case "bit_rate":
			bitRate, _ = strconv.ParseFloat(value, 64)
		}
	}
	return
}

func TestExportCopyAcrossSegments(t *testing.T) {
	requireFFmpeg(t)
	for _, test := range []struct {
		encoder, ext, muxer, codec string
	}{
		{"libmp3lame", ".mp3", "mp3", "mp3"},
		{"aac", ".aac", "adts", "aac"},
		{"libopus", ".opus", "opus", "opus"},
		{"libvorbis", ".ogg", "ogg", "vorbis"},
		{"flac", ".flac", "flac", "flac"},
	} {
		t.Run(test.codec, func(t *testing.T) {
			dir := t.TempDir()
			segments := recordSegments(t, dir, "seg", test.encoder, test.ext, test.muxer, nil, 3)
			base := segments[0].Start
			spans, err := Resolve(segments, base.Add(500*time.Millisecond), base.Add(3500*time.Millisecond))
			if err != nil || len(spans) != 2 {
				t.Fatalf("resolve: %d %v", len(spans), err)
			}
			out := filepath.Join(t.TempDir(), "clip"+test.ext)
			opts := ExportOptions{Format: "copy"}
			if err := ExportWithOptions(context.Background(), dir, out, opts, spans, "ffmpeg", "ffprobe", nil); err != nil {
				t.Fatal(err)
			}
			codec, _, _, duration, _ := probeStream(t, out)
			if codec != test.codec {
				t.Fatalf("codec %q", codec)
			}
			if duration < 3-(0.25+0.24) || duration > 3+(0.25+0.24) || duration >= 3.3 {
				// The Ogg inpoint regression would keep the whole first
				// segment (3.5 s).
				t.Fatalf("duration %.3f", duration)
			}
			if test.codec == "flac" {
				_, filter, _, err := spanGraph(dir, spans)
				if err != nil {
					t.Fatal(err)
				}
				reference, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", spans[0].Segment.Path, "-i", spans[1].Segment.Path,
					"-filter_complex", filter, "-map", "[out]", "-f", "s16le", "pipe:1").Output()
				if err != nil {
					t.Fatal(err)
				}
				decoded, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", out, "-f", "s16le", "pipe:1").Output()
				if err != nil || len(decoded) == 0 || !bytes.Equal(decoded, reference) {
					t.Fatalf("FLAC copy is not sample-exact: %d vs %d bytes, %v", len(decoded), len(reference), err)
				}
			}
			if err := ExportWithOptions(context.Background(), dir, out, opts, spans, "ffmpeg", "ffprobe", nil); err == nil {
				t.Fatal("overwrote an existing export")
			}
			entries, err := os.ReadDir(filepath.Dir(out))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != filepath.Base(out) {
					t.Fatalf("left behind %s", entry.Name())
				}
			}
			// A single span is cut and published directly.
			single, err := Resolve(segments, base.Add(2500*time.Millisecond), base.Add(3500*time.Millisecond))
			if err != nil || len(single) != 1 {
				t.Fatalf("single: %v", err)
			}
			one := filepath.Join(filepath.Dir(out), "one"+test.ext)
			if err := ExportWithOptions(context.Background(), dir, one, opts, single, "ffmpeg", "ffprobe", nil); err != nil {
				t.Fatal(err)
			}
			if _, _, _, duration, _ := probeStream(t, one); duration < 0.7 || duration > 1.3 {
				t.Fatalf("single duration %.3f", duration)
			}
		})
	}
}

func TestExportCopyRejectsMixedSources(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	first := recordSegments(t, dir, "a", "libmp3lame", ".mp3", "mp3", []string{"-ac", "2", "-ar", "44100"}, 1)
	second := recordSegments(t, dir, "b", "libmp3lame", ".mp3", "mp3", []string{"-ac", "1", "-ar", "22050"}, 1)
	second[0].ID = 2
	second[0].Start, second[0].End = first[0].End, first[0].End.Add(2*time.Second)
	spans, err := Resolve(append(first, second...), first[0].Start.Add(time.Second), second[0].Start.Add(time.Second))
	if err != nil || len(spans) != 2 {
		t.Fatalf("resolve: %v", err)
	}
	out := filepath.Join(dir, "clip.mp3")
	err = ExportWithOptions(context.Background(), dir, out, ExportOptions{Format: "copy"}, spans, "ffmpeg", "ffprobe", nil)
	if !errors.Is(err, ErrMixedSources) {
		t.Fatalf("err=%v", err)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("destination exists")
	}
	// Converting the same range works.
	if err := ExportWithOptions(context.Background(), dir, filepath.Join(dir, "clip.opus"), ExportOptions{Format: "opus"}, spans, "ffmpeg", "ffprobe", nil); err != nil {
		t.Fatal(err)
	}
}

func TestExportConversionOptions(t *testing.T) {
	requireFFmpeg(t)
	dir := t.TempDir()
	segments := recordSegments(t, dir, "seg", "pcm_s16le", ".wav", "wav", []string{"-ac", "1", "-ar", "44100"}, 2)
	spans, err := Resolve(segments, segments[0].Start.Add(time.Second), segments[1].End)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		opts             ExportOptions
		codec            string
		rate, channels   int
		bitRate          float64
		ext              string
		checkRateAndBits bool
	}{
		{ExportOptions{Format: "mp3", BitrateK: 128, Channels: "mono", SampleRate: 22050}, "mp3", 22050, 1, 128000, ".mp3", true},
		{ExportOptions{Format: "opus", BitrateK: 64, Channels: "stereo"}, "opus", 48000, 2, 0, ".opus", false},
		{ExportOptions{Format: "flac", Channels: "mono", SampleRate: 16000}, "flac", 16000, 1, 0, ".flac", true},
	} {
		out := filepath.Join(dir, "clip-"+test.opts.Format+test.ext)
		if err := ExportWithOptions(context.Background(), dir, out, test.opts, spans, "ffmpeg", "ffprobe", nil); err != nil {
			t.Fatalf("%+v: %v", test.opts, err)
		}
		codec, rate, channels, duration, bitRate := probeStream(t, out)
		if codec != test.codec || channels != test.channels || rate != test.rate || duration < 2.9 || duration > 3.1 {
			t.Fatalf("%+v: codec=%s rate=%d channels=%d duration=%.3f", test.opts, codec, rate, channels, duration)
		}
		if test.bitRate > 0 && (bitRate < test.bitRate*0.95 || bitRate > test.bitRate*1.05) {
			t.Fatalf("%+v: bit rate %.0f", test.opts, bitRate)
		}
	}
	if err := ExportWithOptions(context.Background(), dir, filepath.Join(dir, "bad.mp3"), ExportOptions{Format: "mp3", BitrateK: 320, SampleRate: 22050},
		spans, "ffmpeg", "ffprobe", nil); !errors.Is(err, ErrBitrate) {
		t.Fatalf("invalid options accepted: %v", err)
	}
	if err := ExportWithOptions(context.Background(), dir, filepath.Join(dir, "copy.wav"), ExportOptions{Format: "copy"},
		spans, "ffmpeg", "ffprobe", nil); !errors.Is(err, ErrNotCopyable) {
		t.Fatalf("wav copy: %v", err)
	}
}

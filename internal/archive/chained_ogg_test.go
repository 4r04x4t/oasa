package archive

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// chainedOggSegments records three songs of 20 s, each its own Ogg chain as
// Icecast sends them, into 35-second segments the way the recorder does.
func chainedOggSegments(t *testing.T, dir, encoder, ext, muxer string) []Segment {
	t.Helper()
	var stream []byte
	for i := 0; i < 3; i++ {
		song := filepath.Join(t.TempDir(), "song.ogg")
		encode(t, song, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=20", 300+40*i), "-ac", "2",
			"-c:a", encoder, "-b:a", "64k", "-serial_offset", fmt.Sprint(1000+i), "-metadata", fmt.Sprintf("title=Song %d", i), "-f", "ogg")
		data, err := os.ReadFile(song)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, data...)
	}
	source := filepath.Join(t.TempDir(), "stream.ogg")
	if err := os.WriteFile(source, stream, 0600); err != nil {
		t.Fatal(err)
	}
	encode(t, filepath.Join(dir, "chained%d"+ext), "-i", source, "-map", "0:a:0", "-map_metadata", "-1", "-map_metadata:s:a", "-1",
		"-c:a", "copy", "-f", "segment", "-segment_time", "35", "-reset_timestamps", "1", "-segment_format", muxer)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var segments []Segment
	for i := 0; i < 2; i++ {
		path := filepath.Join(dir, fmt.Sprintf("chained%d%s", i, ext))
		length, err := MeasureDuration(context.Background(), "ffprobe", path)
		if err != nil {
			t.Fatal(err)
		}
		segments = append(segments, Segment{ID: int64(i + 1), StationID: 1, Path: path, Start: start, End: start.Add(length)})
		start = start.Add(length)
	}
	if total := start.Sub(segments[0].Start); math.Abs(total.Seconds()-60) > 0.2 {
		t.Fatalf("the segments of 60 s measure %v", total)
	}
	return segments
}

// Segments that hold a title change (a new Ogg chain) are archived and
// clipped like any other, also when the day or clip starts before the change
// inside the first segment.
func TestChainedOggSegmentsAreJoinedCompletely(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for _, codec := range []struct{ encoder, ext, muxer string }{{"libopus", ".opus", "opus"}, {"libvorbis", ".ogg", "ogg"}} {
		t.Run(codec.ext[1:], func(t *testing.T) {
			dir := t.TempDir()
			segments := chainedOggSegments(t, dir, codec.encoder, codec.ext, codec.muxer)
			for _, offset := range []time.Duration{0, 5 * time.Second} {
				start, end := segments[0].Start.Add(offset), segments[1].End.Add(-time.Second)
				spans, err := Resolve(segments, start, end)
				if err != nil || len(spans) != 2 {
					t.Fatalf("resolve: %d %v", len(spans), err)
				}
				want := end.Sub(start)
				check := func(kind, path string, err error) {
					t.Helper()
					if err != nil {
						t.Errorf("%s from %v: %v", kind, offset, err)
						return
					}
					if got, err := MeasureDuration(ctx, "ffprobe", path); err != nil || math.Abs((got-want).Seconds()) > 0.2 {
						t.Errorf("%s from %v holds %v, want %v (%v)", kind, offset, got, want, err)
					}
				}
				for _, format := range []string{"original", "flac"} {
					ext, err := DayExtension(format, spans)
					if err != nil {
						t.Fatal(err)
					}
					day := filepath.Join(dir, fmt.Sprintf("day-%s-%d%s", format, offset, ext))
					_, err = RenderDay(ctx, dir, day, format, spans, "ffmpeg", "ffprobe")
					check(format+" day", day, err)
				}
				for _, format := range []string{"copy", "flac"} {
					opts, err := ExportOptions{Format: format}.Normalize()
					if err != nil {
						t.Fatal(err)
					}
					ext, err := opts.Extension(spans)
					if err != nil {
						t.Fatal(err)
					}
					clip := filepath.Join(dir, fmt.Sprintf("clip-%s-%d%s", format, offset, ext))
					err = ExportWithOptions(ctx, dir, clip, opts, spans, "ffmpeg", "ffprobe", nil)
					check(format+" clip", clip, err)
				}
			}
			leftovers, err := filepath.Glob(filepath.Join(dir, ".*"))
			if err != nil || len(leftovers) > 0 {
				t.Errorf("left behind %v (%v)", leftovers, err)
			}
		})
	}
}

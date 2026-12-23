package archive

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// A clip can begin shortly before a segment boundary: the segment table's
// Start button sends whole milliseconds, up to 1 ms too early. FFmpeg cannot
// join a part of no or one or two audio packets, so such a sliver must be
// left out of an unchanged ("copy") clip instead of failing the clip.
func TestOriginalClipStartingJustBeforeSegmentBoundary(t *testing.T) {
	requireFFmpeg(t)
	for _, codec := range []struct{ encoder, ext, muxer string }{
		{"libmp3lame", ".mp3", "mp3"}, {"aac", ".aac", "adts"}, {"libopus", ".opus", "opus"}, {"libvorbis", ".ogg", "ogg"},
	} {
		t.Run(codec.ext[1:], func(t *testing.T) {
			dir := t.TempDir()
			segments := recordSegments(t, dir, "seg", codec.encoder, codec.ext, codec.muxer, nil, 3)
			boundary := segments[1].Start
			export := func(name string, start, end time.Time) error {
				spans, err := Resolve(segments, start, end)
				if err != nil {
					t.Fatal(err)
				}
				out := filepath.Join(dir, name+codec.ext)
				if err := ExportWithOptions(context.Background(), dir, out, ExportOptions{Format: "copy"}, spans, "ffmpeg", "ffprobe", nil); err != nil {
					return err
				}
				length, err := MeasureDuration(context.Background(), "ffprobe", out)
				if want := end.Sub(start); err != nil || length < want-150*time.Millisecond || length > want+150*time.Millisecond {
					return fmt.Errorf("holds %v, want %v (%v)", length, want, err)
				}
				return nil
			}
			for _, lead := range []time.Duration{666 * time.Microsecond, 30 * time.Millisecond, 50 * time.Millisecond} {
				if err := export("lead-"+lead.String(), boundary.Add(-lead), boundary.Add(1500*time.Millisecond)); err != nil {
					t.Errorf("clip starting %v before the boundary: %v", lead, err)
				}
				if err := export("tail-"+lead.String(), boundary.Add(-1500*time.Millisecond), boundary.Add(lead)); err != nil {
					t.Errorf("clip ending %v after the boundary: %v", lead, err)
				}
			}
		})
	}
}

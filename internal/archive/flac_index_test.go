package archive

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
)

// FFmpeg's segment muxer writes no duration into FLAC segments, except the
// last one, whose header counts from the start of the run. Indexing must
// measure the packets instead of trusting either.
func TestFLACSegmentDurationsAreMeasured(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=d=7.3",
		"-c:a", "flac", "-f", "segment", "-segment_time", "2", "-reset_timestamps", "1",
		filepath.Join(dir, "s-%03d.flac")).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	header, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0",
		filepath.Join(dir, "s-003.flac")).Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("last segment header duration: %s", header)
	total := 0.0
	for i, want := range []float64{2.02, 2.0, 2.0, 1.29} {
		got, err := packetDuration(context.Background(), "ffprobe", filepath.Join(dir, "s-00"+string(rune('0'+i))+".flac"))
		if err != nil || math.Abs(got-want) > 0.05 {
			t.Fatalf("segment %d: %.3f (want about %.2f): %v", i, got, want, err)
		}
		total += got
	}
	if math.Abs(total-7.3) > 0.01 {
		t.Fatalf("segments add up to %.3f s, want 7.3", total)
	}
}

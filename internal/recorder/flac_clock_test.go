package recorder

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// At every Ogg chain boundary FFmpeg's timestamp correction loses one FLAC
// frame of media time (4096 samples) while all samples are still written.
// With many title changes the segment list and out_time fell behind the
// audio: 0.093 s per boundary, about 4 s an hour on a real station, so
// segments were placed early and long runs ended "media clock diverged".
// The recorder's FLAC plan times the output by its sample count; the
// manifest then ends where the audio ends.
func TestManyOggChainBoundariesKeepTheMediaClock(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	// Chains like a real FLAC station's: 4096-sample frames and a short
	// last frame (FFmpeg's default 1024-sample fixture frames do not show
	// the loss).
	var stream []byte
	for i := 0; i < 30; i++ {
		chain := filepath.Join(dir, fmt.Sprintf("chain%d.oga", i))
		out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("sine=frequency=%d:sample_rate=44100:duration=1.3", 300+10*i), "-ac", "2",
			"-af", "asetnsamples=n=4096:p=0", "-c:a", "flac", "-metadata", fmt.Sprintf("TITLE=Song %d", i), "-f", "ogg", chain).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		data, err := os.ReadFile(chain)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, data...)
	}
	input := filepath.Join(dir, "chained.oga")
	if err := os.WriteFile(input, stream, 0600); err != nil {
		t.Fatal(err)
	}
	source := decoded(t, "s16", input)
	held := float64(len(source)) / (44100 * 2 * 2)
	plan, err := Copy.Plan(SourceInfo{Codec: "flac", Channels: 2, SampleRate: 44100})
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-nostdin", "-v", "error", "-i", input, "-map", "0:a:0", "-vn", "-map_metadata", "-1", "-map_metadata:s:a", "-1"}
	args = append(args, plan.Args...)
	args = append(args, interruptionSafeOutput(plan.Ext)...)
	args = append(args, "-f", "segment", "-segment_time", "7", "-reset_timestamps", "1",
		"-segment_list", filepath.Join(dir, "segments.csv"), "-segment_list_type", "csv", filepath.Join(dir, "segment-%09d"+plan.Ext))
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	rows, err := readManifest(dir)
	if err != nil || len(rows) < 4 {
		t.Fatalf("%d segments listed: %v", len(rows), err)
	}
	var files []string
	for i, row := range rows {
		files = append(files, filepath.Join(dir, row.name))
		if i > 0 && math.Abs(row.start-rows[i-1].end) > 0.001 {
			t.Fatalf("manifest gap or overlap before %s: %.6f after %.6f", row.name, row.start, rows[i-1].end)
		}
	}
	if got := decoded(t, "s16", files...); len(got) != len(source) {
		t.Fatalf("segments hold %d bytes of samples, source %d", len(got), len(source))
	}
	// 29 boundaries used to lose about 29 x 0.093 s = 2.7 s.
	if end := rows[len(rows)-1].end; end < held-0.01 || end > held+0.01 {
		t.Fatalf("manifest ends at %.3f s, the audio at %.3f s", end, held)
	}
}

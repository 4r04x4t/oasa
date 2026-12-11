package archive

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// FFmpeg's segment muxer writes no duration into FLAC segments, except the
// last one, whose header counts from the start of the run. Indexing must
// measure the audio instead of trusting either.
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
	for i := 0; i < 4; i++ {
		path := filepath.Join(dir, "s-00"+string(rune('0'+i))+".flac")
		pcm, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", path,
			"-map", "0:a:0", "-f", "s16le", "-acodec", "pcm_s16le", "-").Output()
		if err != nil {
			t.Fatal(err)
		}
		want := float64(len(pcm)) / (2 * 44100)
		got, err := packetDuration(context.Background(), "ffprobe", path)
		if err != nil || math.Abs(got-want) > 1.0/44100 {
			t.Fatalf("segment %d: %.6f (decoded %.6f): %v", i, got, want, err)
		}
		if i < 3 && math.Abs(got-2) > 0.105 {
			t.Fatalf("segment %d: %.6f is not within one FLAC frame of 2 seconds", i, got)
		}
		total += got
	}
	if math.Abs(total-7.3) > 0.01 {
		t.Fatalf("segments add up to %.3f s, want 7.3", total)
	}
}

func TestFLACSampleDurationRejectsInvalidTiming(t *testing.T) {
	for _, output := range []string{
		`not json`,
		`{"streams":[{"sample_rate":"44100"}],"frames":[]}`,
		`{"streams":[{"sample_rate":"0"}],"frames":[{"nb_samples":1}]}`,
		`{"streams":[{"sample_rate":"44100"}],"frames":[{"nb_samples":0}]}`,
		`{"streams":[{"sample_rate":"44100"}],"frames":[{"nb_samples":65536}]}`,
		`{"streams":[{"sample_rate":"44100"},{"sample_rate":"44100"}],"frames":[{"nb_samples":1}]}`,
	} {
		if _, err := flacSampleDuration([]byte(output)); !errors.Is(err, ErrUnreadableMedia) {
			t.Errorf("accepted %s: %v", output, err)
		}
	}
}

func TestFLACSampleDurationSupportsMoreThanOneDay(t *testing.T) {
	output := `{"streams":[{"sample_rate":"8000"}],"frames":[` +
		strings.Repeat(`{"nb_samples":65535},`, 10548) + `{"nb_samples":1}]}`
	got, err := flacSampleDuration([]byte(output))
	if err != nil || got != float64(10548*65535+1)/8000 {
		t.Fatalf("duration %.6f: %v", got, err)
	}
}

func TestFLACDurationRejectsDecodeErrorsWithoutModifyingFile(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	path := filepath.Join(t.TempDir(), "broken.flac")
	encode(t, path, "-f", "lavfi", "-i", "sine=d=3", "-c:a", "flac")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = data[:len(data)-1000]
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := packetDuration(context.Background(), "ffprobe", path); err == nil {
		t.Fatal("accepted truncated FLAC")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("original changed: %v", err)
	}
}

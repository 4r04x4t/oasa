package archive

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestExportRejectsFailedProbeBeforePublication(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	failedProbe, err := exec.LookPath("false")
	if err != nil {
		t.Skip("false not installed")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "source.wav")
	if output, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"sine=frequency=440:duration=1", "-c:a", "pcm_s16le", input).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	span := Span{Segment: Segment{StationID: 1, Path: input, Start: start, End: start.Add(time.Second)}, Length: time.Second}
	output := filepath.Join(dir, "clip.mp3")
	prepared := false
	err = ExportWithToolsPrepared(context.Background(), dir, output, "mp3", []Span{span}, ffmpeg, failedProbe, func(string) error {
		prepared = true
		return nil
	})
	if err == nil || prepared {
		t.Fatal("invalid output was prepared or published")
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination exists or cannot be checked: %v", err)
	}
}

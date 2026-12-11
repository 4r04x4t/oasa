package recorder

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

func TestInspectFLACRepairBoundsProbes(t *testing.T) {
	for _, tc := range []struct {
		name, script string
	}{
		{"codec", "#!/bin/sh\nexec sleep 30\n"},
		{"format", "#!/bin/sh\ncase \"$*\" in *stream=codec_name*) printf 'flac\\n';; *) exec sleep 30;; esac\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := filepath.Join(t.TempDir(), "ffprobe")
			if err := os.WriteFile(probe, []byte(tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			if output, err := exec.Command("sh", "-n", probe).CombinedOutput(); err != nil {
				t.Fatalf("sh -n: %v: %s", err, output)
			}
			if shellcheck, err := exec.LookPath("shellcheck"); err == nil {
				if output, err := exec.Command(shellcheck, probe).CombinedOutput(); err != nil {
					t.Fatalf("shellcheck: %v: %s", err, output)
				}
			}
			_, err := inspectFLACRepair(context.Background(), probe, "fixture.flac", 150*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected probe timeout, got %v", err)
			}
		})
	}
}

// probeFormat returns ffprobe's format fields of a file.
func probeFormat(t *testing.T, path string, fields ...string) map[string]string {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format="+strings.Join(fields, ","),
		"-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", path, err)
	}
	values := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			values[key] = value
		}
	}
	return values
}

// Every FLAC segment of a run is a standalone file: STREAMINFO holds its own
// sample count and MD5, its frames are numbered from 0 (ffprobe start_time
// 0, a duration), the reference decoder verifies it, and the samples are
// unchanged. Before, FFmpeg's segment muxer left total_samples 0 and the
// MD5 unset in all but the last segment, which got the whole run's values
// (an MD5 mismatch for `flac -t`), and frame numbers continued across the
// files.
func TestFLACSegmentsAreStandaloneFiles(t *testing.T) {
	db, root, _ := salvageFixture(t)
	stream, source, total := chainedOggFLAC(t, "s16", 4.5, 5.5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/ogg")
		rate := int(float64(len(stream)) / total)
		pace(w, r, stream, 0, rate, func(p []byte) error { _, err := w.Write(p); return err })
		<-r.Context().Done()
	}))
	defer server.Close()
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 20 * time.Second}
	station := Station{ID: 1, Slug: "flac", URL: server.URL, Profile: Copy, SourceCodec: "flac", SegmentSeconds: 3}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	time.Sleep(time.Duration(total * 0.8 * float64(time.Second)))
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) < 2 {
		t.Fatalf("%d segments indexed: %v", len(segments), err)
	}
	flacTool, _ := exec.LookPath("flac")
	metaflac, _ := exec.LookPath("metaflac")
	var files []string
	for _, segment := range segments {
		path := segment.Path
		files = append(files, path)
		format := probeFormat(t, path, "start_time", "duration")
		if start, err := strconv.ParseFloat(format["start_time"], 64); err != nil || start != 0 {
			t.Errorf("%s: start_time %q, want 0", filepath.Base(path), format["start_time"])
		}
		duration, err := strconv.ParseFloat(format["duration"], 64)
		if err != nil || duration <= 0 {
			t.Errorf("%s: duration %q, want a positive number", filepath.Base(path), format["duration"])
		}
		if indexed := segment.End.Sub(segment.Start).Seconds(); duration > 0 && (indexed < duration-0.1 || indexed > duration+0.1) {
			t.Errorf("%s: indexed %.3f s, the file holds %.3f s", filepath.Base(path), indexed, duration)
		}
		if metaflac != "" {
			out, err := exec.Command(metaflac, "--show-total-samples", "--show-md5sum", path).Output()
			if err != nil {
				t.Fatalf("metaflac %s: %v", path, err)
			}
			lines := strings.Fields(string(out))
			if len(lines) != 2 || lines[0] == "0" || strings.Trim(lines[1], "0") == "" {
				t.Errorf("%s: total_samples/MD5 %q, want the segment's own values", filepath.Base(path), lines)
			}
		}
		if flacTool != "" {
			if out, err := exec.Command(flacTool, "-t", "-s", path).CombinedOutput(); err != nil {
				t.Errorf("%s: flac -t: %v %s", filepath.Base(path), err, out)
			}
		}
	}
	// The segments decode to the source's samples: with FFmpeg, and with the
	// reference decoder when it is installed.
	recorded := decoded(t, "s16", files...)
	if len(recorded) < len(source)/3 || !bytes.Equal(recorded, source[:len(recorded)]) {
		t.Fatalf("decoded segments (%d bytes) are not the start of the source's samples (%d bytes)", len(recorded), len(source))
	}
	if flacTool != "" {
		var reference []byte
		for _, path := range files {
			out, err := exec.Command(flacTool, "-d", "-c", "-s", "--force-raw-format", "--endian=little", "--sign=signed", path).Output()
			if err != nil {
				t.Fatalf("flac -d %s: %v", path, err)
			}
			reference = append(reference, out...)
		}
		if !bytes.Equal(reference, recorded) {
			t.Fatalf("the reference decoder yields %d bytes, FFmpeg %d, and they differ", len(reference), len(recorded))
		}
	}
	// A file the index knows is never rewritten again, even when asked.
	rewritten, err := finalizeFLAC(context.Background(), db, "ffmpeg", "ffprobe", nil, files[0])
	if err != nil || rewritten {
		t.Fatalf("indexed segment rewritten=%v err=%v, want untouched", rewritten, err)
	}
}

// A FLAC segment FFmpeg cannot read is kept as it is and reported.
func TestFinalizeFLACKeepsAnUnreadableOriginal(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "segment-000000000.flac")
	if err := os.WriteFile(path, []byte("fLaCnot really flac"), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if rewritten, err := finalizeFLAC(context.Background(), nil, "ffmpeg", "ffprobe", nil, path); err == nil || rewritten {
		t.Fatalf("rewritten=%v err=%v, want a failure", rewritten, err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("the unreadable original was changed")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, ".final-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}
}

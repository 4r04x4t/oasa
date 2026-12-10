package recorder

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// pace serves data at about bytesPerSecond after an initial burst.
func pace(w http.ResponseWriter, r *http.Request, data []byte, burst, bytesPerSecond int, write func([]byte) error) {
	chunk := bytesPerSecond / 10
	for offset := 0; offset < len(data); {
		end := min(offset+chunk, len(data))
		if offset < burst {
			end = min(burst, len(data))
		}
		if err := write(data[offset:end]); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		offset = end
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// An ICY server's stream title and name do not end up in the recorded
// segments' tags, and the recorder's own connection does not ask for inline
// titles at all.
func TestSegmentsCarryNoSourceTags(t *testing.T) {
	db, root, _ := salvageFixture(t)
	source := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, source, "30")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	const metaint = 4000
	asked := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		icy := r.Header.Get("Icy-MetaData") == "1"
		asked <- r.Header.Get("Icy-MetaData")
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("icy-name", "Stale Station Name")
		if icy {
			w.Header().Set("icy-metaint", fmt.Sprint(metaint))
		}
		sent := 0
		block := []byte("StreamTitle='Stale Artist - Connect Time Title';")
		meta := append([]byte{byte((len(block) + 15) / 16)}, block...)
		meta = append(meta, make([]byte, int(meta[0])*16-len(block))...)
		pace(w, r, data, 0, 8000, func(p []byte) error {
			for len(p) > 0 {
				n := len(p)
				if icy {
					n = min(n, metaint-sent%metaint)
				}
				if _, err := w.Write(p[:n]); err != nil {
					return err
				}
				sent += n
				p = p[n:]
				if icy && sent%metaint == 0 {
					if _, err := w.Write(meta); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}))
	defer server.Close()
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 10 * time.Second}
	station := Station{ID: 1, Slug: "tags", URL: server.URL, Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 2}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	time.Sleep(5 * time.Second)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if header := <-asked; header == "1" {
		t.Error("the capture asked for inline ICY metadata")
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) == 0 {
		t.Fatalf("segments=%v err=%v", segments, err)
	}
	for _, segment := range segments {
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format_tags:stream_tags", "-of", "default", segment.Path).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe: %v %s", err, out)
		}
		if bytes.Contains(out, []byte("Stale")) {
			t.Errorf("%s carries source tags:\n%s", filepath.Base(segment.Path), out)
		}
		raw, err := os.ReadFile(segment.Path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("Stale")) {
			t.Errorf("%s contains source metadata bytes", filepath.Base(segment.Path))
		}
	}
}

// chainedOggFLAC builds a chained Ogg FLAC stream the way FLAC radio
// broadcasts it: a new chain (with its own headers, frame numbers starting
// at 0 and a TITLE comment) at every title change. It returns the stream,
// its decoded samples and its length in seconds.
func chainedOggFLAC(t *testing.T, sampleFormat string, chains ...float64) ([]byte, []byte, float64) {
	t.Helper()
	dir := t.TempDir()
	var stream []byte
	total := 0.0
	for i, seconds := range chains {
		path := filepath.Join(dir, fmt.Sprintf("chain%d.oga", i))
		args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("sine=frequency=%d:sample_rate=44100:duration=%g", 300+100*i, seconds),
			"-ac", "2", "-sample_fmt", sampleFormat, "-c:a", "flac", "-metadata", fmt.Sprintf("TITLE=Song %d", i)}
		if sampleFormat == "s32" {
			args = append(args, "-bits_per_raw_sample", "24")
		}
		args = append(args, "-f", "ogg", path)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		stream = append(stream, data...)
		total += seconds
	}
	chained := filepath.Join(dir, "chained.oga")
	if err := os.WriteFile(chained, stream, 0600); err != nil {
		t.Fatal(err)
	}
	return stream, decoded(t, sampleFormat, chained), total
}

func decoded(t *testing.T, sampleFormat string, paths ...string) []byte {
	t.Helper()
	format := "s16le"
	if sampleFormat == "s32" {
		format = "s32le"
	}
	var all []byte
	for _, path := range paths {
		cmd := exec.Command("ffmpeg", "-nostdin", "-v", "quiet", "-i", "pipe:0", "-f", format, "-")
		in, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = in
		out, err := cmd.Output()
		in.Close()
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		all = append(all, out...)
	}
	return all
}

// A chained Ogg FLAC source recorded with the copy profile: the segments
// decode to exactly the source's samples, their timestamps never run
// backwards, and indexing covers all of them.
func TestChainedOggFLACRecordsLosslesslyWithContinuousTimestamps(t *testing.T) {
	for _, format := range []string{"s16", "s32"} {
		t.Run(format, func(t *testing.T) {
			db, root, _ := salvageFixture(t)
			stream, source, total := chainedOggFLAC(t, format, 2.6, 0.9, 3.3, 2.2, 2.5, 1.8, 3.0, 2.0)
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
			// Stop while the source is still sending.
			time.Sleep(time.Duration(total * 0.7 * float64(time.Second)))
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			runs, _ := filepath.Glob(filepath.Join(root, "recordings", "flac", "run-*"))
			if len(runs) != 1 {
				t.Fatalf("%d runs, want one uninterrupted run", len(runs))
			}
			rows, err := readManifest(runs[0])
			if err != nil || len(rows) < 3 {
				t.Fatalf("%d segments listed: %v", len(rows), err)
			}
			var files []string
			for _, row := range rows {
				file := filepath.Join(runs[0], row.name)
				files = append(files, file)
				out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "packet=pts",
					"-of", "csv=p=0", file).Output()
				if err != nil {
					t.Fatal(err)
				}
				last := int64(-1)
				for _, line := range strings.Fields(string(out)) {
					var pts int64
					fmt.Sscan(strings.TrimSuffix(line, ","), &pts)
					if pts < last {
						t.Fatalf("%s: timestamps run backwards (%d after %d)", row.name, pts, last)
					}
					last = pts
				}
			}
			recorded := decoded(t, format, files...)
			if len(recorded) < len(source)/3 || !bytes.Equal(recorded, source[:len(recorded)]) {
				t.Fatalf("decoded segments (%d bytes) are not the start of the source's samples (%d bytes)", len(recorded), len(source))
			}
			segments, err := archive.Segments(context.Background(), db, 1)
			if err != nil || len(segments) != len(files) {
				t.Fatalf("%d of %d segments indexed: %v", len(segments), len(files), err)
			}
			covered := 0.0
			for _, segment := range segments {
				covered += segment.End.Sub(segment.Start).Seconds()
			}
			bytesPerSecond := 44100 * 2 * 2.0
			if format == "s32" {
				bytesPerSecond *= 2
			}
			if held := float64(len(recorded)) / bytesPerSecond; covered < held-0.05 || covered > held+0.05 {
				t.Fatalf("indexed %.3f s, segments hold %.3f s", covered, held)
			}
		})
	}
}

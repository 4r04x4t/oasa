package recorder

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func argValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestEfficientAndLosslessPlans(t *testing.T) {
	effort, err := FixedEffort(7)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		profile  Profile
		info     SourceInfo
		ext      string
		rate     string
		level    string
		decision string
	}{
		{Efficient, SourceInfo{Codec: "mp3", BitRate: 128000, Channels: 2}, ".opus", "64k", "7", "opus 64k (efficient re-encode of mp3 128k)"},
		{Efficient, SourceInfo{Codec: "mp3", BitRate: 320000, Channels: 2}, ".opus", "128k", "7", "opus 128k (efficient re-encode of mp3 320k)"},
		{Efficient, SourceInfo{Codec: "mp3", BitRate: 64000, Channels: 2}, ".opus", "48k", "7", "opus 48k (efficient re-encode of mp3 64k)"},
		{Efficient, SourceInfo{Codec: "mp3", BitRate: 64000, Channels: 1}, ".opus", "32k", "7", "opus 32k (efficient re-encode of mp3 64k)"},
		{Efficient, SourceInfo{Codec: "mp3", Channels: 2}, ".opus", "96k", "7", "opus 96k (efficient re-encode of mp3)"},
		{Efficient, SourceInfo{Codec: "aac", BitRate: 128000, Channels: 2}, ".aac", "", "", "copy"},
		{Efficient, SourceInfo{Codec: "opus", Channels: 2}, ".opus", "", "", "copy"},
		{Efficient, SourceInfo{Codec: "flac", Channels: 2}, ".opus", "128k", "7", "opus 128k (efficient re-encode of flac)"},
		{Efficient, SourceInfo{Codec: "ac3", BitRate: 192000, Channels: 2}, ".opus", "128k", "7", "opus 128k (source codec ac3 cannot be copied)"},
		{Lossless, SourceInfo{Codec: "mp3", BitRate: 128000}, ".mp3", "", "", "copy"},
		// FLAC is re-encoded losslessly instead of copied (continuous
		// timestamps for chained Ogg FLAC sources).
		{Lossless, SourceInfo{Codec: "flac"}, ".flac", "", "7", flacRecode},
		{Lossless, SourceInfo{Codec: "pcm_s16le", Channels: 2}, ".flac", "", "7", "flac (lossless; source codec pcm_s16le cannot be copied)"},
	}
	for _, c := range cases {
		plan, err := c.profile.PlanWith(c.info, effort)
		if err != nil {
			t.Fatalf("%s %+v: %v", c.profile, c.info, err)
		}
		if plan.Ext != c.ext || plan.Decision != c.decision || argValue(plan.Args, "-b:a") != c.rate ||
			argValue(plan.Args, "-compression_level") != c.level {
			t.Errorf("%s %+v: %+v", c.profile, c.info, plan)
		}
	}
	for _, profile := range []Profile{Efficient, Lossless} {
		if _, err := profile.Plan(SourceInfo{}); err == nil {
			t.Errorf("%s accepted an unprobed source", profile)
		}
	}
	// The default effort is the best level, also for the existing profiles.
	plan, err := Music96.Plan(SourceInfo{Codec: "aac"})
	if err != nil || argValue(plan.Args, "-compression_level") != "10" || argValue(plan.Args, "-application") != "audio" {
		t.Fatalf("default effort: %+v %v", plan, err)
	}
}

func TestChooseEffort(t *testing.T) {
	// A desktop: 8 cores, Opus at level 10 runs 300x real time per core.
	if e := ChooseEffort(8, 300, 20); e.Opus != 10 || e.FLAC != 8 {
		t.Errorf("fast machine: %+v", e)
	}
	// A single slow core with many stations has to give up effort, but never
	// below level 0.
	// 8 encoders at 20x real time need 40% of the core at level 10, more than
	// the 25% budget, so the level drops (to 4 by the cost model).
	slow := ChooseEffort(1, 20, 8)
	if slow.Opus != 4 || slow.FLAC != 2 {
		t.Errorf("slow machine: %+v", slow)
	}
	if e := ChooseEffort(1, 10, 100); e.Opus != 0 || e.FLAC != 2 {
		t.Errorf("overloaded machine: %+v", e)
	}
	// More encoders never raise the level.
	previous := 11
	for encoders := 1; encoders <= 64; encoders *= 2 {
		e := ChooseEffort(2, 60, encoders)
		if e.Opus > previous {
			t.Fatalf("level rose with more encoders: %d encoders -> %+v", encoders, e)
		}
		previous = e.Opus
	}
	if _, err := FixedEffort(11); err == nil {
		t.Error("level 11 accepted")
	}
	if e, err := FixedEffort(3); err != nil || e.Opus != 3 || e.FLAC != 3 {
		t.Errorf("fixed: %+v %v", e, err)
	}
}

func TestMeasureOpusSpeed(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	speed, err := MeasureOpusSpeed(context.Background(), "ffmpeg")
	if err != nil || speed <= 1 {
		t.Fatalf("speed %.1f: %v", speed, err)
	}
	if _, err := MeasureOpusSpeed(context.Background(), "/nonexistent/ffmpeg"); err == nil {
		t.Fatal("missing ffmpeg not reported")
	}
}

// Real FFmpeg: a live MP3 stream recorded with the efficient profile becomes
// Opus, and a PCM stream recorded with the lossless profile becomes FLAC.
func TestEfficientAndLosslessCaptureLiveStreams(t *testing.T) {
	cases := []struct {
		name, contentType, codec, ext, decision string
		encode                                  []string
	}{
		{"efficient", "audio/mpeg", "opus", ".opus", "opus 64k (efficient re-encode of mp3 128k), level 4",
			[]string{"-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k", "-f", "mp3"}},
		{"lossless", "audio/wav", "flac", ".flac", "flac (lossless; source codec pcm_s16le cannot be copied), level 4",
			[]string{"-ac", "2", "-c:a", "pcm_s16le", "-f", "wav"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, root, _ := salvageFixture(t)
			source := filepath.Join(t.TempDir(), "source")
			args := append([]string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=20"}, c.encode...)
			if out, err := exec.Command("ffmpeg", append(args, source)...).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, out)
			}
			data, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.contentType)
				chunk := len(data) / 100
				for offset := 0; offset < len(data); offset += chunk {
					if _, err := w.Write(data[offset:min(offset+chunk, len(data))]); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
						return
					case <-time.After(150 * time.Millisecond):
					}
				}
			}))
			defer server.Close()
			effort, _ := FixedEffort(4)
			reported := make(chan string, 4)
			recordings := filepath.Join(root, "recordings")
			w := Worker{DB: db, Root: recordings, StallAfter: 10 * time.Second, Effort: func() Effort { return effort },
				OnSource: func(_ SourceInfo, decision string) { reported <- decision }}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- w.Run(ctx, Station{ID: 1, Slug: c.name, URL: server.URL, Profile: Profile(c.name), SegmentSeconds: 2})
			}()
			select {
			case decision := <-reported:
				if decision != c.decision {
					t.Fatalf("decision %q", decision)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("source was not probed")
			}
			var segment string
			deadline := time.Now().Add(20 * time.Second)
			for segment == "" && time.Now().Before(deadline) {
				matches, _ := filepath.Glob(filepath.Join(recordings, c.name, "run-*", "segment-000000000"+c.ext))
				next, _ := filepath.Glob(filepath.Join(recordings, c.name, "run-*", "segment-000000001"+c.ext))
				if len(matches) == 1 && len(next) == 1 {
					segment = matches[0]
				}
				time.Sleep(200 * time.Millisecond)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if segment == "" {
				t.Fatal("no finished segment")
			}
			out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name",
				"-of", "default=noprint_wrappers=1:nokey=1", segment).Output()
			if err != nil || strings.TrimSpace(string(out)) != c.codec {
				t.Fatalf("segment codec %q: %v", out, err)
			}
			// The finished segment must also be indexed with its real length
			// (FLAC segments carry no duration in their header).
			var duration float64
			if err := db.QueryRow(`SELECT duration_sec FROM segments WHERE filepath=?`, segment).Scan(&duration); err != nil ||
				duration < 1.5 || duration > 2.5 {
				t.Fatalf("segment index: duration %.2f: %v", duration, err)
			}
		})
	}
}

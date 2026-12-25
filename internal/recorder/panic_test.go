package recorder

import (
	"context"
	"path/filepath"
	"regexp"
	"syscall"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

// A panic in the recorder costs one capture attempt: FFmpeg is stopped and
// the station connects again.
func TestRecorderSurvivesAPanic(t *testing.T) {
	db, root, _ := salvageFixture(t)
	worker := &Worker{DB: db, Root: root, FFmpeg: reportingFFmpeg(t, 1000, filepath.Join(t.TempDir(), "mark")), FFprobe: "ffprobe"}
	station := Station{ID: 1, Slug: "live", URL: "http://127.0.0.1:1/stream", Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 60}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var pids []int
	var backoff string
	worker.OnProcess = func(pid int) {
		if pid != 0 {
			pids = append(pids, pid)
		}
	}
	worker.OnEvent = func(state string, cause error) {
		if state == "backoff" {
			backoff = state
			if cause != nil {
				backoff += ": " + cause.Error()
			}
		}
	}
	progress := 0
	var alive error
	worker.OnProgress = func(int64) {
		progress++
		if progress == 1 {
			panic("test")
		}
		// The second capture runs: the first FFmpeg must be gone.
		alive = syscall.Kill(pids[0], 0)
		cancel()
	}
	if err := worker.Run(ctx, station); err != nil {
		t.Fatal(err)
	}
	if progress < 2 || len(pids) != 2 || alive != syscall.ESRCH {
		t.Fatalf("progress=%d captures=%v first process: %v", progress, pids, alive)
	}
	// No new text reaches the interface.
	if backoff != "backoff" {
		t.Fatalf("event %q", backoff)
	}
}

func TestStatusTitleSurvivesAPanic(t *testing.T) {
	db := titlesOnlyDB(t, "http://127.0.0.1:1/stream", "timestamps")
	manager := NewManager(context.Background(), db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.TitleSource = func(context.Context, int64) (string, string, error) { return TitleSourceStatus, "First", nil }
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := manager.Stop(ctx, 1); err != nil {
			t.Error(err)
		}
	}()
	waitTrack(t, manager, "First")
	observer := manager.runs[1].titles.observer
	observer.Rules = metadata.Rules{Ignore: []*regexp.Regexp{nil}} // makes Observe panic
	if _, err := manager.ObserveStatusTitle(context.Background(), 1, "Second", time.Now()); err != nil {
		t.Fatal(err)
	}
	// Nothing was left locked.
	observer.Rules = metadata.Rules{}
	if _, err := manager.ObserveStatusTitle(context.Background(), 1, "Third", time.Now()); err != nil {
		t.Fatal(err)
	}
	waitTrack(t, manager, "Third")
}

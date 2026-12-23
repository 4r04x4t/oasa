package recorder

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A stable source can keep one FFmpeg connection for more than 30 days.
// Segments closed after that are indexed like earlier ones. A fake FFmpeg
// starts its media clock just before the 30-day mark, writes real MP3
// segments and reports progress in real time.
func TestCaptureLongerThanThirtyDaysIsIndexed(t *testing.T) {
	needFFmpeg(t)
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	db, root, _ := salvageFixture(t)
	fixture := filepath.Join(t.TempDir(), "two.mp3")
	tone(t, fixture, "2.0")
	const begin = 30*24*3600 - 4 // seconds
	script := filepath.Join(t.TempDir(), "ffmpeg")
	body := fmt.Sprintf(`#!/bin/sh
case "$*" in *segments.csv*) ;; *) exec %q "$@";; esac
for a in "$@"; do last=$a; done
dir=$(dirname "$last")
trap 'exit 0' INT
i=0
while [ $i -lt 600 ]; do
  if [ $i -gt 0 ] && [ $((i %% 4)) -eq 0 ]; then
    n=$((i/4-1)); f=$(printf 'segment-%%09d.mp3' $n); s=$((%d+n*2))
    cp %q "$dir/$f"; echo "$f,$s.000000,$((s+2)).000000" >> "$dir/segments.csv"
  fi
  echo "out_time_us=$(((%d*2+i)*500000))"; echo "progress=continue"
  i=$((i+1))
  sleep 0.5
done
`, real, begin, fixture, begin)
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), FFmpeg: script}
	station := Station{ID: 1, Slug: "long", URL: "http://127.0.0.1:1/x", Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 2}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	time.Sleep(11 * time.Second)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := w.Recover(context.Background(), station); err != nil {
		t.Errorf("recovery: %v", err)
	}
	lists, _ := filepath.Glob(filepath.Join(root, "recordings", "long", "run-*", "segments.csv"))
	closed, _ := filepath.Glob(filepath.Join(root, "recordings", "long", "run-*", "segment-*.mp3"))
	if len(lists) != 1 || len(closed) < 4 {
		t.Fatalf("%d runs, %d closed segments", len(lists), len(closed))
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n < len(closed) {
		t.Fatalf("%d of %d closed segments indexed", n, len(closed))
	}
}

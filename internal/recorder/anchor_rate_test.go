package recorder

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// reportingFFmpeg is an FFmpeg stand-in: it opens a segment, reports reports
// half a second apart, marks that it did and then repeats the last one, as a
// source between two HLS fragments does.
func reportingFFmpeg(t *testing.T, reports int, mark string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ffmpeg")
	body := `#!/bin/sh
case "$*" in *-segment_list*) ;; *) exit 1;; esac
for a; do pattern=$a; done
trap 'exit 0' INT
printf audio > "${pattern%/*}/segment-000000000.mp3"
i=0
while :; do
	sleep 0.5
	if [ $i -lt ` + strconv.Itoa(reports) + ` ]; then i=$((i+1)); else : > '` + mark + `'; fi
	echo "out_time_us=$((i*500000))"
	echo progress=continue
done
`
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	return script
}

// run.json costs a file and a directory fsync, so it is not rewritten for
// every progress report; the latest report still reaches it, when the reports
// stand still and when the run ends.
func TestRunAnchorIsSavedAboutOnceASecond(t *testing.T) {
	for _, test := range []struct {
		name    string
		reports int
		stop    bool // stop as soon as the last report was made
	}{{"standing still", 10, false}, {"stopped", 4, true}} {
		t.Run(test.name, func(t *testing.T) {
			db, root, _ := salvageFixture(t)
			mark := filepath.Join(t.TempDir(), "mark")
			worker := &Worker{DB: db, Root: root, FFmpeg: reportingFFmpeg(t, test.reports, mark), FFprobe: "ffprobe"}
			station := Station{ID: 1, Slug: "live", URL: "http://127.0.0.1:1/stream", Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 60}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- worker.Run(ctx, station) }()
			defer func() {
				cancel()
				<-done
			}()
			want := int64(test.reports) * 500000
			saved := map[int64]bool{}
			var dir string
			var marked time.Time
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				select {
				case err := <-done:
					done <- err
					t.Fatalf("the recorder ended: %v", err)
				default:
				}
				if files, _ := filepath.Glob(filepath.Join(root, "live", "run-*", "run.json")); len(files) == 1 {
					dir = filepath.Dir(files[0])
					if anchor, err := readAnchor(dir); err == nil {
						saved[anchor.TrustedUS] = true
					}
				}
				if _, err := os.Stat(mark); err == nil && marked.IsZero() {
					marked = time.Now()
				}
				if test.stop && !marked.IsZero() || !test.stop && saved[want] {
					break
				}
				if !marked.IsZero() && time.Since(marked) > 2500*time.Millisecond || time.Now().After(deadline) {
					t.Fatalf("the last report was not saved: %v", saved)
				}
			}
			if test.stop {
				cancel()
				<-done
				done <- nil
				anchor, err := readAnchor(dir)
				if err != nil || anchor.TrustedUS != want {
					t.Fatalf("saved at the end: %+v %v", anchor, err)
				}
				return
			}
			if len(saved) > test.reports*2/3 {
				t.Fatalf("run.json was rewritten %d times for %d reports", len(saved), test.reports)
			}
		})
	}
}

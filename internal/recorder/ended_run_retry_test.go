package recorder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A run can end while its segments cannot be indexed (ffprobe missing during
// an FFmpeg upgrade, a long database lock, a full disk). They are indexed
// once that is over, also while the station keeps recording in its next run,
// not only when the station is started again.
func TestEndedRunIsIndexedWhileStationKeepsRecording(t *testing.T) {
	needFFmpeg(t)
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, fixture, "240")
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var connections atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := len(data)
		if connections.Add(1) == 1 {
			limit = 8 * 8000 // the first connection drops after 8 s
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		begin := time.Now()
		for from := 0; from < limit; from += 800 {
			if _, err := w.Write(data[from:min(from+800, limit)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Until(begin.Add(time.Duration(from/800+1) * 100 * time.Millisecond))):
			}
		}
	}))
	defer source.Close()
	// ffprobe fails as with missing shared libraries until it is "upgraded".
	tools := t.TempDir()
	upgraded := filepath.Join(tools, "upgraded")
	probe := filepath.Join(tools, "ffprobe")
	if err := os.WriteFile(probe, []byte(fmt.Sprintf("#!/bin/sh\n[ -e %q ] || exit 127\nexec %q \"$@\"\n", upgraded, real)), 0700); err != nil {
		t.Fatal(err)
	}
	db, root, _ := salvageFixture(t)
	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), FFprobe: probe}
	station := Station{ID: 1, Slug: "s", URL: source.URL, Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 2}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	defer func() { cancel(); <-done }()
	wait := func(what string, limit time.Duration, ok func() bool) bool {
		for deadline := time.Now().Add(limit); !ok(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("timeout: %s", what)
				return false
			}
		}
		return true
	}
	if !wait("the station reconnects", time.Minute, func() bool { return connections.Load() >= 2 }) {
		return
	}
	first, _ := filepath.Glob(filepath.Join(root, "recordings", "s", "run-*", "salvaged.json"))
	runs, _ := filepath.Glob(filepath.Join(root, "recordings", "s", "run-*", "run.json"))
	if len(runs) == 0 || len(first) != 0 {
		t.Fatalf("runs %v, salvage markers %v", runs, first)
	}
	ended := filepath.Dir(runs[0])
	for _, run := range runs { // the one that already has a closed list
		if rows, _ := readManifest(filepath.Dir(run)); len(rows) >= 3 {
			ended = filepath.Dir(run)
		}
	}
	rows, err := readManifest(ended)
	if err != nil || len(rows) < 3 {
		t.Fatalf("%d segments in the ended run: %v", len(rows), err)
	}
	if err := os.WriteFile(upgraded, nil, 0600); err != nil {
		t.Fatal(err)
	}
	indexed := func(where string) int { return count(t, db, "SELECT count(*) FROM segments WHERE filepath "+where) }
	inEnded := fmt.Sprintf("LIKE '%s/%%'", ended)
	if !wait("the next run is indexed", time.Minute, func() bool { return indexed("NOT "+inEnded) >= 2 }) {
		return
	}
	wait(fmt.Sprintf("all %d segments of the ended run are indexed", len(rows)), 75*time.Second, func() bool { return indexed(inEnded) >= len(rows) })
	t.Logf("ended run: %d of %d segments indexed; current run: %d", indexed(inEnded), len(rows), indexed("NOT "+inEnded))
}

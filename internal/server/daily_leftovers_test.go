package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// OASA was killed while it rendered an Ogg day that begins inside a segment:
// the cut parts (up to an hour of audio) are removed at the next start like
// the other temporary files. Finished files stay.
func TestLeftoversOfAKilledRenderingAreRemovedAtStart(t *testing.T) {
	s, _ := dailyFixture(t)
	dir := filepath.Join(s.Exports, "daily", "test")
	cut := filepath.Join(dir, ".day-cut-123456")
	list, finished := filepath.Join(dir, ".day-9.ffconcat"), filepath.Join(dir, "test-20260301.opus")
	if err := os.MkdirAll(cut, 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(cut, "part-00000.opus"), list, finished} {
		if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.RunDailyArchive(ctx, time.Hour) }()
	exists := func(path string) bool { _, err := os.Lstat(path); return err == nil }
	for deadline := time.Now().Add(10 * time.Second); (exists(cut) || exists(list)) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if exists(cut) || exists(list) {
		t.Errorf("left behind: the cut parts %v, the list %v", exists(cut), exists(list))
	}
	if !exists(finished) {
		t.Error("a finished file was removed")
	}
}

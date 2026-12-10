package recorder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/limits"
)

// A running recorder's indexing pass does not wait while every slot of
// OASA_INDEX_WORKERS is taken: it returns at once without an error, and
// the segments are indexed by a later pass.
func TestLiveIndexingSkipsWhenSlotsAreBusy(t *testing.T) {
	db, root, dir := salvageFixture(t)
	for i := 0; i < 2; i++ {
		tone(t, filepath.Join(dir, fmt.Sprintf("segment-%09d.mp3", i)), "1.0")
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 2500000}, true); err != nil {
		t.Fatal(err)
	}
	list := "segment-000000000.mp3,0,1.0\nsegment-000000001.mp3,1.0,2.0\n"
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	pool := limits.NewPool(limits.PoolIndex, 1)
	archive.SetIndexGate(pool)
	defer archive.SetIndexGate(nil)
	hold, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	seen := newIndexState()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := indexManifest(archive.WithoutIndexWait(ctx), db, root, 1, dir, "ffprobe", seen, nil); err != nil {
		t.Fatalf("busy pass: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second || len(seen.done) != 0 || count(t, db, "SELECT count(*) FROM segments") != 0 {
		t.Fatalf("busy pass waited %s or indexed %v", elapsed, seen.done)
	}
	hold()
	if err := indexManifest(archive.WithoutIndexWait(ctx), db, root, 1, dir, "ffprobe", seen, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM segments"); n != 2 {
		t.Fatalf("segments=%d after the slot was free", n)
	}
}

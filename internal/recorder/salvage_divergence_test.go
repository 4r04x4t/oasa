package recorder

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// After a clock divergence FFmpeg is stopped and closes its segment. When
// the source delivers whole HLS segments, the closed file ends several
// seconds past the last trusted media time. The audio up to the trusted time
// is salvaged, as it is for a segment FFmpeg left open; only the rest is
// left out, and the original file is not modified.
func TestSalvageKeepsTrustedPartOfClosedSegmentAfterDivergence(t *testing.T) {
	db, root, dir := salvageFixture(t)
	const trusted = 39.0
	original := filepath.Join(dir, "segment-000000000.mp3")
	tone(t, original, "42.0")
	before, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: trusted * 1e6}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,42.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Root: root}
	if err := w.Recover(context.Background(), Station{ID: 1, Slug: "station"}); err != nil {
		t.Fatal(err)
	}
	marker, _ := os.ReadFile(filepath.Join(dir, salvageMarker))
	var seconds float64
	if err := db.QueryRow(`SELECT COALESCE(sum(duration_sec),0) FROM segments WHERE status='completed'`).Scan(&seconds); err != nil {
		t.Fatal(err)
	}
	if seconds < trusted-0.5 {
		t.Fatalf("%.1f s of %.0f s of trusted audio is on the timeline; marker %s", seconds, trusted, marker)
	}
	if limit := trusted + salvageSlack.Seconds() + 0.2; seconds > limit {
		t.Fatalf("%.1f s indexed, more than the trusted clock allows (%.1f s)", seconds, limit)
	}
	if after, err := os.ReadFile(original); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the original segment was modified: %v", err)
	}
}

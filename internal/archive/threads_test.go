package archive

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestFFmpegThreadArgs(t *testing.T) {
	defer SetFFmpegThreads(0)
	if threadArgs() != nil {
		t.Fatal("by default FFmpeg decides; no -threads option")
	}
	SetFFmpegThreads(3)
	if got := strings.Join(threadArgs(), " "); got != "-threads 3" {
		t.Fatalf("args: %q", got)
	}
}

type countingGate struct {
	entered, left int
	full          bool
}

func (g *countingGate) TryAcquire() (func(), bool) {
	if g.full {
		return func() {}, false
	}
	g.entered++
	return func() { g.left++ }, true
}

func (g *countingGate) Acquire(context.Context) (func(), error) {
	g.entered++
	return func() { g.left++ }, nil
}

func TestIndexGateWrapsIndexing(t *testing.T) {
	gate := &countingGate{}
	SetIndexGate(gate)
	defer SetIndexGate(nil)
	// The file does not exist: indexing fails, but the slot is released.
	if err := indexFile(context.Background(), nil, 1, t.TempDir()+"/missing.mp3", time.Time{}, 0, false, "ffprobe"); err == nil {
		t.Fatal("missing file indexed")
	}
	if gate.entered != 1 || gate.left != 1 {
		t.Fatalf("gate: %+v", gate)
	}
}

// A running recorder's periodic indexing never waits for a slot: when the
// pool is full it gets ErrIndexBusy at once and tries again later.
func TestIndexWithoutWaitReturnsBusy(t *testing.T) {
	gate := &countingGate{full: true}
	SetIndexGate(gate)
	defer SetIndexGate(nil)
	ctx := WithoutIndexWait(context.Background())
	if err := indexFile(ctx, nil, 1, t.TempDir()+"/missing.mp3", time.Time{}, 0, false, "ffprobe"); !errors.Is(err, ErrIndexBusy) {
		t.Fatalf("got %v", err)
	}
	gate.full = false
	if err := indexFile(ctx, nil, 1, t.TempDir()+"/missing.mp3", time.Time{}, 0, false, "ffprobe"); err == nil || errors.Is(err, ErrIndexBusy) {
		t.Fatalf("free slot: %v", err)
	}
	if gate.entered != 1 || gate.left != 1 {
		t.Fatalf("gate: %+v", gate)
	}
}

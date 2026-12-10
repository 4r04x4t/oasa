package archive

import (
	"context"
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

type countingGate struct{ entered, left int }

func (g *countingGate) Acquire(context.Context) (func(), error) {
	g.entered++
	return func() { g.left++ }, nil
}

func TestIndexGateWrapsIndexing(t *testing.T) {
	gate := &countingGate{}
	SetIndexGate(gate)
	defer SetIndexGate(nil)
	// The file does not exist: indexing fails, but the slot is released.
	if err := indexFile(context.Background(), nil, 1, t.TempDir()+"/missing.mp3", time.Time{}, 0, "ffprobe"); err == nil {
		t.Fatal("missing file indexed")
	}
	if gate.entered != 1 || gate.left != 1 {
		t.Fatalf("gate: %+v", gate)
	}
}

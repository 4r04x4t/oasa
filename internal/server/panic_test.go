package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

// A panic would end the process and with it every recording. In background
// work it ends only the piece of work it happened in.

func TestQueueGoesOnAfterAPanickingJob(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runs := 0
	err := s.runQueue(ctx, limits.PoolExports, time.Millisecond, "test queue", func(context.Context) error {
		if runs++; runs == 1 {
			panic("broken job")
		}
		cancel()
		return nil
	})
	if err != nil || runs != 2 {
		t.Fatalf("%d runs, error %v", runs, err)
	}
}

func TestParallelEachGoesOnAfterAPanic(t *testing.T) {
	var done atomic.Int32
	parallelEach(1, []int{1, 2, 3}, func(i int) {
		if i == 1 {
			panic("broken item")
		}
		done.Add(1)
	})
	if done.Load() != 2 {
		t.Fatalf("%d of the other items ran", done.Load())
	}
}

type panickingReader struct{}

func (panickingReader) Run(context.Context) { panic("broken tag") }

// The reader that panicked is forgotten, so the next pass starts a new one.
func TestPanickingHLSReaderIsStartedAgain(t *testing.T) {
	run := &hlsRun{cancel: func() {}}
	s := &Server{epgTrackers: map[int64]*hlsRun{7: run}}
	s.epgWG.Add(1)
	s.runHLS(context.Background(), 7, run, panickingReader{})
	s.epgWG.Wait()
	if len(s.epgTrackers) != 0 {
		t.Fatalf("readers left: %d", len(s.epgTrackers))
	}
}

type panickingRecorders struct{ stateRecorder }

func (panickingRecorders) Snapshot(int64) (string, string, string) { panic("broken recorder") }

// A render that panics must give its slot back: with the default of one
// render worker, no day would be rendered until a restart.
func TestPanickingRenderReleasesItsSlot(t *testing.T) {
	s, _ := livenessServer(t)
	s.Limits = limits.New(limits.Defaults())
	s.Recorders = panickingRecorders{}
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at)
		VALUES(1,'One','one','https://invalid.example/stream',1,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := s.renderPending(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	release, err := s.Limits.Pool(limits.PoolRenders).Acquire(ctx)
	if err != nil {
		t.Fatalf("the render slot is still taken: %v", err)
	}
	release()
}

package archive

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
)

// ffmpegThreads is OASA_FFMPEG_THREADS; 0 lets FFmpeg decide.
var ffmpegThreads atomic.Int32

// SetFFmpegThreads sets the -threads value of encoding work: exports, clips,
// day renders, FLAC re-encoding, speech audio and transcoding recorders
// (from their next start). 0 omits the option. Stream copies are not
// affected.
func SetFFmpegThreads(n int) {
	if n < 0 {
		n = 0
	}
	ffmpegThreads.Store(int32(n))
}

// threadArgs returns the output option for encoding commands.
func threadArgs() []string {
	n := ffmpegThreads.Load()
	if n <= 0 {
		return nil
	}
	return []string{"-threads", strconv.Itoa(int(n))}
}

// IndexGate bounds how many segments are indexed and probed at once.
type IndexGate interface {
	Acquire(context.Context) (func(), error)
	TryAcquire() (func(), bool)
}

// ErrIndexBusy is returned under WithoutIndexWait when every indexing slot
// is taken; the caller tries again later.
var ErrIndexBusy = errors.New("all indexing slots are busy")

type noIndexWaitKey struct{}

// WithoutIndexWait marks indexing that must not wait for a slot of
// OASA_INDEX_WORKERS, such as a running recorder's periodic indexing: its
// supervision loop must keep reacting to Stop, Apply and stalls. When no
// slot is free, indexing returns ErrIndexBusy at once.
func WithoutIndexWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noIndexWaitKey{}, true)
}

var indexGate atomic.Pointer[IndexGate]

// SetIndexGate installs the pool of OASA_INDEX_WORKERS; nil removes it.
func SetIndexGate(gate IndexGate) {
	if gate == nil {
		indexGate.Store(nil)
		return
	}
	indexGate.Store(&gate)
}

func enterIndex(ctx context.Context) (func(), error) {
	gate := indexGate.Load()
	if gate == nil {
		return func() {}, nil
	}
	if ctx.Value(noIndexWaitKey{}) != nil {
		release, ok := (*gate).TryAcquire()
		if !ok {
			return nil, ErrIndexBusy
		}
		return release, nil
	}
	return (*gate).Acquire(ctx)
}

// ThreadArgs is the -threads output option of OASA_FFMPEG_THREADS (nil when
// FFmpeg decides), for recorders that transcode.
func ThreadArgs() []string { return threadArgs() }

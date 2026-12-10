package archive

import (
	"context"
	"strconv"
	"sync/atomic"
)

// ffmpegThreads is OASA_FFMPEG_THREADS; 0 lets FFmpeg decide.
var ffmpegThreads atomic.Int32

// SetFFmpegThreads sets the -threads value of encoding work: exports, clips,
// day renders, FLAC re-encoding and speech audio. 0 omits the option. Stream
// copies are not affected.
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
	return (*gate).Acquire(ctx)
}

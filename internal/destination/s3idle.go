package destination

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
)

// s3IdleTimeout is how long one wait for the storage service may take. A
// whole transfer has no limit: large files over slow links take hours.
const s3IdleTimeout = 5 * time.Minute

var errStalled = errors.New("the transfer stalled")

// idleTimer runs end when one wait for the network lasts longer than limit.
// The time spent on this side, such as a slow disk or the upload rate limit,
// does not count.
type idleTimer struct {
	mu    sync.Mutex
	timer *time.Timer
	limit time.Duration
	over  bool
}

func newIdleTimer(limit time.Duration, end func()) *idleTimer {
	return &idleTimer{limit: limit, timer: time.AfterFunc(limit, end)}
}

// wait starts the time again; local stops it while this side works.
func (t *idleTimer) wait() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.over {
		t.timer.Reset(t.limit)
	}
}

func (t *idleTimer) local() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.timer.Stop()
}

// stop ends the timer for good.
func (t *idleTimer) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.over = true
	t.timer.Stop()
}

// sentBody is the body of an upload. The transport reads more of it only
// when the service has taken what it had, so the time between two reads is
// time spent waiting for the service.
type sentBody struct {
	io.ReadCloser
	idle *idleTimer
}

func (b sentBody) Read(p []byte) (int, error) {
	b.idle.local()
	defer b.idle.wait()
	return b.ReadCloser.Read(p)
}

// receivedBody is the body of a response: only the time inside Read is spent
// waiting for the service.
type receivedBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	idle   *idleTimer
}

func (b receivedBody) Read(p []byte) (int, error) {
	b.idle.wait()
	n, err := b.ReadCloser.Read(p)
	b.idle.local()
	if err != nil && context.Cause(b.ctx) == errStalled {
		err = errStalled
	}
	return n, err
}

func (b receivedBody) Close() error {
	b.idle.stop()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

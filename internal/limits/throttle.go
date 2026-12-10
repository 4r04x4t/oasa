package limits

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

var timeNow = time.Now

// Throttle is a bandwidth limit in bytes per second, shared by every reader
// or writer wrapped with it. A nil *Throttle does not limit.
type Throttle struct {
	mu        sync.Mutex
	perSecond float64
	burst     float64
	tokens    float64
	last      time.Time
	throttled history
	// hist is where throttled streams are counted; nil means the throttle itself.
	hist *history
}

// NewThrottle returns a throttle of kbps kilobits per second; 0 returns nil
// (no limit).
func NewThrottle(kbps int) *Throttle {
	if kbps <= 0 {
		return nil
	}
	rate := float64(kbps) * 1000 / 8
	// A small burst keeps the rate even over short intervals.
	burst := max(rate/10, 4096)
	return &Throttle{perSecond: rate, burst: burst, tokens: burst, last: timeNow()}
}

// chunk is the largest piece moved per wait.
func (t *Throttle) chunk() int { return int(t.burst) }

// reserve takes n bytes and returns how long to wait before using them.
func (t *Throttle) reserve(n int) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := timeNow()
	if elapsed := now.Sub(t.last).Seconds(); elapsed > 0 {
		t.tokens = min(t.burst, t.tokens+elapsed*t.perSecond)
		t.last = now
	}
	t.tokens -= float64(n)
	if t.tokens >= 0 {
		return 0
	}
	return time.Duration(-t.tokens / t.perSecond * float64(time.Second))
}

func (t *Throttle) note() {
	if t.hist != nil {
		t.hist.add(timeNow())
		return
	}
	t.throttled.add(timeNow())
}

// ThrottledLastHour counts streams that had to wait in the last hour.
func (t *Throttle) ThrottledLastHour() int64 {
	if t == nil {
		return 0
	}
	return t.throttled.lastHour(timeNow())
}

type throttledReader struct {
	ctx     context.Context
	r       io.Reader
	t       *Throttle
	noticed bool
}

// Reader limits r to the throttle's rate; ctx ends a wait early.
func (t *Throttle) Reader(ctx context.Context, r io.Reader) io.Reader {
	if t == nil {
		return r
	}
	return &throttledReader{ctx: ctx, r: r, t: t}
}

func (r *throttledReader) Read(p []byte) (int, error) {
	if len(p) > r.t.chunk() {
		p = p[:r.t.chunk()]
	}
	n, err := r.r.Read(p)
	if n > 0 {
		if wait := r.t.reserve(n); wait > 0 {
			if !r.noticed {
				r.noticed = true
				r.t.note()
			}
			if serr := sleep(r.ctx, wait); serr != nil {
				return n, serr
			}
		}
	}
	return n, err
}

// ResponseWriter limits what is written to w to the throttle's rate. Header
// and status calls pass through unchanged.
type ResponseWriter struct {
	http.ResponseWriter
	ctx     context.Context
	t       *Throttle
	noticed bool
}

// Writer wraps w; a nil throttle returns w unchanged.
func (t *Throttle) Writer(ctx context.Context, w http.ResponseWriter) http.ResponseWriter {
	if t == nil {
		return w
	}
	return &ResponseWriter{ResponseWriter: w, ctx: ctx, t: t}
}

func (w *ResponseWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), w.t.chunk())
		if wait := w.t.reserve(n); wait > 0 {
			if !w.noticed {
				w.noticed = true
				w.t.note()
			}
			if err := sleep(w.ctx, wait); err != nil {
				return written, err
			}
		}
		m, err := w.ResponseWriter.Write(p[:n])
		written += m
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// Unwrap lets http.ResponseController reach the original writer.
func (w *ResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

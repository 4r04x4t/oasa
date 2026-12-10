package destination

import (
	"context"
	"io"
	"time"
)

const throttleBurst = 64 * 1024

// Throttle limits reads from r to bytesPerSecond with 64 KiB bursts and
// stops when ctx ends. A rate of 0 or less returns r unchanged (apart from
// the cancellation).
func Throttle(ctx context.Context, r io.Reader, bytesPerSecond int64) io.Reader {
	if bytesPerSecond <= 0 {
		return ctxReader{ctx: ctx, r: r}
	}
	return &throttled{ctx: ctx, r: r, rate: bytesPerSecond}
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type throttled struct {
	ctx   context.Context
	r     io.Reader
	rate  int64
	start time.Time
	sent  int64
}

func (t *throttled) Read(p []byte) (int, error) {
	if err := t.ctx.Err(); err != nil {
		return 0, err
	}
	if t.start.IsZero() {
		t.start = time.Now()
	}
	if len(p) > throttleBurst {
		p = p[:throttleBurst]
	}
	// Wait until sending len(p) more bytes stays within the rate, allowing
	// one burst ahead.
	due := t.start.Add(time.Duration(float64(t.sent+int64(len(p))-throttleBurst) / float64(t.rate) * float64(time.Second)))
	if wait := time.Until(due); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-t.ctx.Done():
			timer.Stop()
			return 0, t.ctx.Err()
		case <-timer.C:
		}
	}
	n, err := t.r.Read(p)
	t.sent += int64(n)
	return n, err
}

// UploadLimit wraps an upload body with a bandwidth limit shared by every
// upload to one destination (OASA_UPLOAD_KBPS), on top of the per-upload
// OASA_DESTINATION_KBPS.
type UploadLimit func(context.Context, io.Reader) io.Reader

// Limitable is implemented by stores that accept a shared upload limit. It
// is set once, before the store's first upload.
type Limitable interface {
	SetUploadLimit(UploadLimit)
}

// limitUpload applies the per-upload rate and then the shared limit.
func limitUpload(ctx context.Context, r io.Reader, bytesPerSecond int64, shared UploadLimit) io.Reader {
	r = Throttle(ctx, r, bytesPerSecond)
	if shared != nil {
		r = shared(ctx, r)
	}
	return r
}

// SetUploadLimit sets the shared upload limit of the S3 store.
func (c *S3) SetUploadLimit(limit UploadLimit) { c.shared = limit }

// SetUploadLimit sets the shared upload limit of the FTP store.
func (f *FTP) SetUploadLimit(limit UploadLimit) { f.shared = limit }

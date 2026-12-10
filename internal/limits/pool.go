package limits

import (
	"context"
	"sync"
	"sync/atomic"
)

// Pool bounds how many jobs of one kind run at once. Size 0 means no bound;
// the pool still counts busy jobs for the capacity view. A nil *Pool is a
// valid pool without a bound that counts nothing.
type Pool struct {
	Name   string
	size   int
	sem    chan struct{}
	busy   atomic.Int64
	queued atomic.Int64
}

// NewPool returns a pool of size jobs (0: unbounded).
func NewPool(name string, size int) *Pool {
	p := &Pool{Name: name, size: size}
	if size > 0 {
		p.sem = make(chan struct{}, size)
	}
	return p
}

// Size is the configured size; 0 means unbounded.
func (p *Pool) Size() int {
	if p == nil {
		return 0
	}
	return p.size
}

// Workers is the number of worker loops a queue should run: the size, at
// least 1.
func (p *Pool) Workers() int {
	if p == nil || p.size < 1 {
		return 1
	}
	return p.size
}

// Acquire waits for a free slot. The returned function releases it and is
// safe to call more than once.
func (p *Pool) Acquire(ctx context.Context) (func(), error) {
	if p == nil {
		return func() {}, ctx.Err()
	}
	if p.sem != nil {
		select {
		case p.sem <- struct{}{}:
		default:
			p.queued.Add(1)
			select {
			case p.sem <- struct{}{}:
				p.queued.Add(-1)
			case <-ctx.Done():
				p.queued.Add(-1)
				return func() {}, ctx.Err()
			}
		}
	}
	p.busy.Add(1)
	return p.releaser(), nil
}

// TryAcquire takes a free slot without waiting.
func (p *Pool) TryAcquire() (func(), bool) {
	if p == nil {
		return func() {}, true
	}
	if p.sem != nil {
		select {
		case p.sem <- struct{}{}:
		default:
			return func() {}, false
		}
	}
	p.busy.Add(1)
	return p.releaser(), true
}

func (p *Pool) releaser() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.busy.Add(-1)
			if p.sem != nil {
				<-p.sem
			}
		})
	}
}

// PoolStats is a pool's state for the capacity view.
type PoolStats struct {
	Name   string `json:"name"`
	Size   int    `json:"size"`
	Busy   int64  `json:"busy"`
	Queued int64  `json:"queued"`
}

// Stats reports the pool's current use.
func (p *Pool) Stats() PoolStats {
	if p == nil {
		return PoolStats{}
	}
	return PoolStats{Name: p.Name, Size: p.size, Busy: p.busy.Load(), Queued: p.queued.Load()}
}

// Concurrency bounds simultaneous operations per key (for example downloads
// per user). Keys at zero are removed, so the map only holds active keys.
type Concurrency struct {
	Name    string
	max     int
	mu      sync.Mutex
	active  map[string]int
	limited history
}

// NewConcurrency allows max operations per key at once; 0 means no bound.
func NewConcurrency(name string, max int) *Concurrency {
	return &Concurrency{Name: name, max: max, active: make(map[string]int)}
}

// Enter starts an operation for key. ok is false when the key is at its
// bound or the map is full.
func (c *Concurrency) Enter(key string) (release func(), ok bool) {
	if c == nil {
		return func() {}, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.max > 0 && (c.active[key] >= c.max || c.active[key] == 0 && len(c.active) >= DefaultMaxKeys) {
		c.limited.add(timeNow())
		return func() {}, false
	}
	c.active[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.active[key]--; c.active[key] <= 0 {
				delete(c.active, key)
			}
			c.mu.Unlock()
		})
	}, true
}

// Max is the bound per key (0: none).
func (c *Concurrency) Max() int {
	if c == nil {
		return 0
	}
	return c.max
}

// Active is the number of keys with running operations.
func (c *Concurrency) Active() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.active)
}

// LimitedLastHour counts refused operations in the last hour.
func (c *Concurrency) LimitedLastHour() int64 {
	if c == nil {
		return 0
	}
	return c.limited.lastHour(timeNow())
}

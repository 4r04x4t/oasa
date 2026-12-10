package limits

import (
	"container/list"
	"context"
	"math"
	"sync"
	"time"
)

// history counts limited events per minute over the last hour.
type history struct {
	mu     sync.Mutex
	counts [60]int64
	minute [60]int64
}

func (h *history) add(now time.Time) {
	m := now.Unix() / 60
	i := m % 60
	h.mu.Lock()
	if h.minute[i] != m {
		h.minute[i], h.counts[i] = m, 0
	}
	h.counts[i]++
	h.mu.Unlock()
}

func (h *history) lastHour(now time.Time) int64 {
	m := now.Unix() / 60
	var total int64
	h.mu.Lock()
	for i := range h.counts {
		if m-h.minute[i] < 60 {
			total += h.counts[i]
		}
	}
	h.mu.Unlock()
	return total
}

type bucket struct {
	key    string
	tokens float64
	last   time.Time
	warned bool
	// elem is the bucket's place in the recency list.
	elem *list.Element
}

// Decision is the outcome of Allow.
type Decision struct {
	OK bool
	// RetryAfter is how long until one request is allowed again.
	RetryAfter time.Duration
	// First is true for the first refusal after an allowed request, so a
	// caller can answer once and then stay silent.
	First bool
}

// Keyed is a token-bucket limiter per key (session, user, IP or host). The
// map is bounded: idle keys whose bucket is full again are swept once a
// minute, and when the map is still full the least recently used key goes.
// Both cost O(1) per request; only the minutely sweep walks the map.
type Keyed struct {
	Name      string
	perSecond float64
	burst     float64
	maxKeys   int
	mu        sync.Mutex
	keys      map[string]*bucket
	// recent orders the buckets, most recently used first.
	recent    list.List
	lastSweep time.Time
	hist      history
	// now overrides the clock in tests.
	now func() time.Time
}

// DefaultMaxKeys bounds every keyed limiter.
const DefaultMaxKeys = 10000

// NewKeyed returns a limiter allowing perMinute requests per key with the
// given burst. perMinute 0 disables it: every request is allowed.
func NewKeyed(name string, perMinute, burst int) *Keyed {
	if burst < 1 {
		burst = 1
	}
	return &Keyed{Name: name, perSecond: float64(perMinute) / 60, burst: float64(burst), maxKeys: DefaultMaxKeys,
		keys: make(map[string]*bucket)}
}

func newKeyedPerSecond(name string, perSecond float64, burst int) *Keyed {
	k := NewKeyed(name, 0, burst)
	k.perSecond = perSecond
	return k
}

func (k *Keyed) clock() time.Time {
	if k.now != nil {
		return k.now()
	}
	return time.Now()
}

// Enabled reports whether the limiter limits anything.
func (k *Keyed) Enabled() bool { return k != nil && k.perSecond > 0 }

// PerMinute is the configured rate.
func (k *Keyed) PerMinute() int {
	if k == nil {
		return 0
	}
	return int(math.Round(k.perSecond * 60))
}

// Burst is the configured burst.
func (k *Keyed) Burst() int {
	if k == nil {
		return 0
	}
	return int(k.burst)
}

// Keys is the number of keys currently held.
func (k *Keyed) Keys() int {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.keys)
}

// LimitedLastHour is how many requests were refused or delayed in the last
// hour.
func (k *Keyed) LimitedLastHour() int64 {
	if k == nil {
		return 0
	}
	return k.hist.lastHour(k.clock())
}

// Note records a limited event that was decided elsewhere.
func (k *Keyed) Note() {
	if k != nil {
		k.hist.add(k.clock())
	}
}

// bucketLocked returns key's bucket, refilled to now.
func (k *Keyed) bucketLocked(key string, now time.Time) *bucket {
	if now.Sub(k.lastSweep) >= time.Minute {
		k.sweepLocked(now)
	}
	b := k.keys[key]
	if b == nil {
		if len(k.keys) >= k.maxKeys {
			k.evictOldestLocked()
		}
		b = &bucket{key: key, tokens: k.burst, last: now}
		b.elem = k.recent.PushFront(b)
		k.keys[key] = b
		return b
	}
	k.recent.MoveToFront(b.elem)
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(k.burst, b.tokens+elapsed*k.perSecond)
		b.last = now
	}
	return b
}

// sweepLocked drops keys whose bucket has refilled completely: they behave
// exactly like a new key.
func (k *Keyed) sweepLocked(now time.Time) {
	k.lastSweep = now
	for key, b := range k.keys {
		if b.tokens+now.Sub(b.last).Seconds()*k.perSecond >= k.burst {
			k.recent.Remove(b.elem)
			delete(k.keys, key)
		}
	}
}

// evictOldestLocked drops the least recently used key.
func (k *Keyed) evictOldestLocked() {
	if e := k.recent.Back(); e != nil {
		b := k.recent.Remove(e).(*bucket)
		delete(k.keys, b.key)
	}
}

func (k *Keyed) retryAfter(tokens float64) time.Duration {
	if k.perSecond <= 0 {
		return 0
	}
	return time.Duration((1 - tokens) / k.perSecond * float64(time.Second))
}

// Allow takes one token for key, or reports how long to wait.
func (k *Keyed) Allow(key string) Decision {
	if !k.Enabled() {
		return Decision{OK: true}
	}
	now := k.clock()
	k.mu.Lock()
	b := k.bucketLocked(key, now)
	if b.tokens >= 1 {
		b.tokens--
		b.warned = false
		k.mu.Unlock()
		return Decision{OK: true}
	}
	first := !b.warned
	b.warned = true
	wait := k.retryAfter(b.tokens)
	k.mu.Unlock()
	k.hist.add(now)
	return Decision{RetryAfter: wait, First: first}
}

// Reserve takes one token for key even when none is left and returns how
// long the caller must wait before using it. Waiting callers queue up in
// order. A caller that gives up before using the token calls Cancel.
func (k *Keyed) Reserve(key string) time.Duration {
	if !k.Enabled() {
		return 0
	}
	now := k.clock()
	k.mu.Lock()
	b := k.bucketLocked(key, now)
	b.tokens--
	var wait time.Duration
	if b.tokens < 0 {
		wait = time.Duration(-b.tokens / k.perSecond * float64(time.Second))
	}
	k.mu.Unlock()
	if wait > 0 {
		k.hist.add(now)
	}
	return wait
}

// Cancel gives back a token taken by Reserve whose request was never made,
// so a cancelled or timed-out wait leaves no debt behind for later
// requests to the same key.
func (k *Keyed) Cancel(key string) {
	if !k.Enabled() {
		return
	}
	now := k.clock()
	k.mu.Lock()
	if b := k.keys[key]; b != nil {
		if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
			b.tokens = math.Min(k.burst, b.tokens+elapsed*k.perSecond)
			b.last = now
		}
		b.tokens = math.Min(k.burst, b.tokens+1)
	}
	k.mu.Unlock()
}

// Wait reserves a token for key and sleeps until it may be used. When ctx
// ends first, or its deadline comes before the token is due, the token is
// given back and ctx's error (or context.DeadlineExceeded) is returned.
func (k *Keyed) Wait(ctx context.Context, key string) error {
	return waitReserved(ctx, k.Reserve(key), func() { k.Cancel(key) })
}

// waitReserved sleeps for wait, which reservations made by the caller
// require. When the wait cannot finish within ctx, cancel gives those
// reservations back. A wait that would end after ctx's deadline fails at
// once instead of sleeping until the deadline.
func waitReserved(ctx context.Context, wait time.Duration, cancel func()) error {
	if deadline, ok := ctx.Deadline(); ok && wait > 0 && time.Until(deadline) < wait {
		cancel()
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	if err := sleep(ctx, wait); err != nil {
		cancel()
		return err
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RetryAfterSeconds rounds a wait up to whole seconds for the Retry-After
// header (at least 1).
func RetryAfterSeconds(d time.Duration) int {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		return 1
	}
	return s
}

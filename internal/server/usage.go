package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/usage"
)

// usage-caps: OASA counts what it receives, sends and stores, and holds or
// refuses work that would pass a configured cap. The counters live in
// go_usage_counters, one row per scope, key and period:
//
//	scope "data", key "total": bytes in and out in the data period
//	scope "in" and "out", key = source or sink (streams, finder, …)
//	scope "station", key = station id: bytes received in the data period
//	scope "destination", key = s3 or ftp: per calendar month (UTC), bytes
//	  uploaded (out) and downloaded (in) and class A and B operations
//
// The data period starts on OASA_DATA_CAP_RESET_DAY; the destination month
// is the calendar month, as storage providers bill.

// Data sources and sinks counted in the "in" and "out" scopes.
const (
	usageInStreams      = "streams"
	usageInFinder       = "finder"
	usageInEPG          = "epg"
	usageInObserver     = "observer"
	usageInDestinations = "destinations"
	usageOutUploads     = "uploads"
	usageOutWeb         = "web"
	usageOutTelegram    = "telegram"
)

// msgCapHeld is shown on held uploads; msgOutboundCap on refused downloads.
const (
	msgCapHeld     = "Held: a usage cap is reached; the upload continues next month or after the cap is raised"
	msgOutboundCap = "The monthly outgoing data cap is reached; files larger than 1 MiB cannot be downloaded until it resets or is raised"
	msgStorageCap  = "The storage cap is reached; new clips are refused until space is freed or the cap is raised"
)

// errStorageCap is returned by queueExportJob while a storage cap with the
// stop action refuses new clips.
var errStorageCap = errors.New("the storage cap is reached")

type counterKey struct{ scope, key, month string }

// usageCounter is one row of go_usage_counters.
type usageCounter struct {
	In  int64 `json:"bytes_in"`
	Out int64 `json:"bytes_out"`
	A   int64 `json:"ops_a"`
	B   int64 `json:"ops_b"`
}

func (c *usageCounter) add(d usageCounter) {
	c.In += d.In
	c.Out += d.Out
	c.A += d.A
	c.B += d.B
}

// stationCaps are a station's own caps from go_station_options.
type stationCaps struct {
	Name       string
	Slug       string
	StorageCap int64
	// Action is the station's storage action; "" means the global one.
	Action    string
	DataCapIn int64
}

// UsageMeter counts usage and answers cap checks. Its methods are safe on
// a nil meter, which counts nothing and never refuses.
type UsageMeter struct {
	DB *sql.DB
	// Now overrides the clock in tests.
	Now func() time.Time
	// OnHeld is called for every operation a cap refused (the capacity
	// view's "usage_caps" limit).
	OnHeld func()

	mu       sync.Mutex
	cfg      usage.Config
	counts   map[counterKey]*usageCounter
	dirty    map[counterKey]*usageCounter
	stations map[int64]stationCaps
	// stored is each destination's stored bytes from OASA's manifest plus
	// the bytes of other objects found by the last reconciliation.
	stored   map[string]int64
	reserved map[string]int64
	local    localUsage
	// blocks are the scopes whose cap refuses new work: "storage:0" and
	// "in:0" for the totals, "storage:ID" and "in:ID" per station.
	blocks      map[string]bool
	lastInbound map[int64]int64
}

// NewUsageMeter returns a meter with the given caps.
func NewUsageMeter(db *sql.DB, cfg usage.Config) *UsageMeter {
	if cfg.Destinations == nil {
		cfg.Destinations = map[string]usage.DestinationCaps{}
	}
	if cfg.ResetDay == 0 {
		cfg.ResetDay = 1
	}
	return &UsageMeter{DB: db, cfg: cfg, counts: map[counterKey]*usageCounter{}, dirty: map[counterKey]*usageCounter{},
		stations: map[int64]stationCaps{}, stored: map[string]int64{}, reserved: map[string]int64{}, blocks: map[string]bool{}}
}

func (m *UsageMeter) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// Config returns the caps in force.
func (m *UsageMeter) Config() usage.Config {
	if m == nil {
		return usage.Defaults()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// SetConfig changes the caps without a restart; a raised cap lets held
// work continue at the next check.
func (m *UsageMeter) SetConfig(cfg usage.Config) {
	if m == nil {
		return
	}
	if cfg.Destinations == nil {
		cfg.Destinations = map[string]usage.DestinationCaps{}
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
}

// counter returns the cached counter of k, loading it on first use. m.mu
// is held.
func (m *UsageMeter) counter(k counterKey) *usageCounter {
	if c := m.counts[k]; c != nil {
		return c
	}
	c := &usageCounter{}
	if m.DB != nil {
		_ = m.DB.QueryRow(`SELECT bytes_in,bytes_out,ops_a,ops_b FROM go_usage_counters WHERE scope=? AND key=? AND month=?`,
			k.scope, k.key, k.month).Scan(&c.In, &c.Out, &c.A, &c.B)
	}
	if d := m.dirty[k]; d != nil {
		c.add(*d)
	}
	m.counts[k] = c
	return c
}

// addLocked adds d to k and remembers it for the next flush. m.mu is held.
func (m *UsageMeter) addLocked(k counterKey, d usageCounter) {
	m.counter(k).add(d)
	if m.dirty[k] == nil {
		m.dirty[k] = &usageCounter{}
	}
	m.dirty[k].add(d)
}

func (m *UsageMeter) dataPeriod(now time.Time) string { return usage.PeriodKey(now, m.cfg.ResetDay) }

// AddIn counts bytes received from source.
func (m *UsageMeter) AddIn(source string, n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	period := m.dataPeriod(m.now())
	m.addLocked(counterKey{"in", source, period}, usageCounter{In: n})
	m.addLocked(counterKey{"data", "total", period}, usageCounter{In: n})
}

// AddOut counts bytes sent to sink.
func (m *UsageMeter) AddOut(sink string, n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	period := m.dataPeriod(m.now())
	m.addLocked(counterKey{"out", sink, period}, usageCounter{Out: n})
	m.addLocked(counterKey{"data", "total", period}, usageCounter{Out: n})
}

// addStationIn counts a station's stream bytes, also as "streams".
func (m *UsageMeter) addStationIn(id, n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	period := m.dataPeriod(m.now())
	m.addLocked(counterKey{"station", strconv.FormatInt(id, 10), period}, usageCounter{In: n})
	m.mu.Unlock()
	m.AddIn(usageInStreams, n)
}

// SampleInbound counts what the recorders received since the last sample.
func (m *UsageMeter) SampleInbound(totals map[int64]int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	last := m.lastInbound
	m.lastInbound = totals
	m.mu.Unlock()
	if last == nil {
		// The first sample counts everything since the manager started.
		last = map[int64]int64{}
	}
	for id, n := range totals {
		delta := n - last[id]
		if n < last[id] {
			delta = n
		}
		m.addStationIn(id, delta)
	}
}

// Get returns the counter of scope and key in the current period.
func (m *UsageMeter) Get(scope, key string) usageCounter {
	if m == nil {
		return usageCounter{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return *m.counter(m.keyFor(scope, key, m.now()))
}

// keyFor picks the period of scope at now. m.mu is held.
func (m *UsageMeter) keyFor(scope, key string, now time.Time) counterKey {
	if scope == "destination" {
		return counterKey{scope, key, usage.MonthKey(now)}
	}
	return counterKey{scope, key, m.dataPeriod(now)}
}

// Flush writes the counted deltas; it is called every minute and at exit.
func (m *UsageMeter) Flush(ctx context.Context) error {
	if m == nil || m.DB == nil {
		return nil
	}
	m.mu.Lock()
	dirty := m.dirty
	m.dirty = map[counterKey]*usageCounter{}
	// Rows of past periods are not needed in memory any more.
	now := m.now()
	for k := range m.counts {
		if k != m.keyFor(k.scope, k.key, now) {
			delete(m.counts, k)
		}
	}
	m.mu.Unlock()
	if len(dirty) == 0 {
		return nil
	}
	stamp := now.Format(time.RFC3339Nano)
	tx, err := m.DB.BeginTx(ctx, nil)
	if err == nil {
		for k, d := range dirty {
			if _, err = tx.ExecContext(ctx, `INSERT INTO go_usage_counters(scope,key,month,bytes_in,bytes_out,ops_a,ops_b,updated_at)
				VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(scope,key,month) DO UPDATE SET bytes_in=bytes_in+excluded.bytes_in,
				bytes_out=bytes_out+excluded.bytes_out,ops_a=ops_a+excluded.ops_a,ops_b=ops_b+excluded.ops_b,updated_at=excluded.updated_at`,
				k.scope, k.key, k.month, d.In, d.Out, d.A, d.B, stamp); err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			tx.Rollback()
		}
	}
	if err != nil {
		// Keep the deltas for the next flush.
		m.mu.Lock()
		for k, d := range dirty {
			if m.dirty[k] == nil {
				m.dirty[k] = &usageCounter{}
			}
			m.dirty[k].add(*d)
		}
		m.mu.Unlock()
		return fmt.Errorf("save usage counters: %w", err)
	}
	return nil
}

// held notes a refused operation.
func (m *UsageMeter) held() {
	if m.OnHeld != nil {
		m.OnHeld()
	}
}

// outboundFullLocked reports whether the outbound cap is used up, or would
// be by n more bytes. m.mu is held.
func (m *UsageMeter) outboundFullLocked(n int64, now time.Time) bool {
	if m.cfg.DataCapOut <= 0 {
		return false
	}
	used := m.counter(counterKey{"data", "total", m.dataPeriod(now)}).Out
	return used >= m.cfg.DataCapOut || n > 0 && used+n > m.cfg.DataCapOut
}

// OutboundBlocked reports whether the outbound data cap is reached, or
// would be by n more bytes.
func (m *UsageMeter) OutboundBlocked(n int64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.outboundFullLocked(n, m.now())
}

// destinationReason says which cap of dest one more operation would pass:
// "" when none. extraA and extraB are further operations planned with it;
// upload is the bytes it sends. m.mu is held.
func (m *UsageMeter) destinationReason(dest, class string, upload, storing, extraA, extraB int64, now time.Time) string {
	caps := m.cfg.Destinations[dest]
	c := m.counter(counterKey{"destination", dest, usage.MonthKey(now)})
	a, b := extraA, extraB
	switch class {
	case destination.ClassA:
		a++
	case destination.ClassB:
		b++
	}
	switch {
	case caps.MaxClassA > 0 && a > 0 && c.A+a > caps.MaxClassA:
		return "class_a"
	case caps.MaxClassB > 0 && b > 0 && c.B+b > caps.MaxClassB:
		return "class_b"
	case upload > 0 && caps.MaxUploadBytes > 0 && c.Out+upload > caps.MaxUploadBytes:
		return "upload_bytes"
	case upload > 0 && caps.MaxStoredBytes > 0 && m.stored[dest]+m.reserved[dest]+storing > caps.MaxStoredBytes:
		return "stored_bytes"
	case upload > 0 && m.outboundFullLocked(upload, now):
		return "data_out"
	}
	return ""
}

// Allow implements destination.Meter: it is asked before every request a
// store sends. The stored bytes of an upload were checked when it was
// planned (PlanUpload); here an upload is refused only when the stored
// bytes already exceed the cap.
func (m *UsageMeter) Allow(dest, class string, upload int64) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	reason := m.destinationReason(dest, class, upload, 0, 0, 0, m.now())
	m.mu.Unlock()
	if reason == "" {
		return nil
	}
	m.held()
	return fmt.Errorf("%w: %s %s", destination.ErrCapReached, dest, reason)
}

// Record implements destination.Meter.
func (m *UsageMeter) Record(dest, class string, upload, download int64) {
	if m == nil {
		return
	}
	d := usageCounter{Out: upload, In: download}
	switch class {
	case destination.ClassA:
		d.A = 1
	case destination.ClassB:
		d.B = 1
	}
	m.mu.Lock()
	m.addLocked(counterKey{"destination", dest, usage.MonthKey(m.now())}, d)
	m.mu.Unlock()
	m.AddOut(usageOutUploads, upload)
	m.AddIn(usageInDestinations, download)
}

// s3Operations estimates the class A and B operations of uploading size
// bytes and checking the copy: one PUT, or the multipart calls (create,
// 64 MiB parts, complete) above 128 MiB, and one HEAD or GET.
func s3Operations(dest string, size int64) (int64, int64) {
	if dest != destination.NameS3 {
		return 0, 0
	}
	if size <= 128<<20 {
		return 1, 1
	}
	return (size+64<<20-1)/(64<<20) + 2, 1
}

// PlanUpload checks, before an upload starts, that the whole upload and its
// check fit every cap of dest. It reserves the bytes until release is
// called; reason is "" when the upload may start. release(true) counts the
// bytes as stored until the next check reads them from the records.
func (m *UsageMeter) PlanUpload(dest string, size int64) (release func(stored bool), reason string) {
	if m == nil {
		return func(bool) {}, ""
	}
	a, b := s3Operations(dest, size)
	m.mu.Lock()
	defer m.mu.Unlock()
	if reason := m.destinationReason(dest, destination.ClassFree, size, size, a, b, m.now()); reason != "" {
		m.held()
		return func(bool) {}, reason
	}
	m.reserved[dest] += size
	var once sync.Once
	return func(stored bool) {
		once.Do(func() {
			m.mu.Lock()
			m.reserved[dest] -= size
			if stored {
				m.stored[dest] += size
			}
			m.mu.Unlock()
		})
	}, ""
}

// HoldUntil is when held work of dest is next checked: in five minutes, or
// at the reset if that comes first.
func (m *UsageMeter) HoldUntil(dest string) time.Time {
	now := time.Now().UTC()
	if m != nil {
		now = m.now()
	}
	next := now.Add(5 * time.Minute)
	reset := usage.NextMonth(now)
	if dest == "" && m != nil {
		reset = usage.NextReset(now, m.Config().ResetDay)
	}
	if reset.Before(next) {
		return reset
	}
	return next
}

// DestinationBlocked reports whether dest cannot take another upload of
// one byte (the dashboard's cap_reached).
func (m *UsageMeter) DestinationBlocked(dest string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.destinationReason(dest, destination.ClassA, 1, 1, 0, 1, m.now()) != ""
}

// setStored replaces the stored bytes of each destination.
func (m *UsageMeter) setStored(stored map[string]int64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stored = stored
	m.mu.Unlock()
}

// setBlocks replaces the refusing scopes.
func (m *UsageMeter) setBlocks(blocks map[string]bool) {
	m.mu.Lock()
	m.blocks = blocks
	m.mu.Unlock()
}

// block refuses new work in scope at once, before setBlocks replaces the
// scopes at the end of the check.
func (m *UsageMeter) block(scope string) {
	m.mu.Lock()
	m.blocks[scope] = true
	m.mu.Unlock()
}

// Blocked reports whether scope ("storage" or "in") refuses new work for
// station (0: any station).
func (m *UsageMeter) Blocked(scope string, station int64) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.blocks[scope+":0"] || station > 0 && m.blocks[scope+":"+strconv.FormatInt(station, 10)]
}

// StartGate refuses new recordings while a storage cap with the stop
// action or an inbound data cap is reached.
func (m *UsageMeter) StartGate(station int64) error {
	switch {
	case m.Blocked("storage", station):
		return fmt.Errorf("%w: storage", recorder.ErrCapReached)
	case m.Blocked("in", station):
		return fmt.Errorf("%w: incoming data", recorder.ErrCapReached)
	}
	return nil
}

// storageBlocked reports, inside a transaction, whether a storage cap
// refuses new clips of station (queueExportJob).
func storageBlocked(ctx context.Context, q rowQuerier, station int64) (bool, error) {
	if exists, err := tableExists(ctx, q, "go_usage_blocks"); err != nil || !exists {
		return false, err
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_usage_blocks WHERE scope IN ('storage:0',?)`,
		"storage:"+strconv.FormatInt(station, 10)).Scan(&n)
	return n > 0, err
}

// usageSchema holds the usage-caps tables: the counters, the last alert per
// meter and period, the scopes whose storage cap refuses new clips, and the
// daily reconciliation of stored bytes.
const usageSchema = `
CREATE TABLE IF NOT EXISTS go_usage_counters (
  scope TEXT NOT NULL, key TEXT NOT NULL, month TEXT NOT NULL,
  bytes_in INTEGER NOT NULL DEFAULT 0, bytes_out INTEGER NOT NULL DEFAULT 0,
  ops_a INTEGER NOT NULL DEFAULT 0, ops_b INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL,
  PRIMARY KEY(scope,key,month)
);
CREATE TABLE IF NOT EXISTS go_usage_alerts (
  meter TEXT PRIMARY KEY, period TEXT NOT NULL DEFAULT '', level INTEGER NOT NULL, at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_usage_blocks (scope TEXT PRIMARY KEY, since TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS go_usage_reconcile (
  destination TEXT PRIMARY KEY, listed_bytes INTEGER NOT NULL, objects INTEGER NOT NULL,
  foreign_bytes INTEGER NOT NULL, at TEXT NOT NULL
);
`

// InboundCounter returns a function that counts bytes received from source
// ("finder", "epg" or "observer"), for the web fetchers.
func (m *UsageMeter) InboundCounter(source string) func(int64) {
	return func(n int64) { m.AddIn(source, n) }
}

// OutboundCounter returns a function that counts bytes sent to sink
// ("telegram"), for the Telegram client.
func (m *UsageMeter) OutboundCounter(sink string) func(int64) {
	return func(n int64) { m.AddOut(sink, n) }
}

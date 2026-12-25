package trackstats

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Querier is the database access the engine needs: *sql.DB or *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Schema creates the day cache. The server appends it to its schema.
const Schema = `
CREATE TABLE IF NOT EXISTS go_track_stats_daily (
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  day TEXT NOT NULL, track_key TEXT NOT NULL, artist_key TEXT NOT NULL DEFAULT '',
  artist TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  plays INTEGER NOT NULL, first_at REAL NOT NULL, last_at REAL NOT NULL, min_gap REAL NOT NULL DEFAULT 0,
  PRIMARY KEY(station_id,day,track_key)
);
CREATE TABLE IF NOT EXISTS go_track_stats_days (
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  day TEXT NOT NULL, fingerprint TEXT NOT NULL, plays INTEGER NOT NULL, quarters TEXT NOT NULL,
  built_at TEXT NOT NULL, PRIMARY KEY(station_id,day)
);
`

const (
	daySeconds = 86400
	quarter    = 900
	// MaxDays bounds one query (about ten years).
	MaxDays = 3700
	// context is how many changes before and after a window are read, so
	// repeats and flapping across the window edge are judged correctly.
	contextChanges = 20
)

// ErrRange is returned for an empty, reversed or too long period.
var ErrRange = errors.New("invalid period")

// ErrTooSlow is returned when Deadline passes before every day not in the
// cache is computed.
var ErrTooSlow = errors.New("the statistics take too long to compute")

// Engine computes the statistics of one station.
type Engine struct {
	DB      Querier
	Station int64
	// Options must have been prepared.
	Options Options
	// Location is the station's time zone for the hour-of-day chart.
	Location *time.Location
	Now      time.Time
	// ReadOnly computes without writing the day cache: cached days that
	// still match are read, the others are computed in memory. Telegram
	// commands use it, so they never take the database write lock inside
	// the dispatcher's transaction.
	ReadOnly bool
	// Deadline, when set, stops the computation with ErrTooSlow before
	// another day missing from the cache is computed after it has passed
	// (wall-clock time, not Now).
	Deadline time.Time
	memo     *daysMemo
}

// TrackStat is one track over the period.
type TrackStat struct {
	Key       string  `json:"key"`
	ArtistKey string  `json:"-"`
	Artist    string  `json:"artist"`
	Title     string  `json:"title"`
	Plays     int     `json:"plays"`
	First     float64 `json:"first_epoch"`
	Last      float64 `json:"last_epoch"`
	// AverageGap and MinimumGap are the time between the starts of
	// consecutive plays (rotation), in seconds; 0 with fewer than two plays.
	AverageGap float64 `json:"average_gap_sec"`
	MinimumGap float64 `json:"minimum_gap_sec"`
}

// ArtistStat is one artist over the period.
type ArtistStat struct {
	Key    string `json:"key"`
	Artist string `json:"artist"`
	Plays  int    `json:"plays"`
	Tracks int    `json:"tracks"`
}

// DayCount is the number of plays that started on a UTC day.
type DayCount struct {
	Day   string `json:"day"`
	Plays int    `json:"plays"`
}

// Result is the statistics of a period.
type Result struct {
	From         time.Time    `json:"from"`
	To           time.Time    `json:"to"`
	Plays        int          `json:"plays"`
	UniqueTracks int          `json:"unique_tracks"`
	Top10Share   float64      `json:"top10_share"`
	Tracks       []TrackStat  `json:"tracks"`
	Artists      []ArtistStat `json:"artists"`
	Days         []DayCount   `json:"days"`
	// Hours are plays by hour of day in the station's time zone.
	Hours [24]int `json:"hours"`
}

// dayAgg is the aggregate of the plays that started in [from, to) of one
// UTC day. The tracks of a cached day stay in go_track_stats_daily (tracks
// is nil) and are streamed when needed, so a long period never holds every
// day's tracks in memory.
type dayAgg struct {
	day      int64
	from, to float64
	tracks   map[string]*TrackStat
	cached   bool
	quarters [96]int
	total    int
}

// daysMemo keeps the days of the last Compute, so a PlaysOf right after it
// on the same engine and period does not read and build them again.
type daysMemo struct {
	from, to time.Time
	aggs     []*dayAgg
}

func dayName(day int64) string {
	return time.Unix(day*daySeconds, 0).UTC().Format("2006-01-02")
}

func epoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

func (e *Engine) loadChanges(ctx context.Context, from, to float64) ([]Change, error) {
	var out []Change
	scan := func(query string, args ...any) error {
		rows, err := e.DB.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c Change
			if err := rows.Scan(&c.ID, &c.At, &c.Raw, &c.Artist, &c.Title, &c.NoTitle, &c.Ignored, &c.Duration); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	}
	const columns = `SELECT id,timestamp_epoch,raw_text,COALESCE(artist,''),COALESCE(title,''),no_title,ignored,COALESCE(duration_sec,0) FROM metadata_logs`
	if err := scan(`SELECT * FROM (`+columns+` WHERE station_id=? AND timestamp_epoch<? ORDER BY timestamp_epoch DESC,id DESC LIMIT ?)
		ORDER BY timestamp_epoch,id`, e.Station, from, contextChanges); err != nil {
		return nil, err
	}
	if err := scan(columns+` WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<? ORDER BY timestamp_epoch,id`, e.Station, from, to); err != nil {
		return nil, err
	}
	if err := scan(columns+` WHERE station_id=? AND timestamp_epoch>=? ORDER BY timestamp_epoch,id LIMIT ?`, e.Station, to, contextChanges); err != nil {
		return nil, err
	}
	return out, nil
}

// window returns the plays that started in [from, to).
func (e *Engine) window(ctx context.Context, from, to float64) ([]Play, error) {
	changes, err := e.loadChanges(ctx, from, to)
	if err != nil {
		return nil, err
	}
	if err := e.endAtCoverage(ctx, changes, to); err != nil {
		return nil, err
	}
	var plays []Play
	for _, p := range e.Options.BuildPlays(changes, math.Max(epoch(e.Now), from)) {
		if p.Start >= from && p.Start < to {
			plays = append(plays, p)
		}
	}
	return plays, nil
}

// endAtCoverage gives changes without a stored duration one that ends with
// the verified title connection: the duration is stored only when the next
// title came on the same connection, so a title before a gap has none.
// Changes without coverage (from before it was recorded) keep lasting until
// the next change.
func (e *Engine) endAtCoverage(ctx context.Context, changes []Change, to float64) error {
	// The last change of a full context is followed by others that were not
	// loaded; it is only context, so its end does not matter.
	last, after := len(changes)-1, 0
	for i := last; i >= 0 && changes[i].At >= to; i-- {
		after++
	}
	if after >= contextChanges {
		last--
	}
	open := func(c Change) bool { return c.Duration == 0 && !c.NoTitle }
	first := 0
	for first <= last && !open(changes[first]) {
		first++
	}
	if first > last {
		return nil
	}
	upper := epoch(e.Now)
	if last+1 < len(changes) {
		upper = changes[last+1].At
	}
	rows, err := e.DB.QueryContext(ctx, `SELECT start_epoch,end_epoch,COALESCE(carried_id,0) FROM go_metadata_coverage
		WHERE station_id=? AND end_epoch>=? AND start_epoch<=? ORDER BY start_epoch,id`, e.Station, changes[first].At, upper)
	if err != nil {
		return err
	}
	type span struct{ start, end float64 }
	var spans []span
	carried := map[int64]float64{} // the end of the last connection that found the title still playing
	for rows.Next() {
		var s span
		var id int64
		if err := rows.Scan(&s.start, &s.end, &id); err != nil {
			rows.Close()
			return err
		}
		spans = append(spans, s)
		carried[id] = math.Max(carried[id], s.end)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	reach := 0.0 // the latest end of the connections that started so far
	for i := first; i <= last; i++ {
		c := &changes[i]
		for len(spans) > 0 && spans[0].start <= c.At {
			reach, spans = math.Max(reach, spans[0].end), spans[1:]
		}
		end := math.Max(reach, carried[c.ID])
		// A normal reconnect takes up to a second; the title goes on.
		if !open(*c) || end < c.At || i+1 < len(changes) && changes[i+1].At <= end+1 {
			continue
		}
		c.Duration = math.Max(end-c.At, 0.001) // 0 means unknown
	}
	return nil
}

func aggregate(day int64, from, to float64, plays []Play) *dayAgg {
	agg := &dayAgg{day: day, from: from, to: to, tracks: map[string]*TrackStat{}}
	start := float64(day * daySeconds)
	for _, p := range plays {
		agg.total++
		q := int((p.Start - start) / quarter)
		if q >= 0 && q < len(agg.quarters) {
			agg.quarters[q]++
		}
		t := agg.tracks[p.Key]
		if t == nil {
			agg.tracks[p.Key] = &TrackStat{Key: p.Key, ArtistKey: p.ArtistKey, Artist: p.Artist, Title: p.Title, Plays: 1, First: p.Start, Last: p.Start}
			continue
		}
		if gap := p.Start - t.Last; t.MinimumGap == 0 || gap < t.MinimumGap {
			t.MinimumGap = gap
		}
		t.Plays++
		t.Last = p.Start
		t.Artist, t.Title = p.Artist, p.Title
	}
	return agg
}

func (e *Engine) ids(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := e.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// fingerprints describes, for each UTC day of [first, last] with changes,
// exactly the changes its plays are built from: the day's own changes and
// the contextChanges changes before and after it, as window reads them. A
// cached day is rebuilt when this no longer matches, so a late change in
// the day or near either edge of it is seen, and so is a change of the
// options. It also returns the number of changes of each day.
func (e *Engine) fingerprints(ctx context.Context, first, last int64) (map[int64]string, map[int64]int, error) {
	before, err := e.ids(ctx, `SELECT id FROM (SELECT id,timestamp_epoch FROM metadata_logs WHERE station_id=? AND timestamp_epoch<?
		ORDER BY timestamp_epoch DESC,id DESC LIMIT ?) ORDER BY timestamp_epoch,id`, e.Station, float64(first*daySeconds), contextChanges)
	if err != nil {
		return nil, nil, err
	}
	type print struct {
		day         int64
		count, need int
		h           hash.Hash64
	}
	write := func(h hash.Hash64, id int64) {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(id))
		_, _ = h.Write(b[:])
	}
	options := e.Options.hash()
	out, counts := map[int64]string{}, map[int64]int{}
	finish := func(p *print) {
		out[p.day] = fmt.Sprintf("%s|%d|%016x", options, p.count, p.h.Sum64())
		counts[p.day] = p.count
	}
	// recent are the last contextChanges ids, the context before a day.
	recent := before
	var current *print
	var pending []*print // days still reading the context after them
	feed := func(id int64) {
		kept := pending[:0]
		for _, p := range pending {
			write(p.h, id)
			if p.need--; p.need == 0 {
				finish(p)
			} else {
				kept = append(kept, p)
			}
		}
		pending = kept
	}
	closeDay := func() {
		if current != nil {
			_, _ = current.h.Write([]byte("a"))
			current.need = contextChanges
			pending = append(pending, current)
		}
	}
	rows, err := e.DB.QueryContext(ctx, `SELECT id,timestamp_epoch FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?
		ORDER BY timestamp_epoch,id`, e.Station, float64(first*daySeconds), float64((last+1)*daySeconds))
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var id int64
		var at float64
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if day := int64(math.Floor(at / daySeconds)); current == nil || day != current.day {
			closeDay()
			current = &print{day: day, h: fnv.New64a()}
			_, _ = current.h.Write([]byte("b"))
			for _, id := range recent {
				write(current.h, id)
			}
			_, _ = current.h.Write([]byte("d"))
		}
		feed(id)
		write(current.h, id)
		current.count++
		if recent = append(recent, id); len(recent) > contextChanges {
			recent = recent[len(recent)-contextChanges:]
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	closeDay()
	if len(pending) > 0 {
		after, err := e.ids(ctx, `SELECT id FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? ORDER BY timestamp_epoch,id LIMIT ?`,
			e.Station, float64((last+1)*daySeconds), contextChanges)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range after {
			feed(id)
		}
		for _, p := range pending {
			finish(p)
		}
	}
	return out, counts, nil
}

type cachedDay struct {
	fingerprint string
	plays       int
	quarters    string
}

func (e *Engine) loadMeta(ctx context.Context, first, last int64) (map[int64]cachedDay, error) {
	rows, err := e.DB.QueryContext(ctx, `SELECT day,fingerprint,plays,quarters FROM go_track_stats_days WHERE station_id=? AND day>=? AND day<=?`,
		e.Station, dayName(first), dayName(last))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]cachedDay{}
	for rows.Next() {
		var name string
		var c cachedDay
		if err := rows.Scan(&name, &c.fingerprint, &c.plays, &c.quarters); err != nil {
			return nil, err
		}
		day, err := time.Parse("2006-01-02", name)
		if err != nil {
			continue
		}
		out[day.Unix()/daySeconds] = c
	}
	return out, rows.Err()
}

type beginner interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// store replaces the cache of one day; agg nil removes it. With a
// database (not a transaction) each day is its own short transaction.
func (e *Engine) store(ctx context.Context, day int64, fingerprint string, agg *dayAgg) error {
	q := e.DB
	var tx *sql.Tx
	if b, ok := e.DB.(beginner); ok {
		var err error
		if tx, err = b.BeginTx(ctx, nil); err != nil {
			return err
		}
		defer tx.Rollback()
		q = tx
	}
	name := dayName(day)
	if _, err := q.ExecContext(ctx, `DELETE FROM go_track_stats_daily WHERE station_id=? AND day=?`, e.Station, name); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `DELETE FROM go_track_stats_days WHERE station_id=? AND day=?`, e.Station, name); err != nil {
		return err
	}
	if agg != nil {
		for _, t := range agg.tracks {
			if _, err := q.ExecContext(ctx, `INSERT INTO go_track_stats_daily(station_id,day,track_key,artist_key,artist,title,plays,first_at,last_at,min_gap)
				VALUES(?,?,?,?,?,?,?,?,?,?)`, e.Station, name, t.Key, t.ArtistKey, t.Artist, t.Title, t.Plays, t.First, t.Last, t.MinimumGap); err != nil {
				return err
			}
		}
		quarters := make([]string, len(agg.quarters))
		for i, n := range agg.quarters {
			quarters[i] = strconv.Itoa(n)
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO go_track_stats_days(station_id,day,fingerprint,plays,quarters,built_at) VALUES(?,?,?,?,?,?)`,
			e.Station, name, fingerprint, agg.total, strings.Join(quarters, ","), e.Now.UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if tx != nil {
		return tx.Commit()
	}
	return nil
}

func cachedAgg(day int64, meta cachedDay) *dayAgg {
	agg := &dayAgg{day: day, from: float64(day * daySeconds), to: float64((day + 1) * daySeconds), cached: true, total: meta.plays}
	for i, field := range strings.Split(meta.quarters, ",") {
		if n, err := strconv.Atoi(field); err == nil && i < len(agg.quarters) {
			agg.quarters[i] = n
		}
	}
	return agg
}

// days returns the aggregates of every UTC day of [from, to) with plays,
// in order. Finished whole days come from the cache, which is rebuilt when
// its fingerprint no longer matches; partial days are computed on demand
// and never cached. A read-only engine writes nothing and computes stale
// days in memory. With reuse, the days of the last Compute of the same
// period are returned as they were.
func (e *Engine) days(ctx context.Context, from, to time.Time, reuse bool) ([]*dayAgg, error) {
	if !to.After(from) || e.Station <= 0 || e.DB == nil {
		return nil, ErrRange
	}
	if m := e.memo; reuse && m != nil && m.from.Equal(from) && m.to.Equal(to) {
		return m.aggs, nil
	}
	fromE, toE := epoch(from), epoch(to)
	first := int64(math.Floor(fromE / daySeconds))
	last := int64(math.Ceil(toE/daySeconds)) - 1
	if last < first || last-first >= MaxDays {
		return nil, ErrRange
	}
	if !e.ReadOnly {
		if _, err := e.DB.ExecContext(ctx, `DELETE FROM go_track_stats_days WHERE station_id=? AND day<COALESCE(
		(SELECT strftime('%Y-%m-%d',min(timestamp_epoch),'unixepoch') FROM metadata_logs WHERE station_id=?),'9999')`, e.Station, e.Station); err != nil {
			return nil, err
		}
		if _, err := e.DB.ExecContext(ctx, `DELETE FROM go_track_stats_daily WHERE station_id=? AND day NOT IN
		(SELECT day FROM go_track_stats_days WHERE station_id=?)`, e.Station, e.Station); err != nil {
			return nil, err
		}
	}
	fingerprints, counts, err := e.fingerprints(ctx, first, last)
	if err != nil {
		return nil, err
	}
	meta, err := e.loadMeta(ctx, first, last)
	if err != nil {
		return nil, err
	}
	now := epoch(e.Now)
	var out []*dayAgg
	for day := first; day <= last; day++ {
		start, end := float64(day*daySeconds), float64((day+1)*daySeconds)
		a, b := math.Max(fromE, start), math.Min(toE, end)
		if counts[day] == 0 {
			if _, ok := meta[day]; ok && !e.ReadOnly {
				if err := e.store(ctx, day, "", nil); err != nil {
					return nil, err
				}
			}
			continue
		}
		whole := a == start && b == end && end+e.Options.MinLength.Seconds() <= now
		var agg *dayAgg
		if cached, ok := meta[day]; whole && ok && cached.fingerprint == fingerprints[day] {
			agg = cachedAgg(day, cached)
		} else {
			if !e.Deadline.IsZero() && time.Now().After(e.Deadline) {
				return nil, ErrTooSlow
			}
			plays, err := e.window(ctx, a, b)
			if err != nil {
				return nil, err
			}
			agg = aggregate(day, a, b, plays)
			if whole && !e.ReadOnly {
				if err := e.store(ctx, day, fingerprints[day], agg); err != nil {
					return nil, err
				}
				agg.tracks, agg.cached = nil, true
			}
		}
		if agg.total > 0 {
			out = append(out, agg)
		}
	}
	e.memo = &daysMemo{from: from, to: to, aggs: out}
	return out, nil
}

// cachedTracks streams the cached tracks of a station's days, ordered by
// day and key.
type cachedTracks struct {
	rows  *sql.Rows
	day   string
	track TrackStat
	ok    bool
	err   error
}

func (c *cachedTracks) advance() {
	if c.ok = c.rows.Next(); c.ok {
		if c.err = c.rows.Scan(&c.day, &c.track.Key, &c.track.ArtistKey, &c.track.Artist, &c.track.Title, &c.track.Plays,
			&c.track.First, &c.track.Last, &c.track.MinimumGap); c.err != nil {
			c.ok = false
		}
		return
	}
	c.err = c.rows.Err()
}

// Compute returns the statistics of [from, to).
func (e *Engine) Compute(ctx context.Context, from, to time.Time) (Result, error) {
	aggs, err := e.days(ctx, from, to, false)
	if err != nil {
		return Result{}, err
	}
	loc := e.Location
	if loc == nil {
		loc = time.UTC
	}
	var cursor *cachedTracks
	for _, agg := range aggs {
		if agg.cached && cursor == nil {
			rows, err := e.DB.QueryContext(ctx, `SELECT day,track_key,artist_key,artist,title,plays,first_at,last_at,min_gap FROM go_track_stats_daily
				WHERE station_id=? AND day>=? AND day<=? ORDER BY day,track_key`, e.Station, dayName(agg.day), dayName(aggs[len(aggs)-1].day))
			if err != nil {
				return Result{}, err
			}
			defer rows.Close()
			cursor = &cachedTracks{rows: rows}
			cursor.advance()
		}
	}
	result := Result{From: from.UTC(), To: to.UTC(), Tracks: []TrackStat{}, Artists: []ArtistStat{}, Days: []DayCount{}}
	tracks := map[string]*TrackStat{}
	merge := func(day *TrackStat) {
		t := tracks[day.Key]
		if t == nil {
			copied := *day
			tracks[day.Key] = &copied
			return
		}
		gap := day.First - t.Last
		for _, g := range []float64{gap, day.MinimumGap} {
			if g > 0 && (t.MinimumGap == 0 || g < t.MinimumGap) {
				t.MinimumGap = g
			}
		}
		t.Plays += day.Plays
		t.Last = day.Last
		t.Artist, t.Title, t.ArtistKey = day.Artist, day.Title, day.ArtistKey
	}
	for _, agg := range aggs {
		result.Plays += agg.total
		result.Days = append(result.Days, DayCount{Day: dayName(agg.day), Plays: agg.total})
		start := agg.day * daySeconds
		for q, n := range agg.quarters {
			if n > 0 {
				result.Hours[time.Unix(start+int64(q)*quarter+quarter/2, 0).In(loc).Hour()] += n
			}
		}
		if agg.cached {
			name := dayName(agg.day)
			for cursor.ok && cursor.day < name {
				cursor.advance()
			}
			for cursor.ok && cursor.day == name {
				merge(&cursor.track)
				cursor.advance()
			}
			if cursor.err != nil {
				return Result{}, cursor.err
			}
			continue
		}
		keys := make([]string, 0, len(agg.tracks))
		for key := range agg.tracks {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			merge(agg.tracks[key])
		}
	}
	artists := map[string]*ArtistStat{}
	for _, t := range tracks {
		if t.Plays > 1 {
			t.AverageGap = (t.Last - t.First) / float64(t.Plays-1)
		}
		result.Tracks = append(result.Tracks, *t)
		if t.ArtistKey == "" {
			continue
		}
		a := artists[t.ArtistKey]
		if a == nil {
			a = &ArtistStat{Key: t.ArtistKey, Artist: t.Artist}
			artists[t.ArtistKey] = a
		}
		a.Plays += t.Plays
		a.Tracks++
	}
	sort.Slice(result.Tracks, func(i, j int) bool {
		a, b := result.Tracks[i], result.Tracks[j]
		if a.Plays != b.Plays {
			return a.Plays > b.Plays
		}
		if a.Last != b.Last {
			return a.Last > b.Last
		}
		return a.Key < b.Key
	})
	for _, a := range artists {
		result.Artists = append(result.Artists, *a)
	}
	sort.Slice(result.Artists, func(i, j int) bool {
		a, b := result.Artists[i], result.Artists[j]
		if a.Plays != b.Plays {
			return a.Plays > b.Plays
		}
		return a.Key < b.Key
	})
	result.UniqueTracks = len(result.Tracks)
	if result.Plays > 0 {
		top := 0
		for i, t := range result.Tracks {
			if i == 10 {
				break
			}
			top += t.Plays
		}
		result.Top10Share = float64(top) / float64(result.Plays)
	}
	return result, nil
}

// PlaysOf returns the plays of the track with key in [from, to), newest
// first, at most limit. Right after a Compute of the same period on the
// same engine it reuses that computation's days.
func (e *Engine) PlaysOf(ctx context.Context, from, to time.Time, key string, limit int) ([]Play, error) {
	aggs, err := e.days(ctx, from, to, true)
	if err != nil {
		return nil, err
	}
	var out []Play
	for i := len(aggs) - 1; i >= 0 && len(out) < limit; i-- {
		agg := aggs[i]
		if agg.cached {
			var one int
			err := e.DB.QueryRowContext(ctx, `SELECT 1 FROM go_track_stats_daily WHERE station_id=? AND day=? AND track_key=?`,
				e.Station, dayName(agg.day), key).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
		} else if agg.tracks[key] == nil {
			continue
		}
		plays, err := e.window(ctx, agg.from, agg.to)
		if err != nil {
			return nil, err
		}
		for j := len(plays) - 1; j >= 0 && len(out) < limit; j-- {
			if plays[j].Key == key {
				out = append(out, plays[j])
			}
		}
	}
	return out, nil
}

// Find returns the key of the track that best matches a search text: the
// same normalised track, else the same title, else the most played track
// containing the text. ok is false when nothing matches.
func (r Result) Find(o Options, text string) (string, bool) {
	want := o.KeyFor(text)
	if want == "" {
		return "", false
	}
	for _, t := range r.Tracks {
		if t.Key == want {
			return t.Key, true
		}
	}
	for _, t := range r.Tracks {
		if _, title, ok := strings.Cut(t.Key, " - "); (ok && title == want) || (!ok && t.Key == want) {
			return t.Key, true
		}
	}
	plain := Normalize(text)
	for _, t := range r.Tracks {
		if strings.Contains(t.Key, plain) {
			return t.Key, true
		}
	}
	return "", false
}

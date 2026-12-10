package trackstats

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// Engine computes the statistics of one station.
type Engine struct {
	DB      Querier
	Station int64
	// Options must have been prepared.
	Options Options
	// Location is the station's time zone for the hour-of-day chart.
	Location *time.Location
	Now      time.Time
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
// UTC day.
type dayAgg struct {
	day      int64
	from, to float64
	tracks   map[string]*TrackStat
	quarters [96]int
	total    int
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
			if err := rows.Scan(&c.ID, &c.At, &c.Raw, &c.Artist, &c.Title); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	}
	const columns = `SELECT id,timestamp_epoch,raw_text,COALESCE(artist,''),COALESCE(title,'') FROM metadata_logs`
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
	var plays []Play
	for _, p := range e.Options.BuildPlays(changes, math.Max(epoch(e.Now), from)) {
		if p.Start >= from && p.Start < to {
			plays = append(plays, p)
		}
	}
	return plays, nil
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

type dayInfo struct {
	count        int64
	maxID, sumID int64
	minAt, maxAt float64
}

// fingerprints describes the stored changes of each day, so a cached day is
// rebuilt when late changes arrive or the options change. A day also
// depends on the changes just before and after it.
func (e *Engine) fingerprints(ctx context.Context, first, last int64) (map[int64]string, map[int64]dayInfo, error) {
	rows, err := e.DB.QueryContext(ctx, `SELECT CAST(timestamp_epoch/86400 AS INTEGER),count(*),max(id),total(id),min(timestamp_epoch),max(timestamp_epoch)
		FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<? GROUP BY 1 ORDER BY 1`,
		e.Station, first*daySeconds, (last+1)*daySeconds)
	if err != nil {
		return nil, nil, err
	}
	infos := map[int64]dayInfo{}
	var days []int64
	for rows.Next() {
		var day int64
		var info dayInfo
		var sum float64
		if err := rows.Scan(&day, &info.count, &info.maxID, &sum, &info.minAt, &info.maxAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		info.sumID = int64(sum)
		infos[day] = info
		days = append(days, day)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()
	var before, after sql.NullFloat64
	if err := e.DB.QueryRowContext(ctx, `SELECT max(timestamp_epoch) FROM metadata_logs WHERE station_id=? AND timestamp_epoch<?`,
		e.Station, first*daySeconds).Scan(&before); err != nil {
		return nil, nil, err
	}
	if err := e.DB.QueryRowContext(ctx, `SELECT min(timestamp_epoch) FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=?`,
		e.Station, (last+1)*daySeconds).Scan(&after); err != nil {
		return nil, nil, err
	}
	hash := e.Options.hash()
	out := make(map[int64]string, len(days))
	for i, day := range days {
		prev, next := before.Float64, after.Float64
		if i > 0 {
			prev = infos[days[i-1]].maxAt
		}
		if i+1 < len(days) {
			next = infos[days[i+1]].minAt
		}
		info := infos[day]
		out[day] = fmt.Sprintf("%s|%d|%d|%d|%.3f|%.3f", hash, info.count, info.maxID, info.sumID, prev, next)
	}
	return out, infos, nil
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

// store replaces the cache of one day; agg nil removes it.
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

func (e *Engine) loadCached(ctx context.Context, first, last int64, meta map[int64]cachedDay, want map[int64]bool) ([]*dayAgg, error) {
	if len(want) == 0 {
		return nil, nil
	}
	aggs := map[int64]*dayAgg{}
	for day := range want {
		agg := &dayAgg{day: day, from: float64(day * daySeconds), to: float64((day + 1) * daySeconds), tracks: map[string]*TrackStat{}, total: meta[day].plays}
		for i, field := range strings.Split(meta[day].quarters, ",") {
			if n, err := strconv.Atoi(field); err == nil && i < len(agg.quarters) {
				agg.quarters[i] = n
			}
		}
		aggs[day] = agg
	}
	rows, err := e.DB.QueryContext(ctx, `SELECT day,track_key,artist_key,artist,title,plays,first_at,last_at,min_gap FROM go_track_stats_daily
		WHERE station_id=? AND day>=? AND day<=?`, e.Station, dayName(first), dayName(last))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var t TrackStat
		if err := rows.Scan(&name, &t.Key, &t.ArtistKey, &t.Artist, &t.Title, &t.Plays, &t.First, &t.Last, &t.MinimumGap); err != nil {
			return nil, err
		}
		day, err := time.Parse("2006-01-02", name)
		if err != nil {
			continue
		}
		if agg := aggs[day.Unix()/daySeconds]; agg != nil {
			agg.tracks[t.Key] = &t
		}
	}
	out := make([]*dayAgg, 0, len(aggs))
	for _, agg := range aggs {
		out = append(out, agg)
	}
	return out, rows.Err()
}

// days returns the aggregates of every UTC day of [from, to) with plays,
// in order. Finished whole days come from the cache, which is rebuilt when
// its fingerprint no longer matches; partial days are computed on demand
// and never cached.
func (e *Engine) days(ctx context.Context, from, to time.Time) ([]*dayAgg, error) {
	if !to.After(from) || e.Station <= 0 || e.DB == nil {
		return nil, ErrRange
	}
	fromE, toE := epoch(from), epoch(to)
	first := int64(math.Floor(fromE / daySeconds))
	last := int64(math.Ceil(toE/daySeconds)) - 1
	if last < first || last-first >= MaxDays {
		return nil, ErrRange
	}
	if _, err := e.DB.ExecContext(ctx, `DELETE FROM go_track_stats_days WHERE station_id=? AND day<COALESCE(
		(SELECT strftime('%Y-%m-%d',min(timestamp_epoch),'unixepoch') FROM metadata_logs WHERE station_id=?),'9999')`, e.Station, e.Station); err != nil {
		return nil, err
	}
	if _, err := e.DB.ExecContext(ctx, `DELETE FROM go_track_stats_daily WHERE station_id=? AND day NOT IN
		(SELECT day FROM go_track_stats_days WHERE station_id=?)`, e.Station, e.Station); err != nil {
		return nil, err
	}
	fingerprints, infos, err := e.fingerprints(ctx, first, last)
	if err != nil {
		return nil, err
	}
	meta, err := e.loadMeta(ctx, first, last)
	if err != nil {
		return nil, err
	}
	now := epoch(e.Now)
	var out []*dayAgg
	cached := map[int64]bool{}
	for day := first; day <= last; day++ {
		start, end := float64(day*daySeconds), float64((day+1)*daySeconds)
		a, b := math.Max(fromE, start), math.Min(toE, end)
		if infos[day].count == 0 {
			if _, ok := meta[day]; ok {
				if err := e.store(ctx, day, "", nil); err != nil {
					return nil, err
				}
			}
			continue
		}
		whole := a == start && b == end && end+e.Options.MinLength.Seconds() <= now
		if whole && meta[day].fingerprint == fingerprints[day] {
			cached[day] = true
			continue
		}
		plays, err := e.window(ctx, a, b)
		if err != nil {
			return nil, err
		}
		agg := aggregate(day, a, b, plays)
		if whole {
			if err := e.store(ctx, day, fingerprints[day], agg); err != nil {
				return nil, err
			}
		}
		if agg.total > 0 {
			out = append(out, agg)
		}
	}
	fromCache, err := e.loadCached(ctx, first, last, meta, cached)
	if err != nil {
		return nil, err
	}
	for _, agg := range fromCache {
		if agg.total > 0 {
			out = append(out, agg)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].day < out[j].day })
	return out, nil
}

// Compute returns the statistics of [from, to).
func (e *Engine) Compute(ctx context.Context, from, to time.Time) (Result, error) {
	aggs, err := e.days(ctx, from, to)
	if err != nil {
		return Result{}, err
	}
	loc := e.Location
	if loc == nil {
		loc = time.UTC
	}
	result := Result{From: from.UTC(), To: to.UTC(), Tracks: []TrackStat{}, Artists: []ArtistStat{}, Days: []DayCount{}}
	tracks := map[string]*TrackStat{}
	for _, agg := range aggs {
		result.Plays += agg.total
		result.Days = append(result.Days, DayCount{Day: dayName(agg.day), Plays: agg.total})
		start := agg.day * daySeconds
		for q, n := range agg.quarters {
			if n > 0 {
				result.Hours[time.Unix(start+int64(q)*quarter+quarter/2, 0).In(loc).Hour()] += n
			}
		}
		keys := make([]string, 0, len(agg.tracks))
		for key := range agg.tracks {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			day := agg.tracks[key]
			t := tracks[key]
			if t == nil {
				copied := *day
				tracks[key] = &copied
				continue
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
// first, at most limit.
func (e *Engine) PlaysOf(ctx context.Context, from, to time.Time, key string, limit int) ([]Play, error) {
	aggs, err := e.days(ctx, from, to)
	if err != nil {
		return nil, err
	}
	var out []Play
	for i := len(aggs) - 1; i >= 0 && len(out) < limit; i-- {
		if aggs[i].tracks[key] == nil {
			continue
		}
		plays, err := e.window(ctx, aggs[i].from, aggs[i].to)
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

package recorder

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Indexing retries. A segment that fails to index is retried with
// exponential backoff (1 s, 2 s, 4 s … at most a minute) instead of every
// second, so a file that can never be indexed does not keep the recorder
// busy probing it. A file that fails because of its content (it cannot be
// probed, or its length contradicts the manifest) unindexableAfter times is
// recorded in go_unindexable_segments with the reason, shown in the
// timeline, and no longer probed, not even by recovery, unless the file
// changes. Database errors (a locked database) are only retried.
const (
	indexRetryFirst  = time.Second
	indexRetryMax    = time.Minute
	unindexableAfter = 6
)

type indexFailure struct {
	attempts int
	next     time.Time
	given    bool
}

// indexState remembers, for one run directory, which segments are indexed
// and when a failed one is due for another attempt.
type indexState struct {
	done   map[string]bool
	failed map[string]*indexFailure
	// force retries failed segments regardless of their backoff (the final
	// pass of a run), except those already given up.
	force bool
	now   func() time.Time
}

func newIndexState() *indexState {
	return &indexState{done: make(map[string]bool), failed: make(map[string]*indexFailure), now: time.Now}
}

// due reports whether name should be tried now.
func (s *indexState) due(name string) bool {
	if s == nil {
		return true
	}
	if s.done[name] {
		return false
	}
	f := s.failed[name]
	return f == nil || !f.given && (s.force || !s.now().Before(f.next))
}

// failure records a failed attempt and returns the number of attempts.
func (s *indexState) failure(name string) *indexFailure {
	if s == nil {
		return &indexFailure{attempts: 1}
	}
	f := s.failed[name]
	if f == nil {
		f = &indexFailure{}
		s.failed[name] = f
	}
	f.attempts++
	delay := indexRetryFirst << min(f.attempts-1, 10)
	f.next = s.now().Add(min(delay, indexRetryMax))
	return f
}

func (s *indexState) success(name string) {
	if s != nil {
		s.done[name] = true
		delete(s.failed, name)
	}
}

func hasTable(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	return n > 0, err
}

// knownUnindexable reports whether path was given up on and has not changed
// since. Ogg files given up on because ffprobe's warnings were read as part of
// their length are tried again: they are measured correctly now. Databases
// without the table (minimal test schemas) have none.
func knownUnindexable(ctx context.Context, db *sql.DB, path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	var attempts int
	err = db.QueryRowContext(ctx, `SELECT attempts FROM go_unindexable_segments WHERE filepath=? AND size_bytes=? AND mtime_ns=?
		AND reason NOT LIKE '%: invalid duration for %[ogg @ %'`,
		path, info.Size(), info.ModTime().UnixNano()).Scan(&attempts)
	return err == nil && attempts >= unindexableAfter
}

// recordIndexFailure counts a content failure of path in the database and
// reports whether the segment is now given up. The count survives restarts,
// so recovery does not probe a hopeless file at every start either.
func recordIndexFailure(ctx context.Context, db *sql.DB, stationID int64, path string, start, end time.Time, cause error, attempts int) (bool, error) {
	if ok, err := hasTable(ctx, db, "go_unindexable_segments"); err != nil || !ok {
		return attempts >= unindexableAfter, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	reason := cause.Error()
	if len(reason) > 500 {
		reason = reason[:500]
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var stored int
	err = db.QueryRowContext(ctx, `INSERT INTO go_unindexable_segments(station_id,filepath,start_time,end_time,reason,attempts,size_bytes,mtime_ns,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(filepath) DO UPDATE SET reason=excluded.reason,start_time=excluded.start_time,end_time=excluded.end_time,
			attempts=CASE WHEN size_bytes=excluded.size_bytes AND mtime_ns=excluded.mtime_ns THEN max(attempts+1,excluded.attempts) ELSE excluded.attempts END,
			size_bytes=excluded.size_bytes,mtime_ns=excluded.mtime_ns,updated_at=excluded.updated_at
		RETURNING attempts`,
		stationID, path, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano), reason, attempts,
		info.Size(), info.ModTime().UnixNano(), now).Scan(&stored)
	if err != nil {
		return false, err
	}
	return stored >= unindexableAfter, nil
}

// clearIndexFailure forgets the failures of a segment that is now indexed.
func clearIndexFailure(ctx context.Context, db *sql.DB, path string) error {
	if ok, err := hasTable(ctx, db, "go_unindexable_segments"); err != nil || !ok {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM go_unindexable_segments WHERE filepath=?`, path)
	return err
}

// transient reports whether err is a database lock that a later attempt may
// not meet.
func transient(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && (sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked)
}

// finalRetryDelays are the pauses between attempts of the final indexing
// and salvage of a run while the database is locked.
var finalRetryDelays = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second,
	4 * time.Second, 8 * time.Second}

// retryBudget ends the retries by time too: each attempt may wait out the
// database's busy timeout, and a run that ended keeps its station from
// reconnecting meanwhile. What is left is retried beside later captures.
var retryBudget = 20 * time.Second

// retryLocked runs f again after each delay while it fails because the
// database is locked. Other failures are returned at once.
func retryLocked(delays []time.Duration, f func() error) error {
	start := time.Now()
	err := f()
	for _, delay := range delays {
		if err == nil || !transient(err) || time.Since(start) >= retryBudget {
			return err
		}
		time.Sleep(delay)
		err = f()
	}
	return err
}

// duplicateSlack is how much of a segment another may leave uncovered for
// it still to be a duplicate. Only a segment whose audio the other holds
// (almost) entirely may leave the timeline; a partial overlap, however
// large, keeps both, so no audio that exists only in one of them is hidden.
const duplicateSlack = 500 * time.Millisecond

// resolveDuplicate checks a freshly indexed segment against the station's
// other segments. When a new run's connect burst replays audio an earlier
// run already recorded, the two segments overlap. A segment the other covers
// except for at most duplicateSlack is marked status='duplicate': it leaves
// the timeline, exports and totals but stays on disk for retention to
// remove. When each covers the other, the worse one is the duplicate; the
// better one is finalized rather than salvaged, then longer, then older.
// Partial overlaps keep both; totals count the time once.
func resolveDuplicate(ctx context.Context, db *sql.DB, stationID int64, path string) error {
	var id int64
	var startText, endText string
	if err := db.QueryRowContext(ctx, `SELECT id,start_time,end_time FROM segments WHERE station_id=? AND filepath=? AND status='completed'`,
		stationID, path).Scan(&id, &startText, &endText); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	start, err1 := time.Parse(time.RFC3339Nano, startText)
	end, err2 := time.Parse(time.RFC3339Nano, endText)
	if err1 != nil || err2 != nil || !end.After(start) {
		return nil
	}
	finalized, err := hasTable(ctx, db, "go_finalized_segments")
	if err != nil {
		return err
	}
	salvaged, err := hasTable(ctx, db, "go_salvaged_segments")
	if err != nil {
		return err
	}
	rank := "0"
	if finalized {
		rank = "(SELECT count(*) FROM go_finalized_segments f WHERE f.segment_id=s.id)"
	}
	if salvaged {
		rank += "-(SELECT count(*) FROM go_salvaged_segments v WHERE v.segment_id=s.id)"
	}
	// Segments are at most an hour long; the text window is wide enough
	// for any overlap and the exact test is done on parsed times.
	rows, err := db.QueryContext(ctx, `SELECT s.id,s.start_time,s.end_time,`+rank+` FROM segments s
		WHERE s.station_id=? AND s.status='completed' AND s.start_time>=? AND s.start_time<=?`,
		stationID, start.Add(-2*time.Hour).UTC().Format(time.RFC3339), end.Add(time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	type candidate struct {
		id         int64
		start, end time.Time
		rank       int
	}
	var self candidate
	var others []candidate
	for rows.Next() {
		var c candidate
		var a, b string
		if err := rows.Scan(&c.id, &a, &b, &c.rank); err != nil {
			rows.Close()
			return err
		}
		var errA, errB error
		c.start, errA = time.Parse(time.RFC3339Nano, a)
		c.end, errB = time.Parse(time.RFC3339Nano, b)
		if errA != nil || errB != nil || !c.end.After(c.start) {
			continue
		}
		if c.id == id {
			self = c
		} else {
			others = append(others, c)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if self.id == 0 {
		return nil
	}
	better := func(a, b candidate) bool {
		if a.rank != b.rank {
			return a.rank > b.rank
		}
		if la, lb := a.end.Sub(a.start), b.end.Sub(b.start); la != lb {
			return la > lb
		}
		return a.id < b.id
	}
	for _, other := range others {
		from, to := self.start, self.end
		if other.start.After(from) {
			from = other.start
		}
		if other.end.Before(to) {
			to = other.end
		}
		overlap := to.Sub(from)
		if overlap <= duplicateSlack {
			continue
		}
		selfCovered := self.end.Sub(self.start)-overlap <= duplicateSlack
		otherCovered := other.end.Sub(other.start)-overlap <= duplicateSlack
		var loser candidate
		switch {
		case selfCovered && otherCovered:
			loser = self
			if better(self, other) {
				loser = other
			}
		case selfCovered:
			loser = self
		case otherCovered:
			loser = other
		default:
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE segments SET status='duplicate' WHERE id=? AND station_id=? AND status='completed'`,
			loser.id, stationID); err != nil {
			return err
		}
		if loser.id == self.id {
			return nil
		}
	}
	return nil
}

// manifestStart reports whether a segment manifest row starts its run. FFmpeg
// lists the first segment from 0 even when the first packet carries a later
// timestamp, so its exact end, not its start, places the audio.
func manifestStart(row manifestRow) bool { return row.start == 0 }

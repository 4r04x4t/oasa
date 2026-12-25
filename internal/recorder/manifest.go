package recorder

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

var segmentName = regexp.MustCompile(`^segment-[0-9]{9}\.(mp3|aac|opus|ogg|m4a|flac)$`)

// maxRunLength bounds the media clock of one run, and maxManifestBytes its
// segment list. They only catch nonsense: a stable source keeps one connection
// for months, and what lies beyond a bound is never indexed. 64 MiB hold more
// than two years of one-minute segments.
const (
	maxRunLength     = 10 * 365 * 24 * time.Hour
	maxManifestBytes = 64 << 20
)

// errClockDiverged ends a run whose media clock no longer follows UTC.
var errClockDiverged = errors.New("media clock diverged from observed UTC; later segments are unindexed")

type runAnchor struct {
	Version   int       `json:"version"`
	UTC       time.Time `json:"observed_utc_anchor"`
	TrustedUS int64     `json:"trusted_media_us"`
}

func advanceCheckpoint(previous runAnchor, observed time.Time, micros int64) (runAnchor, error) {
	return advanceCheckpointWithin(previous, observed, micros, baseClockTolerance)
}

// advanceCheckpointWithin is advanceCheckpoint with the tolerance chosen for
// the source's delivery granularity (see deliveryClock).
func advanceCheckpointWithin(previous runAnchor, observed time.Time, micros int64, tolerance time.Duration) (runAnchor, error) {
	if observed.IsZero() || micros < 0 || micros > maxRunLength.Microseconds() {
		return previous, errors.New("invalid progress timestamp")
	}
	if previous.Version == 0 {
		return runAnchor{Version: 1, UTC: observed.UTC().Add(-time.Duration(micros) * time.Microsecond), TrustedUS: micros}, nil
	}
	if micros < previous.TrustedUS {
		return previous, errors.New("media clock moved backwards")
	}
	drift := observed.Sub(previous.UTC.Add(time.Duration(micros) * time.Microsecond))
	if drift < -tolerance || drift > tolerance {
		return previous, errClockDiverged
	}
	previous.TrustedUS = micros
	return previous, nil
}

// Settling: many Icecast/SHOUTcast servers send a burst of buffered audio
// when a listener connects. While that burst is read, the media clock runs
// ahead of real time, so an anchor taken from an early progress report would
// be too late. Until the run has settled, media running ahead moves the
// anchor earlier: the end of the burst is the live edge. Media running behind
// real time is still an error, as is going backwards.
const (
	settleCalm     = 300 * time.Millisecond
	settleReports  = 3
	settleDeadline = 30 * time.Second
)

func absorbBurst(previous runAnchor, observed time.Time, micros int64) (runAnchor, time.Duration, error) {
	return absorbBurstWithin(previous, observed, micros, baseClockTolerance)
}

// absorbBurstWithin is absorbBurst with the tolerance chosen for the
// source's delivery granularity (see deliveryClock).
func absorbBurstWithin(previous runAnchor, observed time.Time, micros int64, tolerance time.Duration) (runAnchor, time.Duration, error) {
	if observed.IsZero() || micros < 0 || micros > maxRunLength.Microseconds() {
		return previous, 0, errors.New("invalid progress timestamp")
	}
	if micros < previous.TrustedUS {
		return previous, 0, errors.New("media clock moved backwards")
	}
	media := time.Duration(micros) * time.Microsecond
	drift := observed.Sub(previous.UTC.Add(media))
	if drift < 0 {
		previous.UTC = observed.UTC().Add(-media)
		drift = 0
	}
	if drift > tolerance {
		return previous, drift, errClockDiverged
	}
	previous.TrustedUS = micros
	return previous, drift, nil
}

func saveCheckpoint(dir string, anchor runAnchor, first bool) error {
	f, err := os.CreateTemp(dir, ".anchor-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := json.NewEncoder(f).Encode(anchor); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	target := filepath.Join(dir, "run.json")
	if first {
		err = os.Link(name, target)
	} else {
		err = os.Rename(name, target)
	}
	if err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type manifestRow struct {
	name       string
	start, end float64
}

func readAnchor(dir string) (runAnchor, error) {
	data, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return runAnchor{}, fmt.Errorf("run anchor unavailable: %w", err)
	}
	var anchor runAnchor
	if err := json.Unmarshal(data, &anchor); err != nil || anchor.Version != 1 || anchor.UTC.IsZero() || anchor.TrustedUS < 0 {
		return runAnchor{}, errors.New("invalid run anchor")
	}
	return anchor, nil
}

// readManifest returns the rows FFmpeg has written for closed segments. A
// missing manifest means no segment was closed. Rows before a malformed row are
// returned together with the error.
func readManifest(dir string) ([]manifestRow, error) {
	list, err := os.Open(filepath.Join(dir, "segments.csv"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer list.Close()
	info, err := list.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxManifestBytes {
		return nil, errors.New("segment manifest exceeds 64 MiB")
	}
	reader := csv.NewReader(io.LimitReader(list, maxManifestBytes))
	reader.FieldsPerRecord = 3
	var rows []manifestRow
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return rows, fmt.Errorf("invalid segment manifest: %w", err)
		}
		if !segmentName.MatchString(row[0]) {
			return rows, errors.New("unsafe segment manifest filename")
		}
		start, err1 := strconv.ParseFloat(strings.TrimSpace(row[1]), 64)
		end, err2 := strconv.ParseFloat(strings.TrimSpace(row[2]), 64)
		if err1 != nil || err2 != nil || math.IsNaN(start) || math.IsNaN(end) || math.IsInf(start, 0) || math.IsInf(end, 0) || start < 0 || end <= start || end > maxRunLength.Seconds() {
			return rows, fmt.Errorf("invalid media timestamps for %s", row[0])
		}
		rows = append(rows, manifestRow{name: row[0], start: start, end: end})
	}
}

// syncFile flushes a closed file written by FFmpeg so that an indexed
// segment cannot be lost from the page cache by a power failure.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// errSegmentMissing is the failure of a segment that a run listed as complete
// but that has neither a file nor a record of its removal.
var errSegmentMissing = errors.New("the file does not exist")

// indexManifest indexes only entries FFmpeg has written as complete. In the
// absence of a durable anchor no UTC timestamp is invented. state carries the
// run's progress and retry backoff; nil (recovery) tries every segment once,
// except those already given up as unindexable.
func indexManifest(ctx context.Context, db *sql.DB, root string, stationID int64, dir, ffprobe string, state *indexState, finalizer *segmentFinalizer) error {
	anchor, err := readAnchor(dir)
	if err != nil {
		return err
	}
	rows, manifestErr := readManifest(dir)
	removed, err := retentionRemoved(ctx, db, dir)
	if err != nil {
		return err
	}
	var failures []error
	var finalized finalizedFiles
	if state == nil {
		if finalized, err = finalizedIn(ctx, db, stationID, dir); err != nil {
			return err
		}
	}
	indexed := false
	for _, row := range rows {
		if row.end > float64(anchor.TrustedUS)/1e6 {
			continue
		}
		startOffset := time.Duration(row.start * float64(time.Second))
		duration := time.Duration((row.end - row.start) * float64(time.Second))
		path := filepath.Join(dir, row.name)
		if removed[row.name] || !state.due(row.name) {
			continue
		}
		// Recovery indexes what is missing: segments a run left unindexed
		// (orphans), not those already finalized unchanged, nor those
		// given up on.
		if state == nil && (finalized.unchanged(path) || knownUnindexable(ctx, db, path)) {
			continue
		}
		if state == nil {
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				failures = append(failures, fmt.Errorf("%s: %w", row.name, errSegmentMissing))
				continue
			}
		}
		start := anchor.UTC.Add(startOffset)
		// A FLAC segment becomes a standalone file first, so its duration,
		// size and modification time are indexed afterwards.
		finalizer.finalize(ctx, db, ffprobe, path)
		err := syncFile(path)
		if err == nil {
			err = archive.IndexManifestSegment(ctx, db, root, stationID, path, start, duration, manifestStart(row), ffprobe)
		}
		if errors.Is(err, archive.ErrIndexBusy) {
			// Every indexing slot is taken; the next pass continues here.
			break
		}
		if err == nil {
			err = markFinalized(ctx, db, stationID, path)
		}
		if err != nil {
			failures = append(failures, segmentFailure(ctx, db, stationID, path, start, start.Add(duration), err, state))
			continue
		}
		indexed = true
		state.success(row.name)
		if err := errors.Join(clearIndexFailure(ctx, db, path), resolveDuplicate(ctx, db, stationID, path)); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", row.name, err))
		}
	}
	if indexed {
		if err := syncDir(dir); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(append(failures, manifestErr)...)
}

// segmentFailure counts a failed attempt and returns the error to report.
func segmentFailure(ctx context.Context, db *sql.DB, stationID int64, path string, start, end time.Time, cause error, state *indexState) error {
	name := filepath.Base(path)
	attempt := state.failure(name)
	if !errors.Is(cause, archive.ErrUnreadableMedia) {
		return fmt.Errorf("%s: %w", name, cause)
	}
	given, err := recordIndexFailure(ctx, db, stationID, path, start, end, cause, attempt.attempts)
	if err != nil {
		return fmt.Errorf("%s: %w (recording the failure: %v)", name, cause, err)
	}
	if given {
		attempt.given = true
		return fmt.Errorf("%s: %w; marked unindexable after repeated attempts", name, cause)
	}
	return fmt.Errorf("%s: %w", name, cause)
}

// retentionRemoved returns the names of files in dir that retention has
// deleted or that were offloaded, so that recovery neither reports them
// missing, indexes a file whose removal was interrupted, nor touches a
// downloaded copy. Databases without these tables (only minimal test
// schemas) have none.
func retentionRemoved(ctx context.Context, db *sql.DB, dir string) (map[string]bool, error) {
	var queries []string
	for table, query := range map[string]string{
		"go_retention_deletions": `SELECT filepath FROM go_retention_deletions WHERE filepath>=? AND filepath<?`,
		"go_segment_offloads": `SELECT s.filepath FROM segments s CROSS JOIN go_segment_offloads o ON o.segment_id=s.id
			WHERE s.filepath>=? AND s.filepath<?`,
	} {
		var tables int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&tables); err != nil {
			return nil, err
		}
		if tables > 0 {
			queries = append(queries, query)
		}
	}
	if len(queries) == 0 {
		return nil, nil
	}
	dirs := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dirs[0] {
		dirs = append(dirs, resolved)
	}
	removed := make(map[string]bool)
	for _, d := range dirs {
		first, after := pathRange(d)
		for _, query := range queries {
			rows, err := db.QueryContext(ctx, query, first, after)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var path string
				if err := rows.Scan(&path); err != nil {
					rows.Close()
					return nil, err
				}
				if filepath.Dir(path) == d {
					removed[filepath.Base(path)] = true
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
		}
	}
	return removed, nil
}

// pathRange returns the bounds of the paths below dir (first <= path <
// after), for a range of the file path index: a run directory is looked up
// without reading the index of the whole archive.
func pathRange(dir string) (first, after string) {
	return dir + string(filepath.Separator), dir + string(filepath.Separator+1)
}

// finalizedFiles holds size and modification time of finalized segments.
type finalizedFiles map[string][2]int64

// finalizedIn returns the station's finalized segments in dir. One query
// serves the whole run: recovery looks at every run of a station before it
// records again. The + keeps SQLite from reading all segments of the station
// instead of the path range.
func finalizedIn(ctx context.Context, db *sql.DB, stationID int64, dir string) (finalizedFiles, error) {
	first, after := pathRange(dir)
	rows, err := db.QueryContext(ctx, `SELECT s.filepath,f.size_bytes,f.mtime_ns FROM segments s
		CROSS JOIN go_finalized_segments f ON f.segment_id=s.id
		WHERE s.filepath>=? AND s.filepath<? AND +s.station_id=?`, first, after, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(finalizedFiles)
	for rows.Next() {
		var path string
		var size, modified int64
		if err := rows.Scan(&path, &size, &modified); err != nil {
			return nil, err
		}
		files[path] = [2]int64{size, modified}
	}
	return files, rows.Err()
}

// unchanged reports whether path is indexed and finalized and has not
// changed since.
func (f finalizedFiles) unchanged(path string) bool {
	known, ok := f[path]
	if !ok {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Size() == known[0] && info.ModTime().UnixNano() == known[1]
}

func markFinalized(ctx context.Context, db *sql.DB, stationID int64, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns)
			SELECT id,?,? FROM segments WHERE station_id=? AND filepath=? AND status='completed'
			ON CONFLICT(segment_id) DO NOTHING`, info.Size(), info.ModTime().UnixNano(), stationID, path)
	if err != nil {
		return err
	}
	if _, err := result.RowsAffected(); err != nil {
		return err
	}
	var size, modified int64
	if err := db.QueryRowContext(ctx, `SELECT f.size_bytes,f.mtime_ns FROM go_finalized_segments f
			JOIN segments s ON s.id=f.segment_id WHERE s.station_id=? AND s.filepath=?`, stationID, path).Scan(&size, &modified); err != nil {
		return err
	}
	if info.Size() != size || info.ModTime().UnixNano() != modified {
		return errors.New("finalized segment changed after indexing")
	}
	return nil
}

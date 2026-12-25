// Package archive reads the existing SQLite segment index and resolves
// wall-clock intervals without modifying the original recordings.
package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

var ErrGap = errors.New("requested interval contains a gap in the archive")

// Segment describes one completed recording in the legacy database.
type Segment struct {
	ID        int64
	StationID int64
	Path      string
	Start     time.Time
	End       time.Time
	// Codec is the recorded codec as indexed (often the file extension);
	// Size is the file size in bytes, 0 when unknown.
	Codec string
	Size  int64
}

// Span is the portion of a segment needed to cover an interval.
type Span struct {
	Segment Segment
	Offset  time.Duration
	Length  time.Duration
}

// Segments loads the existing index without assuming that timestamp strings
// with different UTC offsets sort chronologically in SQLite.
func Segments(ctx context.Context, db querier, stationID int64) ([]Segment, error) {
	return selectSegments(ctx, db, "", stationID)
}

// SegmentsBetween returns the segments of Segments that start in [from, to].
// It reads only that part of the index, so its cost does not grow with the
// archive.
func SegmentsBetween(ctx context.Context, db querier, stationID int64, from, to time.Time) ([]Segment, error) {
	// The stored texts may have any UTC offset, at most 14 hours, so the text
	// range is wider and the parsed times decide.
	const margin = 15 * time.Hour
	text := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05") }
	segments, err := selectSegments(ctx, db, " AND start_time >= ? AND start_time <= ?", stationID, text(from.Add(-margin)), text(to.Add(margin)))
	return slices.DeleteFunc(segments, func(s Segment) bool { return s.Start.Before(from) || s.Start.After(to) }), err
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// selectSegments reads a station's completed segments that match where, in
// time order. args are the station ID and the arguments of where.
func selectSegments(ctx context.Context, db querier, where string, args ...any) ([]Segment, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, station_id, filepath, start_time, end_time, COALESCE(codec,''), CAST(COALESCE(size_bytes,0) AS INTEGER)
		FROM segments WHERE station_id = ? AND status = 'completed'`+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var segments []Segment
	for rows.Next() {
		var s Segment
		var start string
		var end sql.NullString
		if err := rows.Scan(&s.ID, &s.StationID, &s.Path, &start, &end, &s.Codec, &s.Size); err != nil {
			return nil, err
		}
		if !end.Valid {
			return nil, fmt.Errorf("segment %d has no end time", s.ID)
		}
		s.Start, err = time.Parse(time.RFC3339Nano, start)
		if err != nil {
			return nil, fmt.Errorf("segment %d: invalid start: %w", s.ID, err)
		}
		s.End, err = time.Parse(time.RFC3339Nano, end.String)
		if err != nil || !s.End.After(s.Start) {
			return nil, fmt.Errorf("segment %d: invalid end time %q", s.ID, end.String)
		}
		segments = append(segments, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(segments, func(i, j int) bool {
		if segments[i].Start.Equal(segments[j].Start) {
			return segments[i].ID < segments[j].ID
		}
		return segments[i].Start.Before(segments[j].Start)
	})
	return segments, nil
}

// Resolve returns exact segment offsets for a half-open wall-clock interval.
// Segments may overlap; uncovered time is always reported rather than silently
// compressing a gap out of the result. Segments at most joinTolerance apart
// count as continuous recording, as in DaySpans: the boundaries of one
// uninterrupted recording differ by rounding.
func Resolve(segments []Segment, start, end time.Time) ([]Span, error) {
	if !end.After(start) {
		return nil, errors.New("end must be later than start")
	}
	sorted := append([]Segment(nil), segments...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Start.Before(sorted[j].Start) })
	cursor := start
	var spans []Span
	for cursor.Before(end) {
		var best, next *Segment
		for i := range sorted {
			s := &sorted[i]
			if s.Start.After(cursor) {
				next = s
				break
			}
			if s.End.After(cursor) && (best == nil || s.End.After(best.End)) {
				best = s
			}
		}
		if best == nil {
			if next != nil && next.Start.Before(end) && next.Start.Sub(cursor) <= joinTolerance {
				cursor = next.Start
				continue
			}
			if len(spans) > 0 && end.Sub(cursor) <= joinTolerance {
				break
			}
			return nil, fmt.Errorf("%w at %s", ErrGap, cursor.Format(time.RFC3339Nano))
		}
		stop := best.End
		if stop.After(end) {
			stop = end
		}
		spans = append(spans, Span{Segment: *best, Offset: cursor.Sub(best.Start), Length: stop.Sub(cursor)})
		cursor = stop
	}
	return spans, nil
}

// At returns the recording from one moment on: at its offset in the segment
// that holds it, or, when it falls between two segments of continuous
// recording (at the end of one, for example), at the start of the next.
func At(segments []Segment, at time.Time) (Span, error) {
	spans, err := Resolve(segments, at, at.Add(time.Nanosecond))
	if errors.Is(err, ErrGap) {
		spans, err = Resolve(segments, at, at.Add(joinTolerance+time.Nanosecond))
	}
	if err != nil {
		return Span{}, err
	}
	return spans[0], nil
}

// ContinuousSince returns when the uninterrupted recording that reaches at
// began. Segments that overlap or are at most joinTolerance apart belong
// together, as in Resolve. segments must be sorted by start, as Segments
// returns them.
func ContinuousSince(segments []Segment, at time.Time) time.Time {
	for i := len(segments) - 1; i >= 0; i-- {
		if s := segments[i]; s.Start.Before(at) && at.Sub(s.End) <= joinTolerance {
			at = s.Start
		}
	}
	return at
}

// SafePath confines existing files to root, including after resolving symlinks.
func SafePath(root, path string) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || filepath.IsAbs(rel) || len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator) {
		return "", fmt.Errorf("path is outside archive root")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("archive path is not a regular file")
	}
	return path, nil
}

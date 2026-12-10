package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// A day of the daily archive is rendered in parts: "day" (the whole UTC day),
// "h00".."h23" (hourly uploads) and "late01".."late20" (audio recovered
// later). What each part contains is stored as a layout, so notes and
// descriptions can be rebuilt byte-identically after the recordings are
// gone, and deletion knows which segments were really uploaded.

type layoutSpan struct {
	Start   time.Time `json:"s"`
	End     time.Time `json:"e"`
	Segment int64     `json:"seg"`
}

type layoutGap struct {
	Start time.Time `json:"s"`
	End   time.Time `json:"e"`
}

// partLayout is the JSON layout v1 of one rendered part.
type partLayout struct {
	V      int          `json:"v"`
	Window [2]time.Time `json:"window"`
	Format string       `json:"format"`
	Ext    string       `json:"ext"`
	Source string       `json:"source"`
	File   string       `json:"file"`
	Spans  []layoutSpan `json:"spans"`
	Gaps   []layoutGap  `json:"gaps"`
	// Location is the station location at render time, so a later change
	// of it does not rewrite old items automatically.
	Location *stationLocation `json:"location,omitempty"`
	// Tags is the tag format embedded into the file (archive.TagsVorbis,
	// TagsID3 or TagsNone); empty for files rendered without tagging, so
	// their notes stay byte-identical.
	Tags string `json:"tags,omitempty"`
}

func newPartLayout(window timeRange, spans []archive.Span, gaps []archive.Gap, format, ext, source, file string) partLayout {
	l := partLayout{V: 1, Window: [2]time.Time{window.start.UTC(), window.end.UTC()}, Format: format, Ext: ext, Source: source, File: file,
		Spans: []layoutSpan{}, Gaps: []layoutGap{}}
	for _, span := range spans {
		from := span.Segment.Start.Add(span.Offset).UTC()
		l.Spans = append(l.Spans, layoutSpan{Start: from, End: from.Add(span.Length), Segment: span.Segment.ID})
	}
	for _, gap := range gaps {
		l.Gaps = append(l.Gaps, layoutGap{Start: gap.Start.UTC(), End: gap.End.UTC()})
	}
	return l
}

func (l partLayout) window() timeRange { return timeRange{l.Window[0], l.Window[1]} }

func (l partLayout) recorded() time.Duration {
	var total time.Duration
	for _, span := range l.Spans {
		total += span.End.Sub(span.Start)
	}
	return total
}

func (l partLayout) missing() time.Duration {
	var total time.Duration
	for _, gap := range l.Gaps {
		total += gap.End.Sub(gap.Start)
	}
	return total
}

// spans converts the layout back to archive spans with the same wall-clock
// positions, so dayInfo's arithmetic is unchanged.
func (l partLayout) spans() []archive.Span {
	out := make([]archive.Span, 0, len(l.Spans))
	for _, span := range l.Spans {
		out = append(out, archive.Span{Segment: archive.Segment{ID: span.Segment, Start: span.Start, End: span.End}, Length: span.End.Sub(span.Start)})
	}
	return out
}

func (l partLayout) gaps() []archive.Gap {
	out := make([]archive.Gap, 0, len(l.Gaps))
	for _, gap := range l.Gaps {
		out = append(out, archive.Gap{Start: gap.Start, End: gap.End})
	}
	return out
}

// offset is the position of a moment in the part's file, or -1 if it was
// not recorded in this part.
func (l partLayout) offset(at time.Time) time.Duration {
	var position time.Duration
	for _, span := range l.Spans {
		if at.Before(span.Start) {
			return -1
		}
		if at.Before(span.End) {
			return position + at.Sub(span.Start)
		}
		position += span.End.Sub(span.Start)
	}
	return -1
}

// positionBefore is the position in the file where a moment falls.
func (l partLayout) positionBefore(at time.Time) time.Duration {
	var position time.Duration
	for _, span := range l.Spans {
		if !span.Start.Before(at) {
			break
		}
		position += span.End.Sub(span.Start)
	}
	return position
}

func (l partLayout) lists(segmentID int64) bool {
	for _, span := range l.Spans {
		if span.Segment == segmentID {
			return true
		}
	}
	return false
}

type storedPart struct {
	Name, Status, Error string
	Window              timeRange
	Layout              partLayout
	DetectedAt          time.Time
	UpdatedAt           string
}

// partOrder sorts parts: day, hours, late additions.
func partOrder(name string) string {
	switch {
	case name == "day":
		return "0"
	case strings.HasPrefix(name, "h"):
		return "1" + name
	}
	return "2" + name
}

func loadParts(ctx context.Context, q rowQuerier, station int64, day string) ([]storedPart, error) {
	rows, err := q.QueryContext(ctx, `SELECT part,status,error,window_start,window_end,layout,detected_at,updated_at FROM go_daily_archive_parts
		WHERE station_id=? AND day=?`, station, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []storedPart
	for rows.Next() {
		var p storedPart
		var start, end, layout, detected string
		if err := rows.Scan(&p.Name, &p.Status, &p.Error, &start, &end, &layout, &detected, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Window.start, _ = time.Parse(time.RFC3339Nano, start)
		p.Window.end, _ = time.Parse(time.RFC3339Nano, end)
		p.DetectedAt, _ = time.Parse(time.RFC3339Nano, detected)
		if layout != "" {
			if err := json.Unmarshal([]byte(layout), &p.Layout); err != nil {
				return nil, fmt.Errorf("layout of %s %s: %w", day, p.Name, err)
			}
		}
		parts = append(parts, p)
	}
	sort.Slice(parts, func(i, j int) bool { return partOrder(parts[i].Name) < partOrder(parts[j].Name) })
	return parts, rows.Err()
}

// saveRenderedPart inserts or replaces a part with its layout.
func saveRenderedPart(ctx context.Context, exec sqlExecer, station int64, day, part, status string, l partLayout, now time.Time) error {
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	stamp := now.Format(time.RFC3339Nano)
	_, err = exec.ExecContext(ctx, `INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,layout,recorded_seconds,
		gap_count,gap_seconds,error,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,'',?,?)
		ON CONFLICT(station_id,day,part) DO UPDATE SET window_start=excluded.window_start,window_end=excluded.window_end,status=excluded.status,
		layout=excluded.layout,recorded_seconds=excluded.recorded_seconds,gap_count=excluded.gap_count,gap_seconds=excluded.gap_seconds,
		error='',updated_at=excluded.updated_at`,
		station, day, part, l.Window[0].Format(time.RFC3339Nano), l.Window[1].Format(time.RFC3339Nano), status, string(data),
		l.recorded().Seconds(), len(l.Gaps), l.missing().Seconds(), stamp, stamp)
	return err
}

var legacySource = regexp.MustCompile(`Source and recording: (.*?)\.(?:<br>|</p>)`)

// errLegacyLayout is the held reason of days whose layout cannot be rebuilt.
const errLegacyLayout = "The archived layout cannot be reconstructed; not updated automatically"

// backfillLegacyLayout rebuilds the layout of a day rendered before parts
// existed, from the current recordings, and accepts it only when it matches
// what was stored at render time.
func (s *Server) backfillLegacyLayout(ctx context.Context, station int64, day string) (bool, error) {
	var status string
	var recorded float64
	var gapCount int
	if err := s.DB.QueryRowContext(ctx, `SELECT status,recorded_seconds,gap_count FROM go_daily_archive_days WHERE station_id=? AND day=?`,
		station, day).Scan(&status, &recorded, &gapCount); err != nil {
		return false, err
	}
	if status != "verified" && status != "uploading" && status != "local" {
		return false, nil
	}
	var filename, description, format string
	err := s.DB.QueryRowContext(ctx, `SELECT f.filename,f.description,COALESCE(r.format,'auto') FROM go_daily_archive_files f
		LEFT JOIN go_daily_archive_rules r ON r.station_id=f.station_id
		WHERE f.station_id=? AND f.day=? AND f.kind='audio' ORDER BY f.revision DESC LIMIT 1`, station, day).Scan(&filename, &description, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return false, err
	}
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return false, err
	}
	spans, gaps := archive.DaySpans(segments, start, start.AddDate(0, 0, 1))
	l := newPartLayout(timeRange{start, start.AddDate(0, 0, 1)}, spans, gaps, format, filepath.Ext(filename), "", filename)
	if len(spans) == 0 || math.Abs(l.recorded().Seconds()-recorded) > 1 || len(gaps) != gapCount {
		return false, nil
	}
	if ext, err := archive.DayExtension(format, spans); err != nil || ext != filepath.Ext(filename) {
		return false, nil
	}
	if match := legacySource.FindStringSubmatch(description); match != nil {
		l.Source = html.UnescapeString(match[1])
	}
	partStatus := map[string]string{"verified": "verified", "uploading": "rendered", "local": "rendered"}[status]
	return true, saveRenderedPart(ctx, s.DB, station, day, "day", partStatus, l, s.clock())
}

// deleteVerifiedRecordings deletes, for setups without lasting storage, the
// recordings of a window whose uploads were verified. A segment is deleted
// only if every instant of it lies inside the windows of verified parts
// that list it, so recordings indexed after rendering (never uploaded) are
// kept. Days rendered before parts existed keep the previous rule. It
// needs OASA_RETENTION_DELETE and uses retention's crash-safe deletion.
func (s *Server) deleteVerifiedRecordings(ctx context.Context, station int64, window timeRange) error {
	if !s.RetentionDelete {
		return nil
	}
	var windows []struct {
		window timeRange
		layout partLayout
	}
	legacy := map[string]bool{}
	for day := utcMidnight(window.start.Add(-24 * time.Hour)); day.Before(window.end.Add(24 * time.Hour)); day = day.AddDate(0, 0, 1) {
		parts, err := loadParts(ctx, s.DB, station, day.Format(dayLayout))
		if err != nil {
			return err
		}
		if len(parts) == 0 {
			legacy[day.Format(dayLayout)] = true
		}
		for _, p := range parts {
			if p.Status == "verified" && len(p.Layout.Spans) > 0 {
				windows = append(windows, struct {
					window timeRange
					layout partLayout
				}{p.Window, p.Layout})
			}
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT g.id,g.filepath,g.start_time,COALESCE(g.end_time,''),COALESCE(g.size_bytes,0),
		v.segment_id IS NOT NULL FROM segments g LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		WHERE g.station_id=? AND g.status='completed'`, station)
	if err != nil {
		return err
	}
	var batch []retentionCandidate
	for rows.Next() {
		var c retentionCandidate
		var startText, endText string
		if err := rows.Scan(&c.id, &c.stored, &startText, &endText, &c.size, &c.salvaged); err != nil {
			rows.Close()
			return err
		}
		var okStart, okEnd bool
		c.start, okStart = parseStoredTime(startText)
		c.end, okEnd = parseStoredTime(endText)
		if !okStart || !okEnd || !c.start.Before(window.end) || !c.end.After(window.start) {
			continue
		}
		var covering []timeRange
		for _, w := range windows {
			if w.layout.lists(c.id) {
				covering = append(covering, timeRange{maxTime(w.window.start, c.start), minTime(w.window.end, c.end)})
			}
		}
		covered := len(covering) > 0 && unionLength(covering) >= c.end.Sub(c.start)-50*time.Millisecond
		if !covered && len(covering) == 0 && legacy[utcMidnight(c.start).Format(dayLayout)] {
			// A legacy day: the previous rule (inside the window, or begun
			// on a previous day that was archived too).
			day := utcMidnight(window.start)
			previous := ""
			_ = s.DB.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station,
				day.AddDate(0, 0, -1).Format(dayLayout)).Scan(&previous)
			covered = !c.end.After(window.end) && (!c.start.Before(window.start) || previous == "verified" || previous == "empty") &&
				legacy[window.start.Format(dayLayout)]
		}
		if !covered {
			continue
		}
		if c.path, err = archive.SafePath(s.Recordings, c.stored); err != nil {
			path, ok, offErr := s.offloadRemovedPath(ctx, s.DB, c.id, c.stored)
			if offErr != nil || !ok || !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			c.path = path
		}
		batch = append(batch, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	deleted, freed, err := s.deleteBatch(ctx, station, batch, "daily", "")
	if err == nil {
		log.Printf("daily archive: station %d %s – %s verified; %d recordings deleted (%d bytes)", station,
			window.start.Format(time.RFC3339), window.end.Format(time.RFC3339), deleted, freed)
	}
	if deleted > 0 {
		s.systemAudit(ctx, "daily.delete_recordings", "station", stationIDText(station), map[string]any{"deleted": deleted,
			"freed_bytes": freed, "start": window.start.Format(time.RFC3339), "end": window.end.Format(time.RFC3339)})
	}
	return err
}

package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

// Observed titles: the rows of metadata_logs with the flags of the change
// rules, their computed ends, and the plain-text title log of a day.

// trackRow is a stored title change.
type trackRow struct {
	ID                  int64
	Epoch               float64
	Stamp               string
	Artist, Title, Raw  string
	NoTitle, Flap, Late bool
	Ignored             bool
	StreamURL, Source   string
	// End is when the title ended: the next change, or the end of the
	// verified metadata coverage it was seen in (and the connections that
	// carried it). 0 means unknown or still playing.
	End float64
}

// entry is the row as the text log sees it.
func (r trackRow) entry() metadata.LogEntry {
	return metadata.LogEntry{At: epochTime(r.Epoch), Raw: metadata.DisplayText(r.Raw, r.Artist, r.Title), NoTitle: r.NoTitle || r.Raw == "", Flap: r.Flap, Ignored: r.Ignored}
}

// flags lists the change flags of a row for exports.
func (r trackRow) flags() string {
	var out []string
	if r.NoTitle || r.Raw == "" {
		out = append(out, "no_title")
	}
	if r.Ignored {
		out = append(out, "ignored")
	}
	if r.Flap {
		out = append(out, "flapping")
	}
	if r.Late {
		out = append(out, "late")
	}
	return strings.Join(out, " ")
}

// json is the API form of a row.
func (r trackRow) json() map[string]any {
	item := map[string]any{"id": r.ID, "artist": r.Artist, "title": r.Title, "raw_text": r.Raw,
		"timestamp": r.Stamp, "timestamp_epoch": r.Epoch, "duration_sec": 0.0, "end_time": nil,
		"no_title": r.NoTitle || r.Raw == "", "flap": r.Flap, "late": r.Late, "ignored": r.Ignored,
		"stream_url": r.StreamURL, "source": r.Source}
	if r.End > r.Epoch {
		item["end_time"] = epochTime(r.End).UTC().Format(time.RFC3339Nano)
		item["duration_sec"] = r.End - r.Epoch
	}
	return item
}

const trackColumns = `id,timestamp,timestamp_epoch,COALESCE(artist,''),COALESCE(title,''),raw_text,
	no_title,flap,late,ignored,stream_url,source`

func scanTrack(rows *sql.Rows) (trackRow, error) {
	var r trackRow
	err := rows.Scan(&r.ID, &r.Stamp, &r.Epoch, &r.Artist, &r.Title, &r.Raw, &r.NoTitle, &r.Flap, &r.Late, &r.Ignored, &r.StreamURL, &r.Source)
	return r, err
}

// loadTracks returns a station's rows in [from, to) in time order, at most
// limit; more reports whether there were more.
func loadTracks(ctx context.Context, q rowQuerier, station int64, from, to time.Time, limit int) ([]trackRow, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+trackColumns+` FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?
		ORDER BY timestamp_epoch,id LIMIT ?`, station, epochSeconds(from), epochSeconds(to), limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []trackRow
	for rows.Next() {
		r, err := scanTrack(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

type coverageSpan struct {
	start, end float64
	carried    int64
}

// fillTrackEnds sets End of rows (in time order): the next change, but not
// beyond the verified coverage the title was seen in, extended by the
// connections that carried it. A title still playing in a live connection
// keeps End 0; so does one with neither a next change nor coverage.
func fillTrackEnds(ctx context.Context, q rowQuerier, station int64, rows []trackRow, now time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	last := rows[len(rows)-1]
	var next sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT min(timestamp_epoch) FROM metadata_logs WHERE station_id=?
		AND (timestamp_epoch>? OR timestamp_epoch=? AND id>?)`, station, last.Epoch, last.Epoch, last.ID).Scan(&next); err != nil {
		return err
	}
	upper := epochSeconds(now)
	if next.Valid && next.Float64 > upper {
		upper = next.Float64
	}
	spanRows, err := q.QueryContext(ctx, `SELECT start_epoch,end_epoch,COALESCE(carried_id,0) FROM go_metadata_coverage
		WHERE station_id=? AND end_epoch>=? AND start_epoch<=? ORDER BY start_epoch,id LIMIT 20000`, station, rows[0].Epoch, upper)
	if err != nil {
		return err
	}
	var spans []coverageSpan
	for spanRows.Next() {
		var c coverageSpan
		if err := spanRows.Scan(&c.start, &c.end, &c.carried); err != nil {
			spanRows.Close()
			return err
		}
		spans = append(spans, c)
	}
	if err := errors.Join(spanRows.Err(), spanRows.Close()); err != nil {
		return err
	}
	live := epochSeconds(now) - 60
	for i := range rows {
		following := 0.0
		if i+1 < len(rows) {
			following = rows[i+1].Epoch
		} else if next.Valid {
			following = next.Float64
		}
		epoch := rows[i].Epoch
		// The latest connection that started at or before the change.
		k := sort.Search(len(spans), func(j int) bool { return spans[j].start > epoch }) - 1
		for steps := 0; k >= 0 && spans[k].end < epoch && steps < 8; steps++ {
			k--
		}
		if k >= 0 && spans[k].end < epoch {
			k = -1
		}
		if k < 0 {
			rows[i].End = following
			continue
		}
		chainEnd := spans[k].end
		for j := k + 1; j < len(spans); j++ {
			// A connection that ended before it saw any title says nothing
			// about this one: it does not extend it, but a later connection
			// may have found it still playing.
			if spans[j].carried == 0 && (following == 0 || spans[j].end < following) {
				continue
			}
			if spans[j].carried != rows[i].ID {
				break
			}
			chainEnd = spans[j].end
		}
		switch {
		case following > 0 && following <= chainEnd+1:
			rows[i].End = following
		case following == 0 && chainEnd >= live:
			rows[i].End = 0
		default:
			rows[i].End = chainEnd
		}
	}
	return nil
}

// titleLogStart returns the title still playing at the start of a day
// (verified by coverage), for the "Playing at" line.
func titleLogStart(ctx context.Context, q rowQuerier, station int64, day time.Time) (*metadata.LogEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+trackColumns+` FROM metadata_logs WHERE station_id=? AND timestamp_epoch<?
		ORDER BY timestamp_epoch DESC,id DESC LIMIT 1`, station, epochSeconds(day))
	if err != nil {
		return nil, err
	}
	var r trackRow
	found := false
	if rows.Next() {
		r, err = scanTrack(rows)
		found = err == nil
	}
	if err := errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if !found || r.NoTitle || r.Raw == "" || r.Ignored {
		return nil, nil
	}
	list := []trackRow{r}
	if err := fillTrackEnds(ctx, q, station, list, day.Add(24*time.Hour)); err != nil {
		return nil, err
	}
	if list[0].End != 0 && list[0].End < epochSeconds(day) {
		return nil, nil
	}
	e := r.entry()
	return &e, nil
}

// maxTitleLog bounds a rendered title log.
const (
	maxTitleLogRows  = 20000
	maxTitleLogBytes = 16 << 20
)

// renderTitleLog renders a station's titles of a UTC day from the
// database in the given format, with the same header and rules as the
// file a metadata-only station writes.
func renderTitleLog(ctx context.Context, q rowQuerier, station int64, name, stream string, day time.Time, format string) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(metadata.LogHeader(name, stream, format))
	open, err := titleLogStart(ctx, q, station, day)
	if err != nil {
		return nil, err
	}
	if open != nil {
		out.WriteString(metadata.ContinuedLine(day, *open))
	}
	rows, truncated, err := loadTracks(ctx, q, station, day, day.Add(24*time.Hour), maxTitleLogRows)
	if err != nil {
		return nil, err
	}
	filter := metadata.LogFilter{Format: format}
	for _, r := range rows {
		if line, ok := filter.Line(r.entry()); ok {
			out.WriteString(line + "\n")
		}
		if out.Len() > maxTitleLogBytes {
			return nil, errTitleLogTooLarge
		}
	}
	if truncated {
		out.WriteString("# Truncated: more than " + strconv.Itoa(maxTitleLogRows) + " changes on this day.\n")
	}
	return out.Bytes(), nil
}

var errTitleLogTooLarge = errors.New("title log too large")

// titleLogFile is a rendered title log with its download name.
type titleLogFile struct {
	Name    string
	Content []byte
}

// stationTitleLog renders the title log of a station and day; format ""
// means the station's choice. It returns sql.ErrNoRows for an unknown
// station.
func stationTitleLog(ctx context.Context, q rowQuerier, station int64, date, format string) (titleLogFile, error) {
	day, err := time.Parse(dayLayout, date)
	if err != nil {
		return titleLogFile{}, errBadTitleLogDate
	}
	if format != "" && format != metadata.FormatTimestamps && format != metadata.FormatTracklist {
		return titleLogFile{}, errBadTitleLogFormat
	}
	var name, slug, stream string
	if err := q.QueryRowContext(ctx, `SELECT name,slug,stream_url FROM stations WHERE id=?`, station).Scan(&name, &slug, &stream); err != nil {
		return titleLogFile{}, err
	}
	if format == "" {
		options, err := loadTitleOptions(ctx, q, station)
		if err != nil {
			return titleLogFile{}, err
		}
		format = options.MetadataLog
	}
	content, err := renderTitleLog(ctx, q, station, name, stream, day, format)
	if err != nil {
		return titleLogFile{}, err
	}
	return titleLogFile{Name: slug + "-" + date + "-" + format + ".txt", Content: content}, nil
}

var (
	errBadTitleLogDate   = errors.New("Invalid date")
	errBadTitleLogFormat = errors.New("Invalid format: use tracklist or timestamps")
)

// metadataLog serves GET /api/stations/{id}/metadata-log?date=YYYY-MM-DD
// [&format=tracklist|timestamps][&bom=1]: a day's titles as plain text,
// for every logged-in user.
func (s *Server) metadataLog(w http.ResponseWriter, r *http.Request) {
	idText := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/stations/"), "/metadata-log")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != idText {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	file, err := stationTitleLog(r.Context(), s.DB, id, r.URL.Query().Get("date"), r.URL.Query().Get("format"))
	switch {
	case errors.Is(err, errBadTitleLogDate), errors.Is(err, errBadTitleLogFormat):
		failure(w, http.StatusBadRequest, err.Error())
		return
	case errors.Is(err, sql.ErrNoRows):
		failure(w, http.StatusNotFound, "Station not found")
		return
	case errors.Is(err, errTitleLogTooLarge):
		failure(w, http.StatusRequestEntityTooLarge, "The title log is too large")
		return
	case err != nil:
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	content := file.Content
	if r.URL.Query().Get("bom") == "1" {
		// For Windows Notepad; off by default.
		content = append([]byte("\xef\xbb\xbf"), content...)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+file.Name+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(content)
}

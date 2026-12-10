package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Archive indexes, part two: the station archive index. Every station gets
// index.json, index.csv and index.html (a static page without scripts)
// listing every archived day, clip and titles-only day with its local
// status, remote locations, duration, coverage, gaps, format, size and
// MD5. The index is rebuilt at most every 10 minutes into
// <exports>/index/<slug>/, served to logged-in users at
// /api/stations/{id}/index.{json,csv,html}, and uploaded at most once per
// UTC day, when it changed, wherever the station's daily rule uploads:
// index/<slug>/index.* on S3 and FTP, and the item <item_prefix>-index on
// Archive.org. A global index.json of all stations goes to S3/FTP only.

const (
	indexInterval   = 10 * time.Minute
	maxIndexEntries = 20000
	// indexMD5PerPass bounds the day files hashed per pass to fill the
	// MD5 column of files that were never uploaded to Archive.org.
	indexMD5PerPass = 10
)

var indexFormats = []string{"json", "csv", "html"}

type indexRemote struct {
	Destination string `json:"destination"`
	Key         string `json:"key"`
}

type indexEntry struct {
	Type            string        `json:"type"`
	ID              string        `json:"id"`
	Date            string        `json:"date"`
	Start           string        `json:"start"`
	End             string        `json:"end"`
	Title           string        `json:"title"`
	Status          string        `json:"status"`
	Local           string        `json:"local"`
	ArchiveOrg      string        `json:"archive_org"`
	Remote          []indexRemote `json:"remote"`
	DurationSeconds float64       `json:"duration_seconds"`
	CoveragePercent *float64      `json:"coverage_percent"`
	Gaps            *int          `json:"gaps"`
	GapSeconds      *float64      `json:"gap_seconds"`
	Format          string        `json:"format"`
	File            string        `json:"file"`
	SizeBytes       int64         `json:"size_bytes"`
	MD5             string        `json:"md5"`
	// Summary is the day's machine-generated summary, only when the
	// station puts summaries in its notes and its transcripts may be
	// published (indexSummaries).
	Summary string `json:"summary,omitempty"`
}

type stationIndex struct {
	GeneratedBy string       `json:"generated_by"`
	StationID   int64        `json:"station_id"`
	Station     string       `json:"station"`
	Slug        string       `json:"slug"`
	UpdatedAt   string       `json:"updated_at"`
	Truncated   bool         `json:"truncated"`
	Entries     []indexEntry `json:"entries"`
}

// errIndexesOff is returned while OASA_ARCHIVE_INDEXES is off.
var errIndexesOff = errors.New("Archive indexes are turned off")

// buildStationIndex reads a station's index from the database. UpdatedAt
// is left empty; the caller sets it.
func buildStationIndex(ctx context.Context, q rowQuerier, station int64) (stationIndex, error) {
	idx := stationIndex{GeneratedBy: "OASA", StationID: station, Entries: []indexEntry{}}
	if err := q.QueryRowContext(ctx, `SELECT name,slug FROM stations WHERE id=?`, station).Scan(&idx.Station, &idx.Slug); err != nil {
		return idx, err
	}
	days, err := indexDays(ctx, q, station)
	if err != nil {
		return idx, err
	}
	clips, err := indexClips(ctx, q, station)
	if err != nil {
		return idx, err
	}
	idx.Entries = append(append(idx.Entries, days...), clips...)
	if len(idx.Entries) > maxIndexEntries {
		idx.Entries, idx.Truncated = idx.Entries[:maxIndexEntries], true
	}
	return idx, nil
}

// remoteCopies returns the verified destination copies of the sources.
func remoteCopies(ctx context.Context, q rowQuerier, kind string, ids []string) (map[string][]indexRemote, map[string]string, error) {
	copies, sums := map[string][]indexRemote{}, map[string]string{}
	for len(ids) > 0 {
		chunk := ids
		if len(chunk) > 200 {
			chunk = chunk[:200]
		}
		ids = ids[len(chunk):]
		args := []any{kind}
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := q.QueryContext(ctx, `SELECT source_id,destination,remote_key,md5 FROM go_destination_uploads WHERE source_kind=?
			AND status='verified' AND source_id IN (?`+strings.Repeat(",?", len(chunk)-1)+`) ORDER BY destination,remote_key`, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var id, md5 string
			var r indexRemote
			if err := rows.Scan(&id, &r.Destination, &r.Key, &md5); err != nil {
				rows.Close()
				return nil, nil, err
			}
			copies[id] = append(copies[id], r)
			if md5 != "" && sums[id] == "" {
				sums[id] = md5
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, nil, err
		}
	}
	return copies, sums, nil
}

func indexDays(ctx context.Context, q rowQuerier, station int64) ([]indexEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT d.day,d.status,d.item_id,d.recorded_seconds,d.gap_count,d.gap_seconds,
		f.id,f.kind,f.filename,f.size_bytes,f.md5,f.status,f.item_id FROM go_daily_archive_days d
		LEFT JOIN go_daily_archive_files f ON f.station_id=d.station_id AND f.day=d.day AND f.status!='superseded'
			AND (f.kind='audio' OR f.kind='notes' AND f.filename LIKE '%-titles.txt')
			AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day
				AND n.filename=f.filename AND n.revision>f.revision)
		WHERE d.station_id=? AND d.status NOT IN ('pending','rendering','empty')
		ORDER BY d.day,f.part,f.filename LIMIT ?`, station, 4*maxIndexEntries)
	if err != nil {
		return nil, err
	}
	type file struct {
		id, kind, name, md5, status, item string
		size                              int64
	}
	type day struct {
		day, status, item string
		recorded, gapTime float64
		gaps              int
		files             []file
	}
	var days []*day
	byDay := map[string]*day{}
	for rows.Next() {
		var d day
		var id, kind, name, md5, status, item sql.NullString
		var size sql.NullInt64
		if err := rows.Scan(&d.day, &d.status, &d.item, &d.recorded, &d.gaps, &d.gapTime, &id, &kind, &name, &size, &md5, &status, &item); err != nil {
			rows.Close()
			return nil, err
		}
		current := byDay[d.day]
		if current == nil {
			copied := d
			current = &copied
			byDay[d.day] = current
			days = append(days, current)
		}
		if id.Valid {
			current.files = append(current.files, file{id.String, kind.String, name.String, md5.String, status.String, item.String, size.Int64})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var ids []string
	for _, d := range days {
		for _, f := range d.files {
			ids = append(ids, f.id)
		}
	}
	copies, sums, err := remoteCopies(ctx, q, "daily", ids)
	if err != nil {
		return nil, err
	}
	out := make([]indexEntry, 0, len(days))
	for _, d := range days {
		start, err := time.Parse(dayLayout, d.day)
		if err != nil {
			continue
		}
		coverage := math.Round(1000*d.recorded/86400) / 10
		gaps, gapTime := d.gaps, d.gapTime
		e := indexEntry{Type: "day", ID: d.day, Date: d.day, Start: start.Format(time.RFC3339), End: start.AddDate(0, 0, 1).Format(time.RFC3339),
			Status: d.status, Local: "none", Remote: []indexRemote{}, DurationSeconds: d.recorded, CoveragePercent: &coverage, Gaps: &gaps,
			GapSeconds: &gapTime}
		var names, formats []string
		present, removed, verified := 0, 0, false
		for _, f := range d.files {
			if f.kind == "notes" {
				e.Type = "titles"
			}
			names = append(names, f.name)
			format := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.name)), ".")
			if len(formats) == 0 || formats[len(formats)-1] != format {
				formats = append(formats, format)
			}
			e.SizeBytes += f.size
			if f.status == "removed" {
				removed++
			} else {
				present++
			}
			if f.item != "" && f.status == "verified" || f.status == "removed" && f.item != "" {
				verified = true
			}
			e.Remote = append(e.Remote, copies[f.id]...)
		}
		if e.Type == "titles" {
			e.CoveragePercent, e.Gaps, e.GapSeconds, e.DurationSeconds = nil, nil, nil, 0
		}
		switch {
		case present > 0 && removed > 0:
			e.Local = "partly removed"
		case present > 0:
			e.Local = "present"
		case removed > 0:
			e.Local = "removed"
		}
		if verified && d.item != "" {
			e.ArchiveOrg = "https://archive.org/details/" + d.item
		}
		e.File, e.Format = strings.Join(names, " "), strings.Join(formats, " ")
		if len(d.files) == 1 {
			e.MD5 = d.files[0].md5
			if e.MD5 == "" {
				e.MD5 = sums[d.files[0].id]
			}
		}
		out = append(out, e)
	}
	return out, nil
}

func indexClips(ctx context.Context, q rowQuerier, station int64) ([]indexEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT e.id,COALESCE(e.title,''),e.start_time,e.end_time,COALESCE(e.output_filename,''),
		COALESCE(e.file_size,0),COALESCE((SELECT a.item_id FROM go_archive_jobs a WHERE a.export_id=e.id AND a.status='verified' LIMIT 1),''),
		COALESCE((SELECT a.md5 FROM go_archive_jobs a WHERE a.export_id=e.id AND a.md5!='' LIMIT 1),''),
		(SELECT count(*) FROM go_destination_uploads u WHERE u.source_kind='export' AND u.source_id=e.id AND u.local_state='removed')
		FROM export_jobs e WHERE e.station_id=? AND e.status='completed' ORDER BY e.start_time,e.id LIMIT ?`, station, maxIndexEntries)
	if err != nil {
		return nil, err
	}
	var out []indexEntry
	var ids []string
	for rows.Next() {
		var e indexEntry
		var startText, endText, item string
		var moved int
		if err := rows.Scan(&e.ID, &e.Title, &startText, &endText, &e.File, &e.SizeBytes, &item, &e.MD5, &moved); err != nil {
			rows.Close()
			return nil, err
		}
		e.Type, e.Status, e.Local, e.Remote = "clip", "completed", "present", []indexRemote{}
		start, err1 := time.Parse(time.RFC3339Nano, startText)
		end, err2 := time.Parse(time.RFC3339Nano, endText)
		if err1 == nil && err2 == nil {
			e.Start, e.End, e.Date = start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339), start.UTC().Format(dayLayout)
			e.DurationSeconds = end.Sub(start).Seconds()
		}
		if moved > 0 {
			e.Local = "removed"
		}
		if item != "" {
			e.ArchiveOrg = "https://archive.org/details/" + item
		}
		e.Format = strings.TrimPrefix(strings.ToLower(filepath.Ext(e.File)), ".")
		out = append(out, e)
		ids = append(ids, e.ID)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	copies, sums, err := remoteCopies(ctx, q, "export", ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Remote = append(out[i].Remote, copies[out[i].ID]...)
		if out[i].MD5 == "" {
			out[i].MD5 = sums[out[i].ID]
		}
	}
	return out, nil
}

// contentHash identifies an index without its update time.
func (idx stationIndex) contentHash() (string, error) {
	idx.UpdatedAt = ""
	data, err := indentedJSON(idx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func optionalNumber(value *float64) string {
	if value == nil {
		return ""
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

func remoteText(list []indexRemote) string {
	parts := make([]string, 0, len(list))
	for _, r := range list {
		parts = append(parts, r.Destination+":"+r.Key)
	}
	return strings.Join(parts, " ")
}

// render returns the index in one of indexFormats.
func (idx stationIndex) render(format string) ([]byte, error) {
	switch format {
	case "json":
		return indentedJSON(idx)
	case "csv":
		var b bytes.Buffer
		w := csv.NewWriter(&b)
		_ = w.Write([]string{"type", "id", "date", "start", "end", "title", "status", "local", "archive_org", "remote", "duration_seconds",
			"coverage_percent", "gaps", "gap_seconds", "format", "file", "size_bytes", "md5", "summary"})
		for _, e := range idx.Entries {
			gaps := ""
			if e.Gaps != nil {
				gaps = strconv.Itoa(*e.Gaps)
			}
			_ = w.Write([]string{e.Type, safeCSV(e.ID), e.Date, e.Start, e.End, safeCSV(e.Title), e.Status, e.Local, e.ArchiveOrg,
				safeCSV(remoteText(e.Remote)), strconv.FormatFloat(e.DurationSeconds, 'f', -1, 64), optionalNumber(e.CoveragePercent), gaps,
				optionalNumber(e.GapSeconds), e.Format, safeCSV(e.File), strconv.FormatInt(e.SizeBytes, 10), e.MD5, safeCSV(e.Summary)})
		}
		w.Flush()
		return b.Bytes(), w.Error()
	case "html":
		return []byte(idx.html()), nil
	}
	return nil, fmt.Errorf("unknown index format %q", format)
}

// html is a static, self-contained page without scripts.
func (idx stationIndex) html() string {
	e := html.EscapeString
	var b strings.Builder
	fmt.Fprintf(&b, `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="generator" content="OASA">
<title>%s – archive index</title>
<style>
:root{color-scheme:light dark;--bg:#fff;--fg:#1d2329;--muted:#5b6670;--line:#d5dbe0}
@media (prefers-color-scheme:dark){:root{--bg:#15191d;--fg:#e6e9ec;--muted:#a3adb5;--line:#323a41}}
body{margin:0;padding:16px;background:var(--bg);color:var(--fg);font:14px/1.45 system-ui,sans-serif}
h1{font-size:1.4em;margin:0 0 4px}p{color:var(--muted);margin:0 0 12px}
.wrap{overflow-x:auto}table{border-collapse:collapse;width:100%%;min-width:900px}
th,td{border-bottom:1px solid var(--line);padding:6px 8px;text-align:left;vertical-align:top}
th{font-weight:600}td.num{text-align:right;font-variant-numeric:tabular-nums}code{font-size:.9em;word-break:break-all}a{color:inherit}
</style>
</head>
<body>
<h1>%s – archive index</h1>
<p>Archived days, clips and title logs made by OASA. Updated %s (UTC). Times are UTC.</p>
<div class="wrap"><table>
<thead><tr><th>Type</th><th>Date</th><th>Title or file</th><th>Status</th><th>Local</th><th>Remote</th><th>Duration</th><th>Coverage</th><th>Gaps</th><th>Format</th><th>Size</th><th>MD5</th></tr></thead>
<tbody>
`, e(idx.Station), e(idx.Station), e(idx.UpdatedAt))
	for _, entry := range idx.Entries {
		remote := []string{}
		if entry.ArchiveOrg != "" {
			remote = append(remote, fmt.Sprintf(`<a href="%s" rel="noopener noreferrer">Archive.org</a>`, e(entry.ArchiveOrg)))
		}
		for _, r := range entry.Remote {
			remote = append(remote, e(destinationLabel(r.Destination))+": <code>"+e(r.Key)+"</code>")
		}
		name := entry.File
		if entry.Title != "" {
			name = entry.Title + " (" + entry.File + ")"
		}
		coverage, gaps := "", ""
		if entry.CoveragePercent != nil {
			coverage = strconv.FormatFloat(*entry.CoveragePercent, 'f', 1, 64) + " %"
		}
		if entry.Gaps != nil {
			gaps = strconv.Itoa(*entry.Gaps)
			if entry.GapSeconds != nil {
				gaps += " (" + clock(time.Duration(*entry.GapSeconds*float64(time.Second))) + ")"
			}
		}
		titleCell := e(name)
		if entry.Summary != "" {
			titleCell += "<br><small>Summary (machine-generated, may contain errors): " + e(entry.Summary) + "</small>"
		}
		duration := ""
		if entry.DurationSeconds > 0 {
			duration = clock(time.Duration(entry.DurationSeconds * float64(time.Second)))
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td class=\"num\">%s</td><td class=\"num\">%s</td>"+
			"<td class=\"num\">%s</td><td>%s</td><td class=\"num\">%d</td><td><code>%s</code></td></tr>\n",
			e(entry.Type), e(entry.Date), titleCell, e(entry.Status), e(entry.Local), strings.Join(remote, "<br>"), duration, coverage, gaps,
			e(entry.Format), entry.SizeBytes, e(entry.MD5))
	}
	if len(idx.Entries) == 0 {
		b.WriteString("<tr><td colspan=\"12\">Nothing archived yet.</td></tr>\n")
	}
	b.WriteString("</tbody>\n</table></div>\n")
	if idx.Truncated {
		fmt.Fprintf(&b, "<p>Only the first %d entries are listed.</p>\n", maxIndexEntries)
	}
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// currentStationIndex builds the station's index with the time its content
// last changed.
func (s *Server) currentStationIndex(ctx context.Context, station int64) (stationIndex, error) {
	idx, err := s.buildIndexWithSummaries(ctx, station)
	if err != nil {
		return idx, err
	}
	hash, err := idx.contentHash()
	if err != nil {
		return idx, err
	}
	var stored, changed string
	_ = s.DB.QueryRowContext(ctx, `SELECT sha256,changed_at FROM go_archive_indexes WHERE station_id=?`, station).Scan(&stored, &changed)
	if stored != hash || changed == "" {
		changed = s.clock().UTC().Format(time.RFC3339)
	}
	idx.UpdatedAt = changed
	return idx, nil
}

// stationIndexFile serves GET /api/stations/{id}/index.{json,csv,html} to
// logged-in users, built from the database at request time.
func (s *Server) stationIndexFile(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/stations/")
	idText, format, _ := strings.Cut(rest, "/index.")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != idText || format != "json" && format != "csv" && format != "html" {
		failure(w, http.StatusNotFound, "Not found")
		return
	}
	if !s.ArchiveIndexes {
		failure(w, http.StatusNotFound, errIndexesOff.Error())
		return
	}
	idx, err := s.currentStationIndex(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	var body []byte
	if err == nil {
		body, err = idx.render(format)
	}
	if err != nil {
		log.Printf("archive index of station %d: %v", id, err)
		failure(w, http.StatusInternalServerError, "The archive index cannot be built")
		return
	}
	types := map[string]string{"json": "application/json; charset=utf-8", "csv": "text/csv; charset=utf-8", "html": "text/html; charset=utf-8"}
	w.Header().Set("Content-Type", types[format])
	w.Header().Set("Cache-Control", "private, no-store")
	if format == "html" {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	} else {
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-index.%s"`, idx.Slug, format))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// writeFileAtomic replaces path with data through a synced temporary file.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".index-*")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := errors.Join(temp.Sync(), temp.Close()); err != nil {
		return err
	}
	return os.Rename(name, path)
}

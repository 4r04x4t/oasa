package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/transcribe"
)

// maxDayTranscriptLines bounds a day's merged transcript.
const maxDayTranscriptLines = 50000

// writeTranscript sends lines as a download: txt (with UTC timestamps),
// text (text only), srt and vtt (cue times relative to origin) or json
// (segments with UTC start, end, text and confidence). It returns false for
// an unknown format, before writing anything.
func writeTranscript(w http.ResponseWriter, name, format string, lines []transcribe.TimedLine, origin time.Time) bool {
	var body []byte
	var contentType, filename string
	switch format {
	case "txt":
		body, contentType, filename = []byte(transcribe.Text(lines)), "text/plain; charset=utf-8", name+".txt"
	case "text":
		body, contentType, filename = []byte(transcribe.PlainText(lines)), "text/plain; charset=utf-8", name+"-text.txt"
	case "srt":
		body, contentType, filename = []byte(transcribe.SRT(lines, origin)), "application/x-subrip; charset=utf-8", name+".srt"
	case "vtt":
		body, contentType, filename = []byte(transcribe.VTT(lines, origin)), "text/vtt; charset=utf-8", name+".vtt"
	case "json":
		data, err := json.MarshalIndent(map[string]any{"origin": origin.UTC().Format(time.RFC3339Nano),
			"segments": transcribe.JSONSegments(lines)}, "", "  ")
		if err != nil {
			return false
		}
		body, contentType, filename = append(data, '\n'), "application/json; charset=utf-8", name+".json"
	default:
		return false
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(body)
	return true
}

// dayTranscript merges the transcript lines of a station that start in
// [start, end), from every job overlapping the range. Where jobs overlap
// (for example a manual and an automatic transcript of the same time), the
// most recent job wins for the time it covers.
func dayTranscript(ctx context.Context, q sqlQuerier, station int64, start, end time.Time) ([]transcribe.TimedLine, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,start_time,end_time FROM go_transcript_jobs WHERE station_id=?
		AND EXISTS (SELECT 1 FROM go_transcript_lines l WHERE l.job_id=go_transcript_jobs.id AND l.start_epoch>=? AND l.start_epoch<?)
		ORDER BY created_at DESC,id`, station, epochSeconds(start), epochSeconds(end))
	if err != nil {
		return nil, err
	}
	type job struct {
		id       string
		from, to time.Time
	}
	var jobs []job
	for rows.Next() {
		var j job
		var from, to string
		if err := rows.Scan(&j.id, &from, &to); err != nil {
			rows.Close()
			return nil, err
		}
		j.from, _ = time.Parse(time.RFC3339Nano, from)
		j.to, _ = time.Parse(time.RFC3339Nano, to)
		jobs = append(jobs, j)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var accepted []job
	var out []transcribe.TimedLine
	for _, j := range jobs {
		lines, err := transcriptLines(ctx, q, j.id, 20000)
		if err != nil {
			return nil, err
		}
	line:
		for _, l := range lines {
			if l.Start.Before(start) || !l.Start.Before(end) {
				continue
			}
			for _, newer := range accepted {
				if !l.Start.Before(newer.from) && l.Start.Before(newer.to) {
					continue line
				}
			}
			out = append(out, l)
		}
		accepted = append(accepted, j)
		if len(out) > maxDayTranscriptLines {
			break
		}
	}
	sort.SliceStable(out, func(i, k int) bool { return out[i].Start.Before(out[k].Start) })
	if len(out) > maxDayTranscriptLines {
		out = out[:maxDayTranscriptLines]
	}
	return out, nil
}

// dayTranscriptAPI serves GET /api/transcription/day?station_id=&date=&format=
// (json, txt, text, srt or vtt); with download=1 the result is a file whose
// SRT and VTT cue times are positions in the daily archive file, which
// leaves out unrecorded time (see dayFileLines). Without download, json is
// returned for the transcript pane.
func (s *Server) dayTranscriptAPI(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	station, err := strconv.ParseInt(values.Get("station_id"), 10, 64)
	day, dayErr := time.Parse("2006-01-02", values.Get("date"))
	if err != nil || station <= 0 || dayErr != nil {
		failure(w, http.StatusBadRequest, "Invalid station or day")
		return
	}
	lines, err := dayTranscript(r.Context(), s.DB, station, day, day.AddDate(0, 0, 1))
	if err != nil {
		failure(w, http.StatusInternalServerError, "The transcript cannot be read")
		return
	}
	format := values.Get("format")
	if values.Get("download") == "1" {
		if format == "srt" || format == "vtt" {
			if lines, err = s.dayFileLines(r.Context(), station, day, lines); err != nil {
				failure(w, http.StatusInternalServerError, "The transcript cannot be read")
				return
			}
		}
		if !writeTranscript(w, fmt.Sprintf("transcript-%d-%s", station, day.Format("20060102")), format, lines, day) {
			failure(w, http.StatusBadRequest, "Invalid format")
		}
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"station_id": station, "date": day.Format("2006-01-02"),
		"segments": transcribe.JSONSegments(lines)})
}

// transcriptUploadAllowed reports whether a station's transcripts may be
// published on Archive.org beside its day files. That needs the daily rule's
// upload with the stored rights confirmation and the late_transcripts
// opt-in of archiveorg-autoupdate. Until that column exists, nothing is
// published.
// TODO(merge): archiveorg-autoupdate adds go_daily_archive_rules.late_transcripts
// and uploads late transcript files; it should use dayTranscript and this
// check.
func transcriptUploadAllowed(ctx context.Context, q rowQuerier, station int64) (bool, error) {
	var present int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('go_daily_archive_rules') WHERE name='late_transcripts'`).
		Scan(&present); err != nil {
		return false, err
	}
	if present == 0 {
		return false, nil
	}
	var allowed int
	err := q.QueryRowContext(ctx, `SELECT upload=1 AND rights_confirmed_at<>'' AND late_transcripts=1 FROM go_daily_archive_rules
		WHERE station_id=?`, station).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return allowed == 1, err
}

// notesTranscript is the transcript included in a day's notes file. Notes
// that are uploaded to Archive.org (public) contain it only with the
// transcript opt-in; notes kept locally always do.
func (s *Server) notesTranscript(ctx context.Context, station int64, start, end time.Time, upload bool) ([]transcribe.TimedLine, error) {
	if upload {
		allowed, err := transcriptUploadAllowed(ctx, s.DB, station)
		if err != nil || !allowed {
			return nil, err
		}
	}
	return dayTranscript(ctx, s.DB, station, start, end)
}

// transcriptNotes is the TRANSCRIPT section of a day's notes; empty without
// transcript lines, so notes of days without transcripts are unchanged.
func (d dayInfo) transcriptNotes() string {
	if len(d.transcript) == 0 {
		return ""
	}
	var b strings.Builder
	if d.local() {
		b.WriteString("\nTRANSCRIPT (station time, UTC, position in the file, automatic speech recognition, may contain errors)\n")
	} else {
		b.WriteString("\nTRANSCRIPT (UTC, position in the file, automatic speech recognition, may contain errors)\n")
	}
	for _, line := range d.transcript {
		where := "not recorded"
		if offset := d.offset(line.Start); offset >= 0 {
			where = clock(offset)
		}
		if d.local() {
			fmt.Fprintf(&b, "%-22s  %s  %-12s  %s\n", dayClock(line.Start, d.loc, d.start), line.Start.UTC().Format("15:04:05"), where, line.Text)
			continue
		}
		fmt.Fprintf(&b, "%s  %-12s  %s\n", line.Start.UTC().Format("15:04:05"), where, line.Text)
	}
	return b.String()
}

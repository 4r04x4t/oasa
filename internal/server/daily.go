package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

// Daily archiving joins each finished UTC day of a station into one file
// (FLAC, or the recorded codec unchanged) plus a notes file, keeps them in
// the exports directory, and, when the station's rule says so, uploads both
// to a public Archive.org item for that day. Gaps are never filled; they are
// listed. Local recordings are not touched.

const (
	dayLayout        = "2006-01-02"
	maxScheduledDays = 31
	descriptionLimit = 8000
)

var itemPrefix = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)

type dailyRule struct {
	StationID         int64  `json:"station_id"`
	Station           string `json:"station"`
	Enabled           bool   `json:"enabled"`
	Upload            bool   `json:"upload"`
	ItemPrefix        string `json:"item_prefix"`
	Format            string `json:"format"`
	FirstDay          string `json:"first_day"`
	DeleteAfterVerify bool   `json:"delete_after_verify"`
	RightsConfirmedAt string `json:"rights_confirmed_at,omitempty"`
	// DeleteRecordings removes the day's recordings once its upload is
	// verified, if deletion is allowed (OASA_RETENTION_DELETE).
	DeleteRecordings bool `json:"delete_recordings"`
	// Destinations are the private copies (s3, ftp) made of every day file.
	Destinations []string `json:"destinations"`
}

// parseDestinationList splits the stored comma-separated destinations,
// keeping only known names once each.
func parseDestinationList(value string) []string {
	list := []string{}
	seen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		if validDestinationName(name) && !seen[name] {
			seen[name] = true
			list = append(list, name)
		}
	}
	return list
}

func (s *Server) dailyGrace() time.Duration {
	if s.DailyGrace <= 0 {
		return 2 * time.Hour
	}
	return s.DailyGrace
}

// RunDailyArchive schedules finished days, renders one day at a time and
// completes days whose uploads were verified.
func (s *Server) RunDailyArchive(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='pending',error='',updated_at=? WHERE status='rendering'`, now); err != nil {
		return err
	}
	if s.Exports != "" {
		temps, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "*", ".day-*"))
		for _, temp := range temps {
			_ = os.Remove(temp)
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.dailyPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("daily archive: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) dailyPass(ctx context.Context) error {
	// Share links of daily files are kept a day after they expire.
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_daily_share_tokens WHERE expires_at<?`,
		s.clock().Add(-24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		log.Printf("daily archive: pruning expired share links: %v", err)
	}
	if err := s.scheduleDays(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		rendered, err := s.renderNextDay(ctx)
		if err != nil {
			return err
		}
		if !rendered {
			break
		}
	}
	return s.completeDays(ctx)
}

func (s *Server) dailyRules(ctx context.Context, q rowQuerier) ([]dailyRule, error) {
	rows, err := q.QueryContext(ctx, `SELECT r.station_id,s.name,r.enabled,r.upload,r.item_prefix,r.format,r.first_day,
		r.delete_after_verify,r.rights_confirmed_at,r.delete_recordings,r.destinations FROM go_daily_archive_rules r JOIN stations s ON s.id=r.station_id ORDER BY s.name,s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []dailyRule
	for rows.Next() {
		var r dailyRule
		var destinations string
		if err := rows.Scan(&r.StationID, &r.Station, &r.Enabled, &r.Upload, &r.ItemPrefix, &r.Format, &r.FirstDay,
			&r.DeleteAfterVerify, &r.RightsConfirmedAt, &r.DeleteRecordings, &destinations); err != nil {
			return nil, err
		}
		r.Destinations = parseDestinationList(destinations)
		rules = append(rules, r)
	}
	return rules, rows.Err()
}

// lastEligibleDay is the latest UTC day whose end plus the grace period has
// passed.
func (s *Server) lastEligibleDay(now time.Time) time.Time {
	cutoff := now.Add(-s.dailyGrace())
	return time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
}

func (s *Server) scheduleDays(ctx context.Context) error {
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		return err
	}
	now := s.clock()
	last := s.lastEligibleDay(now)
	for _, rule := range rules {
		if !rule.Enabled {
			continue
		}
		first, err := time.Parse(dayLayout, rule.FirstDay)
		if err != nil {
			continue
		}
		var latest sql.NullString
		if err := s.DB.QueryRowContext(ctx, `SELECT max(day) FROM go_daily_archive_days WHERE station_id=?`, rule.StationID).Scan(&latest); err != nil {
			return err
		}
		if latest.Valid {
			if day, err := time.Parse(dayLayout, latest.String); err == nil && !day.Before(first) {
				first = day.AddDate(0, 0, 1)
			}
		}
		for day, n := first, 0; !day.After(last) && n < maxScheduledDays; day, n = day.AddDate(0, 0, 1), n+1 {
			stamp := now.Format(time.RFC3339Nano)
			if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at)
				VALUES(?,?,'pending',?,?) ON CONFLICT(station_id,day) DO NOTHING`, rule.StationID, day.Format(dayLayout), stamp, stamp); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) setDayStatus(ctx context.Context, station int64, day, status, message string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status=?,error=?,updated_at=? WHERE station_id=? AND day=?`,
		status, message, s.clock().Format(time.RFC3339Nano), station, day)
	return err
}

// renderNextDay renders the oldest pending day and reports whether there
// was one.
func (s *Server) renderNextDay(ctx context.Context) (bool, error) {
	var station int64
	var day string
	err := s.DB.QueryRowContext(ctx, `SELECT d.station_id,d.day FROM go_daily_archive_days d
		JOIN go_daily_archive_rules r ON r.station_id=d.station_id AND r.enabled=1
		WHERE d.status='pending' ORDER BY d.day,d.station_id LIMIT 1`).Scan(&station, &day)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := s.setDayStatus(ctx, station, day, "rendering", ""); err != nil {
		return false, err
	}
	status, renderErr := s.renderDay(ctx, station, day)
	if renderErr != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		log.Printf("daily archive: station %d day %s: %v", station, day, renderErr)
		return true, s.setDayStatus(context.Background(), station, day, "failed", dayFailure(renderErr))
	}
	return true, s.setDayStatus(context.Background(), station, day, status, "")
}

// dayFailure keeps operator-facing messages short and free of paths.
func dayFailure(err error) string {
	text := err.Error()
	switch {
	case strings.Contains(text, "more than one format"):
		return "The day contains recordings in more than one format; use FLAC"
	case strings.Contains(text, "ffmpeg day rendering failed"):
		return "Rendering the day failed; details are in the server log"
	case errors.Is(err, errCopyQueueFull):
		return "The upload queue is full"
	}
	return "Archiving the day failed; details are in the server log"
}

type dayTrack struct {
	at    time.Time
	title string
}

func (s *Server) renderDay(ctx context.Context, station int64, day string) (string, error) {
	var name, slug, description, destinations string
	var rule dailyRule
	err := s.DB.QueryRowContext(ctx, `SELECT s.name,s.slug,COALESCE(s.description,''),r.upload,r.item_prefix,r.format,r.destinations
		FROM stations s JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.id=?`, station).
		Scan(&name, &slug, &description, &rule.Upload, &rule.ItemPrefix, &rule.Format, &destinations)
	if err != nil {
		return "", err
	}
	rule.StationID, rule.Destinations = station, parseDestinationList(destinations)
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return "", err
	}
	end := start.AddDate(0, 0, 1)
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return "", err
	}
	spans, gaps := archive.DaySpans(segments, start, end)
	var recorded, missing time.Duration
	for _, span := range spans {
		recorded += span.Length
	}
	for _, gap := range gaps {
		missing += gap.End.Sub(gap.Start)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET recorded_seconds=?,gap_count=?,gap_seconds=? WHERE station_id=? AND day=?`,
		recorded.Seconds(), len(gaps), missing.Seconds(), station, day); err != nil {
		return "", err
	}
	if len(spans) == 0 {
		// A titles-only station archives the day's title log, never audio.
		options, err := loadTitleOptions(ctx, s.DB, station)
		if err != nil {
			return "", err
		}
		if options.Capture == "metadata" {
			return s.renderTitleDay(ctx, station, day, start, name, slug, description, rule)
		}
		return "empty", nil
	}
	compact := strings.ReplaceAll(day, "-", "")
	item := slug + "-" + compact
	upload := rule.Upload && s.Archive != nil
	if rule.Upload {
		item = rule.ItemPrefix + "-" + compact
	}
	ext, err := archive.DayExtension(rule.Format, spans)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(s.Exports, "daily", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	audioPath := filepath.Join(dir, item+ext)
	notesPath := filepath.Join(dir, item+"-notes.txt")
	// A retried day replaces its earlier, failed output.
	_ = os.Remove(audioPath)
	_ = os.Remove(notesPath)
	if _, err := archive.RenderDay(ctx, s.Recordings, audioPath, rule.Format, spans, s.FFmpeg, s.FFprobe); err != nil {
		return "", err
	}
	tracks, err := s.dayTracks(ctx, station, start, end)
	if err != nil {
		return "", err
	}
	zone, loc, err := loadStationZone(ctx, s.DB, station)
	if err != nil {
		return "", err
	}
	location, err := loadStationLocation(ctx, s.DB, station)
	if err != nil {
		return "", err
	}
	var source string
	_ = s.DB.QueryRowContext(ctx, `SELECT codec||CASE WHEN bit_rate>0 THEN ' '||(bit_rate/1000)||' kbit/s' ELSE '' END||', '||decision
		FROM go_station_sources WHERE station_id=?`, station).Scan(&source)
	programmes, err := s.dayProgrammes(ctx, station, start, end)
	if err != nil {
		return "", err
	}
	info := dayInfo{station: name, about: description, day: day, start: start, spans: spans, gaps: gaps, tracks: tracks,
		recorded: recorded, missing: missing, format: rule.Format, ext: ext, source: source, notesName: filepath.Base(notesPath),
		zone: zone, loc: loc, location: location, programmes: programmes}
	if err := writeSynced(notesPath, []byte(info.notes())); err != nil {
		return "", err
	}
	title := fmt.Sprintf("%s – %s (UTC)", name, day)
	if utf8.RuneCountInString(title) > 200 {
		title = string([]rune(title)[:200])
	}
	status, fileStatus := dayStatuses(upload, rule)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := s.replaceDayFiles(ctx, tx, station, day); err != nil {
		return "", err
	}
	itemID := ""
	if rule.Upload {
		itemID = item
	}
	for _, file := range []struct{ kind, path string }{{"audio", audioPath}, {"notes", notesPath}} {
		sum, size, err := fileDigest(file.path)
		if err != nil {
			return "", err
		}
		random, err := randomID(18)
		id := "day-" + random
		if err != nil {
			return "", err
		}
		if err := insertDailyFile(ctx, tx, dailyFileRow{ID: id, StationID: station, Slug: slug, Day: day, Kind: file.kind, ItemID: itemID,
			Filename: filepath.Base(file.path), Path: file.path, SHA256: sum, Size: size, Title: title, Description: info.description(),
			Status: fileStatus}, rule, s.clock()); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET item_id=? WHERE station_id=? AND day=?`, itemID, station, day); err != nil {
		return "", err
	}
	return status, tx.Commit()
}

func writeSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

func fileDigest(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	digest := sha256.New()
	size, err := io.Copy(digest, file)
	if err != nil || size == 0 {
		return "", 0, errors.New("cannot read the rendered file")
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

func (s *Server) dayTracks(ctx context.Context, station int64, start, end time.Time) ([]dayTrack, error) {
	// "No title" entries, ignored titles and flapping are left out.
	rows, err := s.DB.QueryContext(ctx, `SELECT timestamp_epoch,raw_text FROM metadata_logs WHERE station_id=?
		AND timestamp_epoch>=? AND timestamp_epoch<? AND no_title=0 AND ignored=0 AND flap=0 AND raw_text<>''
		ORDER BY timestamp_epoch,id LIMIT 5000`,
		station, float64(start.UnixNano())/1e9, float64(end.UnixNano())/1e9)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tracks []dayTrack
	for rows.Next() {
		var epoch float64
		var title string
		if err := rows.Scan(&epoch, &title); err != nil {
			return nil, err
		}
		tracks = append(tracks, dayTrack{at: time.Unix(0, int64(epoch*1e9)).UTC(), title: strings.Join(strings.Fields(title), " ")})
	}
	return tracks, rows.Err()
}

type dayInfo struct {
	station, about, day, format, ext, source, notesName string
	start                                               time.Time
	spans                                               []archive.Span
	gaps                                                []archive.Gap
	tracks                                              []dayTrack
	recorded, missing                                   time.Duration
	// zone and loc are the station's display time zone. For UTC the notes
	// and description are exactly as before the zone existed.
	zone     string
	loc      *time.Location
	location stationLocation
	// programmes are the merged programme guide entries overlapping the
	// day; without any, the notes and description are unchanged.
	programmes []dayProgramme
}

// dayProgramme is a programme guide entry of a daily archive day.
type dayProgramme struct {
	start, end          time.Time
	title, source       string
	observed, estimated bool
}

// dayProgrammes loads the merged programmes overlapping [start, end), at
// most 500.
func (s *Server) dayProgrammes(ctx context.Context, station int64, start, end time.Time) ([]dayProgramme, error) {
	list, _, err := loadProgrammes(ctx, s.DB, station, start, end, true, 500)
	if err != nil {
		return nil, err
	}
	out := make([]dayProgramme, 0, len(list))
	for _, p := range list {
		source := "announced: " + p.SourceLabel
		switch {
		case p.SourceKind == "stream":
			source = "observed: stream titles"
		case p.SourceKind == "hls_id3":
			source = "observed: HLS ID3 tags"
		case p.SourceLabel == "":
			source = "announced: " + p.SourceKind
		}
		out = append(out, dayProgramme{start: p.Start, end: p.End, title: strings.Join(strings.Fields(p.Title), " "), source: source,
			observed: p.Observed, estimated: p.EndEstimated})
	}
	return out, nil
}

// programmeClock is a programme time within the day as HH:MM:SS (24:00:00
// at the day's end), or with the date when it lies outside the day.
func (d dayInfo) programmeClock(at time.Time) string {
	if at.Before(d.start) || at.Sub(d.start) > 24*time.Hour {
		return at.UTC().Format("2006-01-02 15:04:05")
	}
	return clockOrEnd(at, d.start)
}

// programmePosition is where a programme starts in the file: at its start
// if that was recorded, else where its first recorded part begins, else
// "not recorded".
func (d dayInfo) programmePosition(p dayProgramme) string {
	from := p.start
	if from.Before(d.start) {
		from = d.start
	}
	if offset := d.offset(from); offset >= 0 {
		return clock(offset)
	}
	for _, span := range d.spans {
		spanStart := span.Segment.Start.Add(span.Offset)
		spanEnd := spanStart.Add(span.Length)
		if spanEnd.After(from) && spanStart.Before(p.end) {
			return "from " + clock(d.offset(spanStart))
		}
	}
	return "not recorded"
}

// local reports whether times are also shown in a station time zone.
func (d dayInfo) local() bool {
	return d.zone != "" && d.zone != "UTC" && !isUTC(d.loc)
}

// localSpan is the UTC day in station time, e.g.
// "2026-03-01 01:00 UTC+01:00 – 2026-03-02 01:00 UTC+01:00".
func (d dayInfo) localSpan() string {
	stamp := func(at time.Time) string {
		local := at.In(d.loc)
		return local.Format("2006-01-02 15:04") + " " + offsetLabel(local)
	}
	return stamp(d.start) + " – " + stamp(d.start.AddDate(0, 0, 1))
}

// offset maps a moment of the day to the position in the rendered file, or
// -1 if nothing was recorded then.
func (d dayInfo) offset(at time.Time) time.Duration {
	var position time.Duration
	for _, span := range d.spans {
		from := span.Segment.Start.Add(span.Offset)
		to := from.Add(span.Length)
		if at.Before(from) {
			return -1
		}
		if at.Before(to) {
			return position + at.Sub(from)
		}
		position += span.Length
	}
	return -1
}

func clock(d time.Duration) string {
	d = d.Round(time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
}

func (d dayInfo) formatText() string {
	if d.format == "flac" {
		return "FLAC (lossless encoding of the recorded audio)"
	}
	return "the recorded codec, unchanged (" + strings.TrimPrefix(d.ext, ".") + ")"
}

func (d dayInfo) coverage() string {
	return fmt.Sprintf("%s of 24:00:00 recorded (%.1f%%), %d gap(s) totalling %s",
		clock(d.recorded), 100*d.recorded.Seconds()/(24*time.Hour).Seconds(), len(d.gaps), clock(d.missing))
}

// notes is the complete plain-text record of the day: gaps and every
// observed title with its position in the file.
func (d dayInfo) notes() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s – %s (UTC)\n", d.station, d.day)
	if d.local() {
		fmt.Fprintf(&b, "Station time zone: %s. This UTC day is %s station time.\n", d.zone, d.localSpan())
	}
	if line := d.location.notesLine(); line != "" {
		fmt.Fprintf(&b, "%s\n", line)
	}
	b.WriteString("\n")
	if d.about != "" {
		fmt.Fprintf(&b, "%s\n\n", d.about)
	}
	fmt.Fprintf(&b, "Coverage: %s.\nFile format: %s.\n", d.coverage(), d.formatText())
	if d.source != "" {
		fmt.Fprintf(&b, "Source and recording: %s.\n", d.source)
	}
	if d.local() {
		b.WriteString("Times are estimated recording times, shown in station time and in UTC, not the broadcaster's exact times.\n" +
			"+1d/-1d marks a station time on the next/previous calendar day.\n")
	} else {
		b.WriteString("Times are estimated recording times in UTC, not the broadcaster's exact times.\n")
	}
	b.WriteString("Gaps are not filled with silence: the audio of the next recorded part follows directly.\n\n")
	if d.local() {
		b.WriteString("GAPS (station time, UTC start – end, length, position in the file where the gap falls)\n")
	} else {
		b.WriteString("GAPS (UTC start – end, length, position in the file where the gap falls)\n")
	}
	if len(d.gaps) == 0 {
		b.WriteString("none\n")
	}
	for _, gap := range d.gaps {
		position := d.positionBefore(gap.Start)
		if d.local() {
			fmt.Fprintf(&b, "%-22s  %s – %s  %s  at %s\n", dayClock(gap.Start, d.loc, d.start), gap.Start.Format("15:04:05"),
				clockOrEnd(gap.End, d.start), clock(gap.End.Sub(gap.Start)), clock(position))
			continue
		}
		fmt.Fprintf(&b, "%s – %s  %s  at %s\n", gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start),
			clock(gap.End.Sub(gap.Start)), clock(position))
	}
	if len(d.programmes) > 0 {
		if d.local() {
			b.WriteString("\nPROGRAMMES (station time, UTC start – end, position in the file, title, source)\n")
		} else {
			b.WriteString("\nPROGRAMMES (UTC start – end, position in the file, title, source)\n")
		}
		for _, p := range d.programmes {
			end := d.programmeClock(p.end)
			if p.estimated {
				end = "~" + end
			}
			line := fmt.Sprintf("%s – %s  %-14s  %s  [%s]\n", d.programmeClock(p.start), end, d.programmePosition(p), p.title, p.source)
			if d.local() {
				line = fmt.Sprintf("%-22s  %s", dayClock(p.start, d.loc, d.start), line)
			}
			b.WriteString(line)
		}
	}
	if d.local() {
		b.WriteString("\nTRACKS (station time, UTC, position in the file, title as sent by the station)\n")
	} else {
		b.WriteString("\nTRACKS (UTC, position in the file, title as sent by the station)\n")
	}
	if len(d.tracks) == 0 {
		b.WriteString("no titles were observed\n")
	}
	for _, track := range d.tracks {
		where := "not recorded"
		if offset := d.offset(track.at); offset >= 0 {
			where = clock(offset)
		}
		if d.local() {
			fmt.Fprintf(&b, "%-22s  %s  %-12s  %s\n", dayClock(track.at, d.loc, d.start), track.at.Format("15:04:05"), where, track.title)
			continue
		}
		fmt.Fprintf(&b, "%s  %-12s  %s\n", track.at.Format("15:04:05"), where, track.title)
	}
	b.WriteString("\nArchived by OASA (online audio stream archiver).\n")
	return b.String()
}

func (d dayInfo) positionBefore(at time.Time) time.Duration {
	var position time.Duration
	for _, span := range d.spans {
		from := span.Segment.Start.Add(span.Offset)
		if !from.Before(at) {
			break
		}
		position += span.Length
	}
	return position
}

func clockOrEnd(at, dayStart time.Time) string {
	if at.Sub(dayStart) >= 24*time.Hour {
		return "24:00:00"
	}
	return at.Format("15:04:05")
}

// description is the HTML item description for Archive.org, limited to
// descriptionLimit bytes; the full track list is in the notes file.
func (d dayInfo) description() string {
	var b strings.Builder
	if d.local() {
		fmt.Fprintf(&b, "<p>Recording of <b>%s</b> on %s (UTC), that is %s station time (%s).</p>",
			html.EscapeString(d.station), d.day, html.EscapeString(d.localSpan()), html.EscapeString(d.zone))
	} else {
		fmt.Fprintf(&b, "<p>Recording of <b>%s</b> on %s (UTC).</p>", html.EscapeString(d.station), d.day)
	}
	if line := d.location.notesLine(); line != "" {
		fmt.Fprintf(&b, "<p>%s</p>", html.EscapeString(line))
	}
	if d.about != "" {
		fmt.Fprintf(&b, "<p>%s</p>", html.EscapeString(d.about))
	}
	fmt.Fprintf(&b, "<p>Coverage: %s.<br>File format: %s.", html.EscapeString(d.coverage()), html.EscapeString(d.formatText()))
	if d.source != "" {
		fmt.Fprintf(&b, "<br>Source and recording: %s.", html.EscapeString(d.source))
	}
	if d.local() {
		b.WriteString("<br>Times are estimated recording times in station time and UTC. Gaps are not filled with silence.</p>")
	} else {
		b.WriteString("<br>Times are estimated recording times in UTC. Gaps are not filled with silence.</p>")
	}
	if len(d.gaps) > 0 {
		if d.local() {
			b.WriteString("<p>Gaps (station time / UTC):</p><ul>")
		} else {
			b.WriteString("<p>Gaps (UTC):</p><ul>")
		}
		for i, gap := range d.gaps {
			if i == 20 {
				fmt.Fprintf(&b, "<li>… %d more in %s</li>", len(d.gaps)-20, html.EscapeString(d.notesName))
				break
			}
			if d.local() {
				fmt.Fprintf(&b, "<li>%s / %s – %s UTC (%s), at %s in the file</li>", dayClock(gap.Start, d.loc, d.start),
					gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start), clock(gap.End.Sub(gap.Start)), clock(d.positionBefore(gap.Start)))
				continue
			}
			fmt.Fprintf(&b, "<li>%s – %s (%s), at %s in the file</li>", gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start),
				clock(gap.End.Sub(gap.Start)), clock(d.positionBefore(gap.Start)))
		}
		b.WriteString("</ul>")
	}
	tail := fmt.Sprintf("<p>Complete list with positions in the file: %s. Archived by OASA.</p>", html.EscapeString(d.notesName))
	// Programmes come before tracks, so they have priority in the size
	// budget; only times and titles are published, never descriptions.
	if len(d.programmes) > 0 {
		b.WriteString("<p>Programmes (UTC, position in the file):</p><ul>")
		for i, p := range d.programmes {
			if i == 60 {
				fmt.Fprintf(&b, "<li>… %d more in %s</li>", len(d.programmes)-60, html.EscapeString(d.notesName))
				break
			}
			line := fmt.Sprintf("<li>%s–%s [%s] %s</li>", p.start.UTC().Format("15:04"), p.end.UTC().Format("15:04"),
				html.EscapeString(d.programmePosition(p)), html.EscapeString(p.title))
			if b.Len()+len(line)+len(tail)+40 > descriptionLimit {
				fmt.Fprintf(&b, "<li>… %d more</li>", len(d.programmes)-i)
				break
			}
			b.WriteString(line)
		}
		b.WriteString("</ul>")
	}
	if len(d.tracks) > 0 {
		if d.local() {
			b.WriteString("<p>Tracks (station time / UTC, position in the file):</p><ul>")
		} else {
			b.WriteString("<p>Tracks (UTC, position in the file):</p><ul>")
		}
		for i, track := range d.tracks {
			where := "not recorded"
			if offset := d.offset(track.at); offset >= 0 {
				where = clock(offset)
			}
			line := fmt.Sprintf("<li>%s [%s] %s</li>", track.at.Format("15:04"), where, html.EscapeString(track.title))
			if d.local() {
				line = fmt.Sprintf("<li>%s / %s UTC [%s] %s</li>", dayClockShort(track.at, d.loc, d.start), track.at.Format("15:04"),
					where, html.EscapeString(track.title))
			}
			if b.Len()+len(line)+len(tail)+40 > descriptionLimit {
				fmt.Fprintf(&b, "<li>… %d more</li>", len(d.tracks)-i)
				break
			}
			b.WriteString(line)
		}
		b.WriteString("</ul>")
	}
	b.WriteString(tail)
	out := b.String()
	if len(out) > descriptionLimit {
		out = out[:descriptionLimit]
		for !utf8.ValidString(out) {
			out = out[:len(out)-1]
		}
	}
	return out
}

// completeDays marks uploading days verified once every file is satisfied:
// Archive.org (when chosen) and every selected destination verified their
// copies. It then removes the rendered files and the recordings if the
// rule asks for it, but only when every copy was verified with a checksum
// or by reading it back.
func (s *Server) completeDays(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT d.station_id,d.day,r.delete_after_verify,r.delete_recordings,
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day
			AND (f.item_id='' OR f.status IN ('verified','removed','local'))),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND f.status='failed'),
		COALESCE((SELECT max(f.error) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND f.status='failed'),''),
		(SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id
			WHERE u.source_kind='daily' AND f.station_id=d.station_id AND f.day=d.day AND u.status NOT IN ('superseded','deleted')),
		(SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id
			WHERE u.source_kind='daily' AND f.station_id=d.station_id AND f.day=d.day AND u.status='verified'),
		(SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id
			WHERE u.source_kind='daily' AND f.station_id=d.station_id AND f.day=d.day AND u.status='failed'),
		(SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id
			WHERE u.source_kind='daily' AND f.station_id=d.station_id AND f.day=d.day AND u.status='verified'
			AND u.verify_grade NOT IN ('checksum','download')),
		COALESCE((SELECT u.error FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id
			WHERE u.source_kind='daily' AND f.station_id=d.station_id AND f.day=d.day AND u.status='failed'
			ORDER BY u.updated_at LIMIT 1),'')
		FROM go_daily_archive_days d JOIN go_daily_archive_rules r ON r.station_id=d.station_id
		WHERE d.status='uploading'`)
	if err != nil {
		return err
	}
	type result struct {
		station                                    int64
		day, failure, copyFailure                  string
		remove, recordings                         bool
		total, satisfied, failed                   int
		copies, copiesVerified, copiesFailed, weak int
	}
	var results []result
	for rows.Next() {
		var r result
		if err := rows.Scan(&r.station, &r.day, &r.remove, &r.recordings, &r.total, &r.satisfied, &r.failed, &r.failure,
			&r.copies, &r.copiesVerified, &r.copiesFailed, &r.weak, &r.copyFailure); err != nil {
			rows.Close()
			return err
		}
		results = append(results, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range results {
		switch {
		case r.total == 0:
		case r.failed > 0 || r.copiesFailed > 0:
			message := r.failure
			if r.failed == 0 {
				message = r.copyFailure
			}
			if err := s.setDayStatus(ctx, r.station, r.day, "failed", message); err != nil {
				return err
			}
		case r.satisfied == r.total && r.copiesVerified == r.copies:
			if r.weak > 0 && (r.remove || r.recordings) {
				// Size-only verification never allows deleting anything.
				if err := s.setDayStatus(ctx, r.station, r.day, "verified", "Not deleted: a copy was verified by size only"); err != nil {
					return err
				}
				continue
			}
			if r.remove {
				if err := s.removeDayFiles(ctx, r.station, r.day); err != nil {
					return err
				}
			}
			if err := s.setDayStatus(ctx, r.station, r.day, "verified", ""); err != nil {
				return err
			}
			if r.recordings {
				if err := s.deleteArchivedRecordings(ctx, r.station, r.day); err != nil {
					log.Printf("daily archive: deleting the recordings of station %d day %s: %v", r.station, r.day, err)
				}
			}
		}
	}
	return nil
}

func (s *Server) removeDayFiles(ctx context.Context, station int64, day string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,path FROM go_daily_archive_files WHERE station_id=? AND day=? AND status IN ('verified','local')`, station, day)
	if err != nil {
		return err
	}
	type file struct{ id, path string }
	var files []file
	for rows.Next() {
		var f file
		if err := rows.Scan(&f.id, &f.path); err != nil {
			rows.Close()
			return err
		}
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, f := range files {
		path, err := archive.SafePath(filepath.Join(s.Exports, "daily"), f.path)
		if err == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='removed',updated_at=? WHERE id=?`,
			s.clock().Format(time.RFC3339Nano), f.id); err != nil {
			return err
		}
	}
	return nil
}

// dailyProtectFrom returns the start of the time range whose recordings the
// daily archive still needs, or false if it needs none for the station.
func dailyProtectFrom(ctx context.Context, q rowQuerier, station int64) (time.Time, bool, error) {
	exists, err := tableExists(ctx, q, "go_daily_archive_rules")
	if err != nil || !exists {
		return time.Time{}, false, err
	}
	var first string
	err = q.QueryRowContext(ctx, `SELECT first_day FROM go_daily_archive_rules WHERE station_id=? AND enabled=1`, station).Scan(&first)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	var open, latest sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT min(CASE WHEN status IN ('pending','rendering','failed') THEN day END),max(day)
		FROM go_daily_archive_days WHERE station_id=?`, station).Scan(&open, &latest); err != nil {
		return time.Time{}, false, err
	}
	from, err := time.Parse(dayLayout, first)
	if err != nil {
		return time.Time{}, false, err
	}
	switch {
	case open.Valid:
		from, err = time.Parse(dayLayout, open.String)
	case latest.Valid:
		var day time.Time
		day, err = time.Parse(dayLayout, latest.String)
		if day.AddDate(0, 0, 1).After(from) {
			from = day.AddDate(0, 0, 1)
		}
	}
	return from, true, err
}

func (s *Server) dailyArchiveState(w http.ResponseWriter, r *http.Request) {
	rules, err := s.dailyRules(r.Context(), s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	if rules == nil {
		rules = []dailyRule{}
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT d.station_id,s.name,d.day,d.status,d.error,d.item_id,d.recorded_seconds,
		d.gap_count,d.gap_seconds FROM go_daily_archive_days d JOIN stations s ON s.id=d.station_id
		ORDER BY d.day DESC,s.name LIMIT 100`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	type dayFile struct {
		ID       string `json:"id"`
		Kind     string `json:"kind"`
		Filename string `json:"filename"`
		Size     int64  `json:"size_bytes"`
		Status   string `json:"status"`
		Error    string `json:"error,omitempty"`
		// Copies are the file's private copies.
		Copies []dailyCopy `json:"copies"`
	}
	type dayRow struct {
		StationID int64     `json:"station_id"`
		Station   string    `json:"station"`
		Day       string    `json:"day"`
		Status    string    `json:"status"`
		Error     string    `json:"error,omitempty"`
		ItemID    string    `json:"item_id,omitempty"`
		Recorded  float64   `json:"recorded_seconds"`
		Gaps      int       `json:"gap_count"`
		GapTime   float64   `json:"gap_seconds"`
		Files     []dayFile `json:"files"`
	}
	var days []dayRow
	for rows.Next() {
		d := dayRow{Files: []dayFile{}}
		if err := rows.Scan(&d.StationID, &d.Station, &d.Day, &d.Status, &d.Error, &d.ItemID, &d.Recorded, &d.Gaps, &d.GapTime); err != nil {
			rows.Close()
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		days = append(days, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	for i := range days {
		copies, err := s.dayFileCopies(r.Context(), days[i].StationID, days[i].Day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		files, err := s.DB.QueryContext(r.Context(), `SELECT id,kind,filename,size_bytes,status,error FROM go_daily_archive_files
			WHERE station_id=? AND day=? ORDER BY kind`, days[i].StationID, days[i].Day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		for files.Next() {
			var f dayFile
			if err := files.Scan(&f.ID, &f.Kind, &f.Filename, &f.Size, &f.Status, &f.Error); err == nil {
				f.Copies = copies[f.ID]
				if f.Copies == nil {
					f.Copies = []dailyCopy{}
				}
				days[i].Files = append(days[i].Files, f)
			}
		}
		files.Close()
	}
	if days == nil {
		days = []dayRow{}
	}
	destinations := make([]map[string]any, 0, len(destinationNames))
	for _, name := range destinationNames {
		state := s.destinationState(name)
		destinations = append(destinations, map[string]any{"name": name, "configured": state["configured"], "label": state["label"],
			"grade": state["grade"]})
	}
	jsonResponse(w, http.StatusOK, map[string]any{"archive_configured": s.Archive != nil,
		"grace_hours": s.dailyGrace().Hours(), "rules": rules, "days": days, "destinations": destinations})
}

func (s *Server) saveDailyRule(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		StationID         int64    `json:"station_id"`
		Enabled           bool     `json:"enabled"`
		Upload            bool     `json:"upload"`
		ItemPrefix        string   `json:"item_prefix"`
		Format            string   `json:"format"`
		FirstDay          string   `json:"first_day"`
		DeleteAfterVerify bool     `json:"delete_after_verify"`
		DeleteRecordings  bool     `json:"delete_recordings"`
		RightsConfirmed   bool     `json:"rights_confirmed"`
		Destinations      []string `json:"destinations"`
		Password          string   `json:"password"`
	}
	if decodeJSON(w, r, &request) != nil || request.StationID <= 0 || (request.Format != "auto" && request.Format != "flac" && request.Format != "original") {
		failure(w, http.StatusBadRequest, "Invalid daily archive settings")
		return
	}
	if _, err := time.Parse(dayLayout, request.FirstDay); err != nil {
		failure(w, http.StatusBadRequest, "Invalid first day")
		return
	}
	seen := map[string]bool{}
	for _, name := range request.Destinations {
		if !validDestinationName(name) || seen[name] || len(request.Destinations) > len(destinationNames) {
			failure(w, http.StatusBadRequest, "Unknown destination")
			return
		}
		seen[name] = true
	}
	for _, name := range request.Destinations {
		if s.Destinations[name] == nil {
			failure(w, http.StatusServiceUnavailable, "The destination is not configured")
			return
		}
	}
	if request.Destinations == nil {
		request.Destinations = []string{}
	}
	if request.Upload {
		switch {
		case s.Archive == nil:
			failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
			return
		case !itemPrefix.MatchString(request.ItemPrefix):
			failure(w, http.StatusBadRequest, "Invalid Archive.org item prefix")
			return
		case !request.RightsConfirmed:
			failure(w, http.StatusBadRequest, "Confirm that you have the right to publish this station's recordings publicly")
			return
		}
	}
	if !request.Upload && len(request.Destinations) == 0 {
		request.DeleteAfterVerify, request.DeleteRecordings = false, false
	}
	if request.DeleteAfterVerify || request.DeleteRecordings {
		for _, name := range request.Destinations {
			if s.Destinations[name].Info().Grade == destination.GradeSize {
				failure(w, http.StatusBadRequest, "Deleting after verification needs checksum verification; set FTP verification to download")
				return
			}
		}
	}
	// Turning a deletion option on needs the current password; saving a
	// rule that already had it does not.
	var hadDelete, hadRecordings bool
	err := s.DB.QueryRowContext(r.Context(), `SELECT delete_after_verify,delete_recordings FROM go_daily_archive_rules WHERE station_id=?`,
		request.StationID).Scan(&hadDelete, &hadRecordings)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusInternalServerError, "The daily archive settings cannot be saved")
		return
	}
	if request.DeleteAfterVerify && !hadDelete || request.DeleteRecordings && !hadRecordings {
		if request.Password == "" {
			failure(w, http.StatusForbidden, "Enter your current password to turn on deletion")
			return
		}
		if err := s.confirmPassword(r.Context(), user, request.Password); err != nil {
			confirmFailure(w, err)
			return
		}
	}
	confirmed := ""
	if request.Upload {
		confirmed = s.clock().Format(time.RFC3339Nano)
	}
	result, err := saveRule(r.Context(), s.DB, dailyRule{StationID: request.StationID, Enabled: request.Enabled, Upload: request.Upload,
		ItemPrefix: request.ItemPrefix, Format: request.Format, FirstDay: request.FirstDay, DeleteAfterVerify: request.DeleteAfterVerify,
		DeleteRecordings: request.DeleteRecordings, RightsConfirmedAt: confirmed, Destinations: request.Destinations}, s.clock())
	if err != nil {
		log.Printf("daily archive rule: %v", err)
		failure(w, http.StatusInternalServerError, "The daily archive settings cannot be saved")
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "saved"})
}

// saveRule inserts or replaces a station's daily archive rule.
func saveRule(ctx context.Context, exec sqlExecer, rule dailyRule, now time.Time) (sql.Result, error) {
	return exec.ExecContext(ctx, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
		delete_after_verify,rights_confirmed_at,updated_at,delete_recordings,destinations) SELECT id,?,?,?,?,?,?,?,?,?,? FROM stations WHERE id=?
		ON CONFLICT(station_id) DO UPDATE SET enabled=excluded.enabled,upload=excluded.upload,item_prefix=excluded.item_prefix,
		format=excluded.format,first_day=excluded.first_day,delete_after_verify=excluded.delete_after_verify,
		rights_confirmed_at=excluded.rights_confirmed_at,updated_at=excluded.updated_at,delete_recordings=excluded.delete_recordings,
		destinations=excluded.destinations`,
		rule.Enabled, rule.Upload, rule.ItemPrefix, rule.Format, rule.FirstDay, rule.DeleteAfterVerify,
		rule.RightsConfirmedAt, now.Format(time.RFC3339Nano), rule.DeleteRecordings, strings.Join(parseDestinationList(strings.Join(rule.Destinations, ",")), ","), rule.StationID)
}

func (s *Server) dailyDayAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/daily-archive/days/"), "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	station, err := strconv.ParseInt(parts[0], 10, 64)
	if _, dayErr := time.Parse(dayLayout, parts[1]); err != nil || station <= 0 || dayErr != nil {
		failure(w, http.StatusBadRequest, "Invalid day")
		return
	}
	var from []string
	var to string
	switch parts[2] {
	case "retry":
		from, to = []string{"failed", "empty", "skipped"}, "pending"
		var busy int
		if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily'
			AND station_id=? AND day=? AND status IN ('uploading','deleting')`, station, parts[1]).Scan(&busy); err != nil {
			failure(w, http.StatusInternalServerError, "The day cannot be changed")
			return
		} else if busy > 0 {
			failure(w, http.StatusConflict, "A copy of this day is being uploaded or deleted; try again later")
			return
		}
	case "skip":
		from, to = []string{"pending", "failed"}, "skipped"
	default:
		http.NotFound(w, r)
		return
	}
	result, err := s.DB.ExecContext(r.Context(), `UPDATE go_daily_archive_days SET status=?,error='',updated_at=?
		WHERE station_id=? AND day=? AND status IN (?,?,?)`, to, s.clock().Format(time.RFC3339Nano), station, parts[1],
		from[0], from[1], from[len(from)-1])
	if err != nil {
		failure(w, http.StatusInternalServerError, "The day cannot be changed")
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		failure(w, http.StatusConflict, "The day cannot be changed in its current state")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": to})
}

func (s *Server) downloadDayFile(w http.ResponseWriter, r *http.Request) {
	s.serveDayFile(w, r, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/daily-archive/files/"), "/download"))
}

// serveDayFile sends a daily archive file that is still on this server.
func (s *Server) serveDayFile(w http.ResponseWriter, r *http.Request, id string) {
	var path, filename string
	err := s.DB.QueryRowContext(r.Context(), `SELECT path,filename FROM go_daily_archive_files WHERE id=? AND status!='removed'`, id).
		Scan(&path, &filename)
	if err != nil {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	path, err = archive.SafePath(filepath.Join(s.Exports, "daily"), path)
	if err != nil {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		failure(w, http.StatusInternalServerError, "The file cannot be read")
		return
	}
	if contentType, ok := audioContentType(filepath.Ext(filename)); ok {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, filename, info.ModTime(), file)
}

// dailyUploadMetadata adds the day's date and subjects for Archive.org.
func dailyUploadMetadata(title, description, day, station string) internetarchive.Metadata {
	return internetarchive.Metadata{Title: title, Description: description, Date: day,
		Subjects: []string{"radio", "radio recording", station}}
}

// deleteArchivedRecordings deletes the recordings of a day whose upload to
// Archive.org was verified, for setups without lasting storage. It needs
// OASA_RETENTION_DELETE and uses retention's crash-safe deletion. A segment
// that began on the previous day is deleted only if that day was archived
// too; segments reaching into the next day wait for it.
func (s *Server) deleteArchivedRecordings(ctx context.Context, station int64, day string) error {
	if !s.RetentionDelete {
		return nil
	}
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return err
	}
	end := start.AddDate(0, 0, 1)
	previousDone := false
	var previous string
	if err := s.DB.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`,
		station, start.AddDate(0, 0, -1).Format(dayLayout)).Scan(&previous); err == nil {
		previousDone = previous == "verified" || previous == "empty"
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
		if !okStart || !okEnd || c.end.After(end) || !c.end.After(start) || c.start.Before(start) && !previousDone {
			continue
		}
		if c.path, err = archive.SafePath(s.Recordings, c.stored); err != nil {
			continue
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
	deleted, freed, err := s.deleteBatch(ctx, station, batch)
	if err == nil {
		log.Printf("daily archive: station %d day %s verified at every destination; %d recordings deleted (%d bytes)", station, day, deleted, freed)
	}
	return err
}

// dayStatuses are a rendered day's status and its files' status: a day
// waits ("uploading") for Archive.org and for every selected destination.
func dayStatuses(upload bool, rule dailyRule) (string, string) {
	switch {
	case upload:
		return "uploading", "pending"
	case len(rule.Destinations) > 0:
		return "uploading", "local"
	}
	return "local", "local"
}

// replaceDayFiles drops a day's file rows before it is rendered again.
// Unfinished and failed copies are superseded; verified copies are kept
// and never overwritten (see insertDailyFile).
func (s *Server) replaceDayFiles(ctx context.Context, tx *sql.Tx, station int64, day string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='superseded',updated_at=?
		WHERE source_kind='daily' AND station_id=? AND day=? AND status IN ('pending','failed','uncertain')`,
		s.clock().Format(time.RFC3339Nano), station, day); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM go_daily_archive_files WHERE station_id=? AND day=?`, station, day)
	return err
}

// dailyFileRow is one rendered file of a day.
type dailyFileRow struct {
	ID, Slug, Day, Kind, ItemID, Filename, Path, SHA256, Title, Description, Status string
	StationID, Size                                                                 int64
}

// insertDailyFile inserts a day file and queues one private copy per rule
// destination. A verified copy with the same content under the same name
// is reused; a different file never overwrites a verified copy and gets
// the name <base>.rN<ext> instead.
func insertDailyFile(ctx context.Context, tx *sql.Tx, f dailyFileRow, rule dailyRule, now time.Time) error {
	stamp := now.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,
		title,description,status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.StationID, f.Day, f.Kind, f.ItemID, f.Filename, f.Path, f.SHA256, f.Size, f.Title, f.Description, f.Status, stamp, stamp); err != nil {
		return err
	}
	for _, dest := range rule.Destinations {
		base := dailyRemoteKey(f.Slug, f.Day, f.Filename)
		for n := 1; ; n++ {
			if n > 99 {
				return errDuplicateCopy
			}
			key := base
			if n > 1 {
				key = revisionKey(base, n)
			}
			var existing, sum string
			var size int64
			err := tx.QueryRowContext(ctx, `SELECT id,sha256,size_bytes FROM go_destination_uploads
				WHERE destination=? AND remote_key=? AND status='verified'`, dest, key).Scan(&existing, &sum, &size)
			if err == nil {
				if sum != f.SHA256 || size != f.Size {
					continue
				}
				_, err = tx.ExecContext(ctx, `UPDATE go_destination_uploads SET source_id=?,path=?,station_id=?,day=?,updated_at=? WHERE id=?`,
					f.ID, f.Path, f.StationID, f.Day, stamp, existing)
				if err != nil {
					return err
				}
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			_, err = queueDestinationCopy(ctx, tx, destinationCopy{Destination: dest, SourceKind: "daily", SourceID: f.ID, Path: f.Path,
				RemoteKey: key, Day: f.Day, StationID: f.StationID}, now)
			if errors.Is(err, errDuplicateCopy) {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// dayFileCopies returns the copies of a day's files by file ID.
func (s *Server) dayFileCopies(ctx context.Context, station int64, day string) (map[string][]dailyCopy, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,source_id,destination,status,error,verify_grade FROM go_destination_uploads
		WHERE source_kind='daily' AND station_id=? AND day=? AND status NOT IN ('superseded') ORDER BY destination`, station, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	copies := map[string][]dailyCopy{}
	for rows.Next() {
		var c dailyCopy
		var file string
		if err := rows.Scan(&c.ID, &file, &c.Destination, &c.Status, &c.Error, &c.VerifyGrade); err != nil {
			return nil, err
		}
		copies[file] = append(copies[file], c)
	}
	return copies, rows.Err()
}

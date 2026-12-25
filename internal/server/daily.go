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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/internetarchive"
	"onlineaudiostreamarchiver/internal/transcribe"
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

// itemPrefix follows the Archive.org identifier rule (lowercase; see
// internetarchive.IdentifierRule), at most 80 characters so the day and
// clip items built from it stay within 100.
var itemPrefix = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,79}$`)

// invalidItemPrefixMessage explains the item prefix rule to operators.
const invalidItemPrefixMessage = "Invalid Archive.org item prefix: 1 to 80 lowercase letters, digits, '-', '_' or '.', starting with a letter or digit"

// invalidItemIDMessage explains the item identifier rule to operators.
const invalidItemIDMessage = "Invalid Archive.org item identifier: " + internetarchive.IdentifierRule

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
	// Period is "day" (one upload per day) or "hour" (each finished hour
	// goes into the day's item).
	Period string `json:"period"`
	// UpdateMetadata keeps the item's title and description up to date;
	// LateTranscripts and LateAudio add later files to the day's item.
	UpdateMetadata  bool `json:"update_metadata"`
	LateTranscripts bool `json:"late_transcripts"`
	LateAudio       bool `json:"late_audio"`
	// SkipPartial skips a day that is already on Archive.org except for
	// less than 10 % of it.
	SkipPartial bool `json:"skip_partial"`
	// UploadIndexes also uploads the day metadata files and the station's
	// archive index wherever the rule uploads.
	UploadIndexes bool `json:"upload_indexes"`
	// UploadClips uploads every finished clip of the station to its
	// monthly Archive.org item PREFIX-clips-YYYYMM (public).
	UploadClips bool `json:"upload_clips"`
	// SegmentMinutes is the station's segment length; it bounds how soon an
	// hour is complete (see hourDelay).
	SegmentMinutes int `json:"-"`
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
	if err := s.execRetry(ctx, `UPDATE go_daily_archive_days SET status='pending',error='',updated_at=? WHERE status='rendering'`, now); err != nil {
		return err
	}
	// An interrupted hour is rendered again, like an interrupted day.
	if err := s.execRetry(ctx, `UPDATE go_daily_archive_parts SET status='pending',error='',updated_at=? WHERE status='rendering'`, now); err != nil {
		return err
	}
	if s.Exports != "" {
		temps, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "*", ".day-*"))
		for _, temp := range temps {
			_ = os.RemoveAll(temp) // .day-cut-* are directories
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
	if waiting, err := s.awaitsRestoreReindex(ctx); err != nil {
		return err
	} else if waiting {
		s.reindexWaitLog.Do(func() {
			log.Printf("daily archive: waiting for the re-index of offloaded recordings after the restore, at most %d hours", int(restoreReindexWait.Hours()))
		})
		return nil
	}
	if err := s.scheduleDays(ctx); err != nil {
		return err
	}
	if err := s.scheduleHours(ctx); err != nil {
		return err
	}
	if err := s.renderPending(ctx); err != nil {
		return err
	}
	for ctx.Err() == nil {
		rendered, err := s.renderNextHour(ctx)
		if err != nil {
			return err
		}
		if !rendered {
			break
		}
	}
	for _, step := range []func(context.Context) error{s.skipWithdrawnUploads, s.finishHourlyDays, s.completeParts, s.completeDays} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	if err := s.maybeScanDailyUpdates(ctx); err != nil {
		return err
	}
	if err := s.dailySourceCleanup(ctx); err != nil {
		return err
	}
	return s.maybeRunIndexes(ctx)
}

// restoreReindexWait is how long after a restore the daily archive waits
// for the re-index of offloaded recordings. The limit matters because an
// object that cannot be read back keeps the re-index open.
const restoreReindexWait = 24 * time.Hour

// awaitsRestoreReindex reports whether the recordings made after a restored
// backup are still to be found at the offload destination. A day rendered
// before that would lack them and still be published as finished.
func (s *Server) awaitsRestoreReindex(ctx context.Context) (bool, error) {
	if s.Offload == nil {
		return false, nil
	}
	if pending, err := getMeta(ctx, s.DB, "reindex_pending"); err != nil || pending != "1" {
		return false, err
	}
	at, err := getMeta(ctx, s.DB, "restored_at")
	if err != nil {
		return false, err
	}
	restored, ok := parseStamp(at)
	return ok && s.clock().Sub(restored) < restoreReindexWait, nil
}

// recoveringStations are the stations whose recorder has just started and
// still adds what it finds on the disk to the timeline: the end of a run that
// was cut off, or the recordings made after a restored backup. A day rendered
// or re-indexed before that would not know them. A recorder leaves this state
// also when its recovery fails.
func (s *Server) recoveringStations(ctx context.Context) ([]int64, error) {
	if s.Recorders == nil {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM stations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id int64) bool {
		state, _, _ := s.Recorders.Snapshot(id)
		return state != "recovering"
	}), nil
}

// stationSettled is the SQL predicate that skips recovering stations; alias is
// the column or alias holding the station id.
func stationSettled(alias string, recovering []int64) string {
	ids := make([]string, len(recovering))
	for i, id := range recovering {
		ids[i] = strconv.FormatInt(id, 10)
	}
	return alias + " NOT IN (" + strings.Join(ids, ",") + ")"
}

func (s *Server) dailyRules(ctx context.Context, q rowQuerier) ([]dailyRule, error) {
	rows, err := q.QueryContext(ctx, `SELECT r.station_id,s.name,r.enabled,r.upload,r.item_prefix,r.format,r.first_day,
		r.delete_after_verify,r.rights_confirmed_at,r.delete_recordings,r.destinations,r.period,r.update_metadata,r.late_transcripts,r.late_audio,
		r.skip_partial,r.upload_indexes,r.upload_clips,COALESCE(s.segment_minutes,5) FROM go_daily_archive_rules r JOIN stations s ON s.id=r.station_id ORDER BY s.name,s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []dailyRule
	for rows.Next() {
		var r dailyRule
		var destinations string
		if err := rows.Scan(&r.StationID, &r.Station, &r.Enabled, &r.Upload, &r.ItemPrefix, &r.Format, &r.FirstDay,
			&r.DeleteAfterVerify, &r.RightsConfirmedAt, &r.DeleteRecordings, &destinations, &r.Period, &r.UpdateMetadata, &r.LateTranscripts,
			&r.LateAudio, &r.SkipPartial, &r.UploadIndexes, &r.UploadClips, &r.SegmentMinutes); err != nil {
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

// nextUnscheduledDay is the earliest day from first on that has no entry
// yet: the day after the latest one, or a day left out because the rule's
// first day was moved back later.
func nextUnscheduledDay(ctx context.Context, q rowQuerier, station int64, first time.Time) (time.Time, error) {
	var day string
	if err := q.QueryRowContext(ctx, `SELECT min(n.day) FROM (SELECT ?2 AS day UNION ALL
		SELECT date(day,'+1 day') FROM go_daily_archive_days WHERE station_id=?1 AND day>=?2) n
		WHERE NOT EXISTS (SELECT 1 FROM go_daily_archive_days d WHERE d.station_id=?1 AND d.day=n.day)`,
		station, first.Format(dayLayout)).Scan(&day); err != nil {
		return time.Time{}, err
	}
	return time.Parse(dayLayout, day)
}

func (s *Server) scheduleDays(ctx context.Context) error {
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		return err
	}
	now := s.clock()
	last := s.lastEligibleDay(now)
	for _, rule := range rules {
		if !rule.Enabled || rule.Period == "hour" {
			continue
		}
		first, err := time.Parse(dayLayout, rule.FirstDay)
		if err != nil {
			continue
		}
		for n := 0; n < maxScheduledDays; n++ {
			day, err := nextUnscheduledDay(ctx, s.DB, rule.StationID, first)
			if err != nil {
				return err
			}
			if day.After(last) {
				break
			}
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
	return s.execFinal(ctx, `UPDATE go_daily_archive_days SET status=?,error=?,updated_at=? WHERE station_id=? AND day=?`,
		status, message, s.clock().Format(time.RFC3339Nano), station, day)
}

// renderNextDay renders the oldest pending day and reports whether there
// was one.
func (s *Server) renderNextDay(ctx context.Context) (bool, error) {
	recovering, err := s.recoveringStations(ctx)
	if err != nil {
		return false, err
	}
	var station int64
	var day string
	err = s.DB.QueryRowContext(ctx, `SELECT d.station_id,d.day FROM go_daily_archive_days d
		JOIN go_daily_archive_rules r ON r.station_id=d.station_id AND r.enabled=1
		WHERE d.status='pending' AND `+stationActive("d.station_id")+` AND `+stationSettled("d.station_id", recovering)+`
		ORDER BY d.day,d.station_id LIMIT 1`).Scan(&station, &day)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Parallel render workers (OASA_RENDER_WORKERS) may race for a day.
	if claimed, err := s.claimDay(ctx, station, day); err != nil || !claimed {
		return err == nil, err
	}
	status, renderErr := s.renderDay(ctx, station, day)
	if renderErr != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		log.Printf("daily archive: station %d day %s: %v", station, day, renderErr)
		if DatabaseBusy(renderErr) {
			// Not the day's fault: a later pass renders it. This pass ends, so
			// that it is not tried again while the database is still held.
			return false, s.setDayStatus(ctx, station, day, "pending", "")
		}
		return true, s.setDayStatus(ctx, station, day, "failed", dayFailure(renderErr))
	}
	return true, s.setDayStatus(ctx, station, day, status, "")
}

// dayFailure keeps operator-facing messages short and free of paths.
func dayFailure(err error) string {
	text := err.Error()
	switch {
	case strings.Contains(text, "more than one format"):
		return "The day contains recordings in more than one format; use FLAC"
	case strings.Contains(text, "ffmpeg day rendering failed"):
		return "Rendering the day failed; details are in the server log"
	case errors.Is(err, errRecordingsMissing):
		return msgRecordingsMissing
	case errors.Is(err, errHydrateSpace):
		return msgHydrateSpace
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
	err := s.DB.QueryRowContext(ctx, `SELECT s.name,s.slug,COALESCE(s.description,''),r.upload,r.item_prefix,r.format,r.destinations,
		r.upload_indexes FROM stations s JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.id=?`, station).
		Scan(&name, &slug, &description, &rule.Upload, &rule.ItemPrefix, &rule.Format, &destinations, &rule.UploadIndexes)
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
	segments, lost, err := s.archivableSegments(ctx, segments, start, timeRange{start, end})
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
	_ = missing
	if err := s.execFinal(ctx, `UPDATE go_daily_archive_days SET recorded_seconds=?,gap_count=?,gap_seconds=? WHERE station_id=? AND day=?`,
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
	if lost > 0 {
		if ok, err := missingAccepted(ctx, s.DB, station, day); err != nil {
			return "", err
		} else if !ok {
			return "", errRecordingsMissing
		}
		log.Printf("daily archive: station %d day %s: %d missing recordings are left out as gaps", station, day, lost)
	}
	compact := strings.ReplaceAll(day, "-", "")
	item := slug + "-" + compact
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
	// A retried day replaces its earlier output only when the new one is complete:
	// recordings may have been deleted since, or their volume not be mounted.
	temp, err := randomID(8)
	if err != nil {
		return "", err
	}
	audioTemp := filepath.Join(dir, ".day-"+temp+ext)
	notesTemp := filepath.Join(dir, ".day-"+temp+"-notes.txt")
	defer os.Remove(audioTemp)
	defer os.Remove(notesTemp)
	release, err := s.materializeSpans(ctx, spans)
	if err != nil {
		return "", err
	}
	defer release()
	if _, err := archive.RenderDay(ctx, s.Recordings, audioTemp, rule.Format, spans, s.FFmpeg, s.FFprobe); err != nil {
		return "", err
	}
	// Tags are embedded before the file is fingerprinted.
	tagKind := s.tagArchiveFile(ctx, station, audioTemp, dayTitle(name, day), day)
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
	transcript, err := s.notesTranscript(ctx, station, start, end, rule.Upload)
	if err != nil {
		return "", err
	}
	summary, err := s.notesSummary(ctx, station, day, rule.Upload)
	if err != nil {
		return "", err
	}
	layout := newPartLayout(timeRange{start, end}, spans, gaps, rule.Format, ext, source, filepath.Base(audioPath))
	if !location.empty() {
		layout.Location = &location
	}
	layout.Tags = tagKind
	info := dayInfo{station: name, about: description, day: day, start: start, tracks: tracks, notesName: filepath.Base(notesPath),
		zone: zone, loc: loc, location: location, programmes: programmes, transcript: transcript, summary: summary}.withParts([]storedPart{{Name: "day", Status: "rendered", Layout: layout}})
	if err := writeSynced(notesTemp, []byte(info.notes())); err != nil {
		return "", err
	}
	title := fmt.Sprintf("%s – %s (UTC)", name, day)
	if utf8.RuneCountInString(title) > 200 {
		title = string([]rune(title)[:200])
	}
	if override := dayTitleOverride(ctx, s.DB, station, day); override != "" {
		title = override
	}
	status, fileStatus := dayStatuses(rule)
	metaFiles, err := s.dayMetaFiles(ctx, station, day, dir, item, &info)
	if err != nil {
		return "", err
	}
	// Hash the files before the transaction: a whole day's audio can take
	// longer to read than other writers wait for the write lock.
	type renderedFile struct {
		kind, temp, path, id, sum string
		size                      int64
	}
	var files []renderedFile
	var evidence renderedLayoutEvidence
	for _, file := range []struct{ kind, temp, path string }{{"audio", audioTemp, audioPath}, {"notes", notesTemp, notesPath}} {
		sum, size, err := fileDigest(file.temp)
		if err != nil {
			return "", err
		}
		random, err := randomID(18)
		if err != nil {
			return "", err
		}
		files = append(files, renderedFile{kind: file.kind, temp: file.temp, path: file.path, id: "day-" + random, sum: sum, size: size})
		if file.kind == "audio" {
			evidence = renderedLayoutEvidence{fileID: "day-" + random, sha256: sum, size: size}
		}
	}
	tx, err := s.beginFinal(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := s.replaceDayFiles(ctx, tx, station, day); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_daily_archive_parts WHERE station_id=? AND day=?`, station, day); err != nil {
		return "", err
	}
	if err := saveProvenRenderedPart(ctx, tx, station, day, "day", layout, s.clock(), evidence); err != nil {
		return "", err
	}
	itemID := ""
	if rule.Upload {
		itemID = item
	}
	for _, file := range files {
		if err := insertDailyFile(ctx, tx, dailyFileRow{ID: file.id, StationID: station, Slug: slug, Day: day, Kind: file.kind, ItemID: itemID,
			Filename: filepath.Base(file.path), Path: file.path, SHA256: file.sum, Size: file.size, Title: title, Description: info.description(),
			Status: fileStatus, Part: "day", NoDerive: file.kind == "audio"}, rule, s.clock()); err != nil {
			return "", err
		}
	}
	if err := s.insertDayMetaFiles(ctx, tx, metaFiles, station, day, slug, rule, itemID, fileStatus, title); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET item_id=? WHERE station_id=? AND day=?`, itemID, station, day); err != nil {
		return "", err
	}
	for _, file := range files {
		if err := os.Rename(file.temp, file.path); err != nil {
			return "", err
		}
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
	// transcript is the day's speech recognition, when allowed in the notes
	// (see notesTranscript); without any, the notes are unchanged.
	transcript []transcribe.TimedLine
	// summary is the day's machine-generated summary, when allowed (see
	// notesSummary).
	summary string
	// hours are the rendered hour files of an hourly day (no "day" part);
	// late are files of audio recovered after the upload. Both qualify
	// positions with the file name.
	hours, late []partLayout
	// extras are further published files (transcripts, subtitles) named at
	// the end of the description; progress is the interim note of an
	// hourly day; overlaps are other items holding parts of the day.
	extras   []string
	progress string
	overlaps []string
	// dayFile is the file name of the "day" part; tags is the tag format
	// embedded into the audio files (empty: not recorded, no notes line).
	dayFile, tags string
}

// withParts fills the day's file layouts from its stored parts. With a
// single "day" part and nothing else the result is exactly the dayInfo of
// the original renderer.
func (d dayInfo) withParts(parts []storedPart) dayInfo {
	d.spans, d.gaps, d.hours, d.late = nil, nil, nil, nil
	var hourGaps []archive.Gap
	for _, p := range parts {
		switch {
		case p.Name == "day" && p.Layout.V > 0:
			d.spans, d.gaps = p.Layout.spans(), p.Layout.gaps()
			d.format, d.ext, d.source = p.Layout.Format, p.Layout.Ext, p.Layout.Source
			d.dayFile, d.tags = p.Layout.File, p.Layout.Tags
		case strings.HasPrefix(p.Name, "h") && p.Status == "empty":
			hourGaps = append(hourGaps, archive.Gap{Start: p.Window.start, End: p.Window.end})
		case strings.HasPrefix(p.Name, "h") && p.Layout.V > 0 && (p.Status == "rendered" || p.Status == "verified"):
			if len(d.hours) == 0 {
				d.format, d.ext, d.source = p.Layout.Format, p.Layout.Ext, p.Layout.Source
				d.tags = p.Layout.Tags
			}
			d.hours = append(d.hours, p.Layout)
			hourGaps = append(hourGaps, p.Layout.gaps()...)
		case strings.HasPrefix(p.Name, "late") && p.Layout.V > 0 && (p.Status == "rendered" || p.Status == "verified"):
			d.late = append(d.late, p.Layout)
		}
	}
	if len(d.spans) == 0 && len(hourGaps) > 0 {
		sort.Slice(hourGaps, func(i, j int) bool { return hourGaps[i].Start.Before(hourGaps[j].Start) })
		for _, gap := range hourGaps {
			if n := len(d.gaps); n > 0 && !gap.Start.After(d.gaps[n-1].End) {
				if gap.End.After(d.gaps[n-1].End) {
					d.gaps[n-1].End = gap.End
				}
				continue
			}
			d.gaps = append(d.gaps, gap)
		}
	}
	d.recorded, d.missing = 0, 0
	for _, span := range d.spans {
		d.recorded += span.Length
	}
	for _, l := range d.hours {
		d.recorded += l.recorded()
	}
	for _, gap := range d.gaps {
		d.missing += gap.End.Sub(gap.Start)
	}
	return d
}

// position is where a moment is in the archived audio: "HH:MM:SS" in the
// day file, or "<file> HH:MM:SS" in an hour or late file.
func (d dayInfo) position(at time.Time) (string, bool) {
	if len(d.hours) == 0 {
		if offset := d.offset(at); offset >= 0 {
			return clock(offset), true
		}
	}
	for _, list := range [][]partLayout{d.hours, d.late} {
		for _, l := range list {
			if offset := l.offset(at); offset >= 0 {
				return l.File + " " + clock(offset), true
			}
		}
	}
	return "", false
}

// gapPosition is the position in the file where a gap falls.
func (d dayInfo) gapPosition(gap archive.Gap) string {
	if len(d.hours) == 0 {
		return clock(d.positionBefore(gap.Start))
	}
	for _, l := range d.hours {
		if !gap.Start.Before(l.Window[0]) && gap.Start.Before(l.Window[1]) {
			return l.File + " " + clock(l.positionBefore(gap.Start))
		}
	}
	return "no file"
}

// allSpans are the recorded spans of every audio file, in time order.
func (d dayInfo) allSpans() []layoutSpan {
	var out []layoutSpan
	for _, span := range d.spans {
		from := span.Segment.Start.Add(span.Offset)
		out = append(out, layoutSpan{Start: from, End: from.Add(span.Length)})
	}
	for _, list := range [][]partLayout{d.hours, d.late} {
		for _, l := range list {
			out = append(out, l.Spans...)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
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
	if where, ok := d.position(from); ok {
		return where
	}
	for _, span := range d.allSpans() {
		if span.End.After(from) && span.Start.Before(p.end) {
			if where, ok := d.position(span.Start); ok {
				return "from " + where
			}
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
	if line := tagsNotesLine(d.tags); line != "" {
		fmt.Fprintf(&b, "%s\n", line)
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
		position := d.gapPosition(gap)
		if d.local() {
			fmt.Fprintf(&b, "%-22s  %s – %s  %s  at %s\n", dayClock(gap.Start, d.loc, d.start), gap.Start.Format("15:04:05"),
				clockOrEnd(gap.End, d.start), clock(gap.End.Sub(gap.Start)), position)
			continue
		}
		fmt.Fprintf(&b, "%s – %s  %s  at %s\n", gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start),
			clock(gap.End.Sub(gap.Start)), position)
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
		if position, ok := d.position(track.at); ok {
			where = position
		}
		if d.local() {
			fmt.Fprintf(&b, "%-22s  %s  %-12s  %s\n", dayClock(track.at, d.loc, d.start), track.at.Format("15:04:05"), where, track.title)
			continue
		}
		fmt.Fprintf(&b, "%s  %-12s  %s\n", track.at.Format("15:04:05"), where, track.title)
	}
	if len(d.hours) > 0 {
		b.WriteString("\nFILES (UTC start – end, recorded, file)\n")
		for _, l := range d.hours {
			fmt.Fprintf(&b, "%s – %s  %s  %s\n", l.Window[0].Format("15:04:05"), clockOrEnd(l.Window[1], d.start), clock(l.recorded()), l.File)
		}
	}
	if len(d.late) > 0 {
		b.WriteString("\nLATE ADDITIONS (audio recovered after the upload: UTC start – end, length, file and position)\n")
		for _, l := range d.late {
			for _, span := range l.Spans {
				fmt.Fprintf(&b, "%s – %s  %s  %s at %s\n", span.Start.Format("15:04:05"), clockOrEnd(span.End, d.start),
					clock(span.End.Sub(span.Start)), l.File, clock(l.positionBefore(span.Start)))
			}
		}
	}
	if len(d.extras) > 0 {
		b.WriteString("\nFURTHER FILES\n" + strings.Join(d.extras, "\n") + "\n")
	}
	b.WriteString(d.summaryNotes())
	b.WriteString(d.transcriptNotes())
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
					gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start), clock(gap.End.Sub(gap.Start)), html.EscapeString(d.gapPosition(gap)))
				continue
			}
			fmt.Fprintf(&b, "<li>%s – %s (%s), at %s in the file</li>", gap.Start.Format("15:04:05"), clockOrEnd(gap.End, d.start),
				clock(gap.End.Sub(gap.Start)), html.EscapeString(d.gapPosition(gap)))
		}
		b.WriteString("</ul>")
	}
	tail := fmt.Sprintf("<p>Complete list with positions in the file: %s. Archived by OASA.</p>", html.EscapeString(d.notesName))
	if len(d.extras) > 0 || len(d.late) > 0 {
		var names []string
		for _, l := range d.late {
			names = append(names, l.File)
		}
		names = append(names, d.extras...)
		tail = fmt.Sprintf("<p>Further files: %s.</p>", html.EscapeString(strings.Join(names, ", "))) + tail
	}
	if len(d.overlaps) > 0 {
		tail = fmt.Sprintf("<p>Parts of this day are also on Archive.org: %s.</p>", html.EscapeString(strings.Join(d.overlaps, ", "))) + tail
	}
	if d.progress != "" {
		tail = "<p>" + html.EscapeString(d.progress) + "</p>" + tail
	}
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
			if position, ok := d.position(track.at); ok {
				where = position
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

// completeDays marks uploading or updating days verified once every file
// (the latest revision of each name) is satisfied: Archive.org (when
// chosen) verified it, or it already was there, and every selected
// destination verified its copy. It then removes the rendered files if the
// rule asks for it, but only when every copy was
// verified with a checksum or by reading it back, and every skipped
// duplicate has the same MD5 on Archive.org. A failure of a day that was
// verified before only sets update_error.
func (s *Server) completeDays(ctx context.Context) error {
	latest := `f.status NOT IN ('superseded') AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id
		AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)`
	rows, err := s.DB.QueryContext(ctx, `SELECT d.station_id,d.day,d.status,d.late_until,r.delete_after_verify,r.delete_recordings,
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+`),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+`
			AND (f.item_id='' OR f.status IN ('verified','removed','local','skipped_duplicate','skipped'))),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+` AND f.status IN ('failed','conflict')),
		COALESCE((SELECT max(f.error) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+`
			AND f.status IN ('failed','conflict')),''),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+`
			AND f.status='skipped_duplicate' AND f.duplicate_md5=0),
		(SELECT count(*) FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND `+latest+` AND f.status='skipped'),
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
		WHERE d.status IN ('uploading','updating')`)
	if err != nil {
		return err
	}
	type result struct {
		station                                    int64
		day, status, lateUntil, failure, copyFail  string
		remove, recordings                         bool
		total, satisfied, failed                   int
		foreignDup, skipped                        int
		copies, copiesVerified, copiesFailed, weak int
	}
	var results []result
	for rows.Next() {
		var r result
		if err := rows.Scan(&r.station, &r.day, &r.status, &r.lateUntil, &r.remove, &r.recordings, &r.total, &r.satisfied, &r.failed, &r.failure,
			&r.foreignDup, &r.skipped, &r.copies, &r.copiesVerified, &r.copiesFailed, &r.weak, &r.copyFail); err != nil {
			rows.Close()
			return err
		}
		results = append(results, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	now := s.clock()
	for _, r := range results {
		switch {
		case r.total == 0:
		case r.failed > 0 || r.copiesFailed > 0:
			message := r.failure
			if r.failed == 0 {
				message = r.copyFail
			}
			if r.status == "updating" {
				// A later addition failed: the day stays verified, so
				// retention is not blocked.
				if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='verified',update_error=?,updated_at=?
					WHERE station_id=? AND day=?`, "A later addition could not be uploaded", now.Format(time.RFC3339Nano), r.station, r.day); err != nil {
					return err
				}
				continue
			}
			if err := s.setDayStatus(ctx, r.station, r.day, "failed", message); err != nil {
				return err
			}
		case r.satisfied == r.total && r.copiesVerified == r.copies:
			// Older revisions are superseded once the newest is verified. One that is
			// on Archive.org stays when the newer one was skipped or stayed on this
			// server: it is still the public file.
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='superseded',updated_at=?
				WHERE station_id=? AND day=? AND status IN ('verified','failed','staged','uncertain','pending','local') AND EXISTS (SELECT 1 FROM go_daily_archive_files n
				WHERE n.station_id=go_daily_archive_files.station_id AND n.day=go_daily_archive_files.day
				AND n.filename=go_daily_archive_files.filename AND n.revision>go_daily_archive_files.revision
				AND NOT (go_daily_archive_files.status='verified' AND (n.status='skipped' OR n.item_id='' AND go_daily_archive_files.item_id!='')))`,
				now.Format(time.RFC3339Nano), r.station, r.day); err != nil {
				return err
			}
			if _, err := s.verifyDayParts(ctx, r.station, r.day); err != nil {
				return err
			}
			if r.lateUntil == "" && s.ArchiveUpdates.Days > 0 {
				if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET late_until=? WHERE station_id=? AND day=?`,
					copyStamp(now.Add(time.Duration(s.ArchiveUpdates.Days)*24*time.Hour)), r.station, r.day); err != nil {
					return err
				}
			}
			if (r.weak > 0 || r.foreignDup > 0 || r.skipped > 0) && (r.remove || r.recordings) {
				// Size-only verification, or a duplicate on Archive.org with
				// different content or a skipped file, never allows deleting
				// anything.
				message := "Not deleted: a copy was verified by size only"
				if r.skipped > 0 {
					message = "Not deleted: not every file was uploaded to Archive.org"
				}
				if r.foreignDup > 0 {
					message = "Not deleted: the copy already on Archive.org has different content"
				}
				if err := s.setDayStatus(ctx, r.station, r.day, "verified", message); err != nil {
					return err
				}
				continue
			}
			if r.remove {
				if err := s.removeDayFiles(ctx, r.station, r.day); err != nil {
					return err
				}
			}
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='verified',error='',update_error='',updated_at=?
				WHERE station_id=? AND day=?`, now.Format(time.RFC3339Nano), r.station, r.day); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyDayParts marks the rendered parts of a completed day verified and
// returns their windows. Days rendered before parts existed give the day.
func (s *Server) verifyDayParts(ctx context.Context, station int64, day string) ([]timeRange, error) {
	parts, err := loadParts(ctx, s.DB, station, day)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		start, err := time.Parse(dayLayout, day)
		if err != nil {
			return nil, err
		}
		return []timeRange{{start, start.AddDate(0, 0, 1)}}, nil
	}
	var windows []timeRange
	for _, p := range parts {
		if p.Status != "rendered" {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='verified',updated_at=? WHERE station_id=? AND day=? AND part=?`,
			s.clock().Format(time.RFC3339Nano), station, day, p.Name); err != nil {
			return nil, err
		}
		windows = append(windows, p.Window)
	}
	return windows, nil
}

// removeDayFiles removes a day's local files that are stored elsewhere: on
// Archive.org, or, for files not meant for it, at a private destination with
// a strongly verified copy. Files that were sent nowhere stay.
func (s *Server) removeDayFiles(ctx context.Context, station int64, day string) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,path FROM go_daily_archive_files f WHERE station_id=? AND day=? AND (status='verified'
		OR status='local' AND item_id='' AND EXISTS (SELECT 1 FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.source_id=f.id
		AND u.status='verified' AND u.verify_grade IN ('checksum','download')))`, station, day)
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
	start, err := time.Parse(dayLayout, first)
	if err != nil {
		return time.Time{}, false, err
	}
	from, err := nextUnscheduledDay(ctx, q, station, start)
	if err != nil {
		return time.Time{}, false, err
	}
	var open sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT min(CASE WHEN status IN ('pending','rendering','failed','hourly') THEN day END)
		FROM go_daily_archive_days WHERE station_id=?`, station).Scan(&open); err != nil {
		return time.Time{}, false, err
	}
	if open.Valid && open.String < from.Format(dayLayout) {
		from, err = time.Parse(dayLayout, open.String)
		var status string
		if err == nil && q.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, open.String).
			Scan(&status) == nil && status == "hourly" {
			// An hourly day needs its recordings only from the first hour
			// that is not rendered yet.
			done := map[string]bool{}
			rows, qerr := q.QueryContext(ctx, `SELECT part FROM go_daily_archive_parts WHERE station_id=? AND day=? AND status IN ('rendered','verified','empty')`,
				station, open.String)
			if qerr != nil {
				return time.Time{}, false, qerr
			}
			for rows.Next() {
				var part string
				if rows.Scan(&part) == nil {
					done[part] = true
				}
			}
			if qerr := errors.Join(rows.Err(), rows.Close()); qerr != nil {
				return time.Time{}, false, qerr
			}
			hour := 0
			for hour < 24 && done[fmt.Sprintf("h%02d", hour)] {
				hour++
			}
			from = from.Add(time.Duration(hour) * time.Hour)
		}
	}
	return from, true, err
}

// dailyArchiveState is GET /api/daily-archive. Like /api/destinations and
// /api/uploads, it keeps the destinations' addresses and the error messages
// (hosts, paths, provider answers) for admins.
func (s *Server) dailyArchiveState(w http.ResponseWriter, r *http.Request, user User) {
	admin := user.Role == "admin"
	ctx := r.Context()
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	if rules == nil {
		rules = []dailyRule{}
	}
	// Days that need an administrator are listed whatever their age: a failed
	// or unfinished day keeps its station's recordings until it is settled.
	// A day whose files were all kept here has no item to link to.
	rows, err := s.DB.QueryContext(ctx, `SELECT d.station_id,s.name,d.day,d.status,d.error,
		CASE WHEN EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE f.station_id=d.station_id AND f.day=d.day AND f.item_id!=''
			AND f.status!='local' AND NOT (f.status='skipped' AND f.error=?)) THEN d.item_id ELSE '' END,d.recorded_seconds,
		d.gap_count,d.gap_seconds,d.update_error,d.overlaps FROM go_daily_archive_days d JOIN stations s ON s.id=d.station_id
		WHERE (d.station_id,d.day) IN (SELECT station_id,day FROM go_daily_archive_days ORDER BY day DESC,station_id LIMIT 100)
		OR (d.station_id,d.day) IN (SELECT station_id,day FROM go_daily_archive_days WHERE status IN ('failed','hourly') ORDER BY day,station_id LIMIT 400)
		ORDER BY d.day DESC,s.name`, archiveWithdrawnMessage)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	type dayFile struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		Part        string `json:"part"`
		Revision    int    `json:"revision"`
		Filename    string `json:"filename"`
		Size        int64  `json:"size_bytes"`
		Status      string `json:"status"`
		Error       string `json:"error,omitempty"`
		DuplicateOf string `json:"duplicate_of,omitempty"`
		// Copies are the file's private copies.
		Copies []dailyCopy `json:"copies"`
	}
	type dayPart struct {
		Part     string  `json:"part"`
		Status   string  `json:"status"`
		Recorded float64 `json:"recorded_seconds"`
		Gaps     int     `json:"gap_count"`
		Error    string  `json:"error"`
	}
	type dayMetadata struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		PublishedAt string `json:"published_at"`
		NextAttempt string `json:"next_attempt_at"`
	}
	type dayRow struct {
		StationID   int64        `json:"station_id"`
		Station     string       `json:"station"`
		Day         string       `json:"day"`
		Status      string       `json:"status"`
		Error       string       `json:"error,omitempty"`
		UpdateError string       `json:"update_error,omitempty"`
		ItemID      string       `json:"item_id,omitempty"`
		Overlaps    string       `json:"overlaps,omitempty"`
		Recorded    float64      `json:"recorded_seconds"`
		Gaps        int          `json:"gap_count"`
		GapTime     float64      `json:"gap_seconds"`
		Files       []dayFile    `json:"files"`
		Parts       []dayPart    `json:"parts,omitempty"`
		Metadata    *dayMetadata `json:"metadata"`
		// Title is the override or the generated item title; Uploaded is
		// true when a file is on Archive.org, RemoteDeletable when it can
		// be deleted there.
		Title           string `json:"title"`
		TitleOverride   bool   `json:"title_override"`
		Uploaded        bool   `json:"uploaded"`
		RemoteDeletable bool   `json:"remote_deletable"`
		// Unpublished is true when Retry uploads files that were kept local
		// because the Archive.org keys were missing (see unsentDayFile).
		Unpublished bool `json:"unpublished"`
	}
	var days []dayRow
	for rows.Next() {
		d := dayRow{Files: []dayFile{}}
		if err := rows.Scan(&d.StationID, &d.Station, &d.Day, &d.Status, &d.Error, &d.ItemID, &d.Recorded, &d.Gaps, &d.GapTime,
			&d.UpdateError, &d.Overlaps); err != nil {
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
		d := &days[i]
		copies, err := s.dayFileCopies(ctx, d.StationID, d.Day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		files, err := s.DB.QueryContext(ctx, `SELECT id,kind,part,revision,filename,size_bytes,status,error,duplicate_of FROM go_daily_archive_files f
			WHERE station_id=? AND day=? AND status!='superseded' AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n
			WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)
			ORDER BY kind,part,filename`, d.StationID, d.Day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		for files.Next() {
			var f dayFile
			if err := files.Scan(&f.ID, &f.Kind, &f.Part, &f.Revision, &f.Filename, &f.Size, &f.Status, &f.Error, &f.DuplicateOf); err == nil {
				f.Copies = copies[f.ID]
				if f.Copies == nil {
					f.Copies = []dailyCopy{}
				}
				d.Files = append(d.Files, f)
			}
		}
		files.Close()
		parts, err := loadParts(ctx, s.DB, d.StationID, d.Day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
			return
		}
		show := d.Status == "hourly"
		for _, p := range parts {
			show = show || p.Name != "day"
		}
		if show {
			for _, p := range parts {
				d.Parts = append(d.Parts, dayPart{Part: p.Name, Status: p.Status, Recorded: p.Layout.recorded().Seconds(), Gaps: len(p.Layout.Gaps),
					Error: p.Error})
			}
		}
		var m dayMetadata
		if err := s.DB.QueryRowContext(ctx, `SELECT status,error,published_at,next_attempt_at FROM go_daily_archive_metadata WHERE station_id=? AND day=?`,
			d.StationID, d.Day).Scan(&m.Status, &m.Error, &m.PublishedAt, &m.NextAttempt); err == nil {
			d.Metadata = &m
		}
		d.Title = dayTitleOverride(ctx, s.DB, d.StationID, d.Day)
		d.TitleOverride = d.Title != ""
		if d.Title == "" {
			d.Title = dayTitle(d.Station, d.Day)
		}
		var onArchive, deletable int
		_ = s.DB.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(status IN ('verified','removed')),0) FROM go_daily_archive_files
			WHERE station_id=? AND day=? AND item_id!='' AND md5!='' AND status IN ('verified','removed','remote_deleting','remote_deleted')`,
			d.StationID, d.Day).Scan(&onArchive, &deletable)
		d.Uploaded = onArchive > 0
		d.RemoteDeletable = deletable > 0 && s.ArchiveRemoteDelete
		if !admin {
			d.Error, d.UpdateError = "", ""
			for i := range d.Files {
				d.Files[i].Error = ""
				for j := range d.Files[i].Copies {
					d.Files[i].Copies[j].Error = ""
				}
			}
			for i := range d.Parts {
				d.Parts[i].Error = ""
			}
			if d.Metadata != nil {
				d.Metadata.Error = ""
			}
		}
		if s.Archive != nil {
			_ = s.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE station_id=? AND day=? AND `+unsentDayFile+`)`,
				d.StationID, d.Day).Scan(&d.Unpublished)
		} else if d.Error == "" && slices.ContainsFunc(d.Files, func(f dayFile) bool { return f.Status == "pending" }) {
			d.Error = "Archive.org is not configured"
		}
	}
	if days == nil {
		days = []dayRow{}
	}
	destinations := make([]map[string]any, 0, len(destinationNames))
	for _, name := range destinationNames {
		state := s.destinationState(name)
		entry := map[string]any{"name": name, "configured": state["configured"], "grade": state["grade"]}
		if admin {
			entry["label"] = state["label"]
		}
		destinations = append(destinations, entry)
	}
	var writes int
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_metadata_writes WHERE written_at>? AND outcome IN ('ok','nochange')`,
		copyStamp(s.clock().Add(-24*time.Hour))).Scan(&writes)
	jsonResponse(w, http.StatusOK, map[string]any{"archive_configured": s.Archive != nil,
		"grace_hours": s.dailyGrace().Hours(), "rules": rules, "days": days, "destinations": destinations,
		"update_days": s.ArchiveUpdates.Days, "metadata_limit": s.ArchiveUpdates.MetadataPerDay, "metadata_writes_24h": writes,
		"hour_grace_minutes": s.hourGrace().Minutes(), "archive_queue": s.archiveQueueState(ctx), "indexes": s.ArchiveIndexes,
		"remote_delete_enabled": s.ArchiveRemoteDelete, "share_link_hours": int(s.shareLength() / time.Hour)})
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
		Period            string   `json:"period"`
		UpdateMetadata    bool     `json:"update_metadata"`
		LateTranscripts   bool     `json:"late_transcripts"`
		LateAudio         bool     `json:"late_audio"`
		SkipPartial       bool     `json:"skip_partial"`
		UploadIndexes     *bool    `json:"upload_indexes"`
		UploadClips       bool     `json:"upload_clips"`
	}
	if decodeJSON(w, r, &request) != nil || request.StationID <= 0 || (request.Format != "auto" && request.Format != "flac" && request.Format != "original") {
		failure(w, http.StatusBadRequest, "Invalid daily archive settings")
		return
	}
	if _, err := time.Parse(dayLayout, request.FirstDay); err != nil {
		failure(w, http.StatusBadRequest, "Invalid first day")
		return
	}
	if request.Period == "" {
		request.Period = "day"
	}
	if request.Period != "day" && request.Period != "hour" {
		failure(w, http.StatusBadRequest, "Invalid daily archive settings")
		return
	}
	if request.Period == "hour" && !request.Upload {
		failure(w, http.StatusBadRequest, "Hourly uploads need Archive.org uploading")
		return
	}
	if !request.Upload {
		request.UpdateMetadata, request.LateTranscripts, request.LateAudio, request.SkipPartial = false, false, false, false
		request.UploadClips = false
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
		// Without keys nothing is sent, but a rule that uploads to the same items
		// already can still be changed. Otherwise it had to be saved without the
		// upload, which gives up the days that wait for the keys.
		usable := s.Archive != nil
		if !usable {
			if err := s.DB.QueryRowContext(r.Context(), `SELECT EXISTS (SELECT 1 FROM go_daily_archive_rules WHERE station_id=? AND upload=1 AND item_prefix=?)`,
				request.StationID, request.ItemPrefix).Scan(&usable); err != nil {
				failure(w, http.StatusInternalServerError, "The daily archive settings cannot be saved")
				return
			}
		}
		switch {
		case !usable:
			failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
			return
		case !itemPrefix.MatchString(request.ItemPrefix):
			failure(w, http.StatusBadRequest, invalidItemPrefixMessage)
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
	previousPeriod := "day"
	err := s.DB.QueryRowContext(r.Context(), `SELECT delete_after_verify,delete_recordings,period FROM go_daily_archive_rules WHERE station_id=?`,
		request.StationID).Scan(&hadDelete, &hadRecordings, &previousPeriod)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusInternalServerError, "The daily archive settings cannot be saved")
		return
	}
	// Switching an existing deletion rule to hourly uploads also requires
	// confirmation, even though source cleanup waits for the full day.
	if request.DeleteAfterVerify && !hadDelete || request.DeleteRecordings && !hadRecordings ||
		request.DeleteRecordings && request.Period == "hour" && previousPeriod != "hour" && err == nil {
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
		DeleteRecordings: request.DeleteRecordings, RightsConfirmedAt: confirmed, Destinations: request.Destinations, Period: request.Period,
		UpdateMetadata: request.UpdateMetadata, LateTranscripts: request.LateTranscripts, LateAudio: request.LateAudio,
		SkipPartial: request.SkipPartial, UploadIndexes: request.UploadIndexes == nil || *request.UploadIndexes,
		UploadClips: request.UploadClips}, s.clock())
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
	if rule.Period != "hour" || !rule.Upload {
		rule.Period = "day"
	}
	if !rule.Upload {
		rule.UpdateMetadata, rule.LateTranscripts, rule.LateAudio, rule.SkipPartial = false, false, false, false
		rule.UploadClips = false
	}
	return exec.ExecContext(ctx, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
		delete_after_verify,rights_confirmed_at,updated_at,delete_recordings,destinations,period,update_metadata,late_transcripts,late_audio,skip_partial,
		upload_indexes,upload_clips)
		SELECT id,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,? FROM stations WHERE id=?
		ON CONFLICT(station_id) DO UPDATE SET enabled=excluded.enabled,upload=excluded.upload,item_prefix=excluded.item_prefix,
		format=excluded.format,first_day=excluded.first_day,delete_after_verify=excluded.delete_after_verify,
		rights_confirmed_at=excluded.rights_confirmed_at,updated_at=excluded.updated_at,delete_recordings=excluded.delete_recordings,
		destinations=excluded.destinations,period=excluded.period,update_metadata=excluded.update_metadata,
		late_transcripts=excluded.late_transcripts,late_audio=excluded.late_audio,skip_partial=excluded.skip_partial,
		upload_indexes=excluded.upload_indexes,upload_clips=excluded.upload_clips`,
		rule.Enabled, rule.Upload, rule.ItemPrefix, rule.Format, rule.FirstDay, rule.DeleteAfterVerify,
		rule.RightsConfirmedAt, now.Format(time.RFC3339Nano), rule.DeleteRecordings, strings.Join(parseDestinationList(strings.Join(rule.Destinations, ",")), ","),
		rule.Period, rule.UpdateMetadata, rule.LateTranscripts, rule.LateAudio, rule.SkipPartial, rule.UploadIndexes, rule.UploadClips, rule.StationID)
}

func (s *Server) dailyDayAction(w http.ResponseWriter, r *http.Request, user User) {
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
	ctx, day := r.Context(), parts[1]
	now := s.clock()
	switch parts[2] {
	case "rename":
		s.dayRename(w, r, station, day, user)
		return
	case "delete":
		s.dayDelete(w, r, station, day, user)
		return
	case "retry":
		var busy int
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily'
			AND station_id=? AND day=? AND status IN ('uploading','deleting')`, station, day).Scan(&busy); err != nil {
			failure(w, http.StatusInternalServerError, "The day cannot be changed")
			return
		} else if busy > 0 {
			failure(w, http.StatusConflict, "A copy of this day is being uploaded or deleted; try again later")
			return
		}
		status, err := s.retryDay(ctx, station, day, now)
		if err != nil {
			log.Printf("daily archive retry: %v", err)
			failure(w, http.StatusInternalServerError, "The day cannot be changed")
			return
		}
		if status == "" {
			failure(w, http.StatusConflict, "The day cannot be changed in its current state")
			return
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": status})
		return
	case "refresh":
		queued, err := requestDayRefresh(ctx, s.DB, station, day, now)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The day cannot be changed")
			return
		}
		if !queued {
			failure(w, http.StatusConflict, "This day has not been uploaded to Archive.org")
			return
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": "queued"})
		return
	case "skip":
		var status string
		_ = s.DB.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&status)
		if status == "hourly" {
			// The remaining hours are given up; hours already uploaded stay.
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='empty',error='skipped',updated_at=?
				WHERE station_id=? AND day=? AND status IN ('pending','failed','detected')`, now.Format(time.RFC3339Nano), station, day); err != nil {
				failure(w, http.StatusInternalServerError, "The day cannot be changed")
				return
			}
			for hour := 0; hour < 24; hour++ {
				start, _ := time.Parse(dayLayout, day)
				from := start.Add(time.Duration(hour) * time.Hour)
				if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,error,created_at,updated_at)
					VALUES(?,?,?,?,?,'empty','skipped',?,?) ON CONFLICT DO NOTHING`, station, day, fmt.Sprintf("h%02d", hour),
					from.Format(time.RFC3339Nano), from.Add(time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
					failure(w, http.StatusInternalServerError, "The day cannot be changed")
					return
				}
			}
			jsonResponse(w, http.StatusAccepted, map[string]string{"status": "hourly"})
			return
		}
		result, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='skipped',error='',updated_at=?
			WHERE station_id=? AND day=? AND status IN ('pending','failed')`, now.Format(time.RFC3339Nano), station, day)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The day cannot be changed")
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			failure(w, http.StatusConflict, "The day cannot be changed in its current state")
			return
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": "skipped"})
		return
	}
	http.NotFound(w, r)
}

// sentDayFile are the states of day files that may be on Archive.org already.
const sentDayFile = `'verified','removed','superseded','skipped_duplicate','staged','uncertain'`

// unsentDayFile selects the files f of a rule that uploads to Archive.org
// which earlier versions kept local because the keys were missing.
const unsentDayFile = `(f.status='local' AND f.item_id!='' AND EXISTS (SELECT 1 FROM go_daily_archive_rules r
	WHERE r.station_id=f.station_id AND r.upload=1 AND r.rights_confirmed_at!=''))`

// retryDay resets what failed on a day and returns its new status, or ""
// when nothing can be retried. Verified files are never uploaded again: a
// full re-render happens only for days without any file already on
// Archive.org; otherwise failed files are queued again when their local
// copy is unchanged, failed parts are rendered again and failed metadata
// writes are tried again. The kept day file of a day whose Archive.org files
// were deleted is uploaded again. Files kept local because the Archive.org keys were
// missing are queued too, once the keys are set.
func (s *Server) retryDay(ctx context.Context, station int64, day string, now time.Time) (string, error) {
	if err := s.prepareDayRetry(ctx, station, day); err != nil {
		return "", err
	}
	return s.retryDayWith(ctx, s.DB, station, day, now)
}

// retryDayWith is retryDay on db, which may be a transaction, after
// prepareDayRetry.
func (s *Server) retryDayWith(ctx context.Context, db queryExecer, station int64, day string, now time.Time) (string, error) {
	var status, period string
	err := db.QueryRowContext(ctx, `SELECT d.status,COALESCE(r.period,'day') FROM go_daily_archive_days d
		LEFT JOIN go_daily_archive_rules r ON r.station_id=d.station_id WHERE d.station_id=? AND d.day=?`, station, day).Scan(&status, &period)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	stamp := now.Format(time.RFC3339Nano)
	deleted, whole := status == "deleted", false
	if deleted {
		// Nothing of the day is on Archive.org any more; removed files and older
		// revisions do not keep it from being archived again.
		if _, err := db.ExecContext(ctx, `DELETE FROM go_daily_archive_files WHERE station_id=? AND day=? AND status IN ('removed','superseded')`,
			station, day); err != nil {
			return "", err
		}
		// A day rendered as a whole before the rule changed to hourly uploads is
		// rendered so again.
		if err := db.QueryRowContext(ctx, `SELECT CASE WHEN EXISTS (SELECT 1 FROM go_daily_archive_parts WHERE station_id=? AND day=? AND part='day')
			THEN 'day' ELSE ? END`, station, day, period).Scan(&period); err != nil {
			return "", err
		}
		if period != "hour" {
			if whole, err = s.deletedDayKept(ctx, db, station, day); err != nil {
				return "", err
			}
		}
	}
	var kept int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE station_id=? AND day=?
		AND status IN (`+sentDayFile+`)`, station, day).Scan(&kept); err != nil {
		return "", err
	}
	if kept == 0 && period != "hour" && !whole && (status == "failed" || status == "empty" || status == "skipped" || status == "deleted") {
		_, err := db.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='pending',accept_missing=max(accept_missing,error=?),error='',updated_at=?
			WHERE station_id=? AND day=?`,
			msgRecordingsMissing, stamp, station, day)
		return "pending", err
	}
	if kept == 0 && whole {
		status = "uploading"
	}
	if kept == 0 && period == "hour" && (status == "failed" || status == "skipped" || deleted) {
		status = "hourly"
	}
	if status != "failed" && status != "verified" && status != "updating" && status != "uploading" && status != "hourly" && status != "local" {
		return "", nil
	}
	changed := 0
	rows, err := db.QueryContext(ctx, `SELECT id,path,sha256,size_bytes,part,kind,status='local' FROM go_daily_archive_files f
		WHERE station_id=? AND day=? AND (status='failed' OR ? AND status='remote_deleted' OR ? AND status='skipped' OR ? AND `+unsentDayFile+`)
		AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)`,
		station, day, deleted, whole, s.Archive != nil)
	if err != nil {
		return "", err
	}
	type failedFile struct{ id, path, sum, part, kind string }
	var failed []failedFile
	for rows.Next() {
		var f failedFile
		var size int64
		var unsent bool
		if err := rows.Scan(&f.id, &f.path, &f.sum, &size, &f.part, &f.kind, &unsent); err != nil {
			rows.Close()
			return "", err
		}
		if s.dayFileUnchanged(f.path, f.sum, size) {
			f.path = ""
		}
		if !unsent || f.path == "" {
			failed = append(failed, f)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", err
	}
	for _, f := range failed {
		if f.path == "" {
			if _, err := db.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='pending',attempts=0,next_attempt_at='',next_check_at='',
				staged_at='',error='',updated_at=? WHERE id=?`, stamp, f.id); err != nil {
				return "", err
			}
			changed++
			continue
		}
		// The local copy is gone or changed: an hour or late part is
		// rendered again from the recordings, and so is any file of a deleted
		// hourly day. A day that was rendered as a whole goes without a text that
		// prepareDayRetry could not make again.
		if f.kind == "audio" && f.part != "day" || deleted {
			if _, err := db.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='pending',error='',updated_at=? WHERE station_id=? AND day=? AND part=?
				AND NOT (? AND part='day')`,
				stamp, station, day, f.part, whole); err != nil {
				return "", err
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM go_daily_archive_files WHERE id=?`, f.id); err != nil {
				return "", err
			}
			changed++
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE go_daily_archive_days SET accept_missing=1 WHERE station_id=? AND day=? AND EXISTS (
		SELECT 1 FROM go_daily_archive_parts p WHERE p.station_id=go_daily_archive_days.station_id AND p.day=go_daily_archive_days.day
		AND p.status='failed' AND p.error=?)`, station, day, msgRecordingsMissing); err != nil {
		return "", err
	}
	if deleted {
		// An hour without a part is rendered.
		if _, err := db.ExecContext(ctx, `DELETE FROM go_daily_archive_parts AS p WHERE p.station_id=? AND p.day=? AND p.status!='empty'
			AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE f.station_id=p.station_id AND f.day=p.day AND f.part=p.part
				AND f.kind='audio')`, station, day); err != nil {
			return "", err
		}
		changed++
	}
	result, err := db.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status=CASE WHEN EXISTS (SELECT 1 FROM go_daily_archive_files f
		WHERE f.station_id=go_daily_archive_parts.station_id AND f.day=go_daily_archive_parts.day AND f.part=go_daily_archive_parts.part
		AND f.status='pending') THEN 'rendered' ELSE 'pending' END,error='',updated_at=? WHERE station_id=? AND day=? AND status='failed'`,
		stamp, station, day)
	if err != nil {
		return "", err
	}
	n, _ := result.RowsAffected()
	changed += int(n)
	result, err = db.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET status='pending',attempts=0,next_attempt_at='',error='',updated_at=?
		WHERE station_id=? AND day=? AND status='failed'`, stamp, station, day)
	if err != nil {
		return "", err
	}
	n, _ = result.RowsAffected()
	changed += int(n)
	if changed == 0 {
		// An hourly day can fail after its hours, while its notes are written:
		// it is finished again.
		result, err := db.ExecContext(ctx, `UPDATE go_daily_archive_days AS d SET status='hourly',error='',updated_at=?3
			WHERE d.station_id=?1 AND d.day=?2 AND d.status='failed'
			AND (SELECT count(*) FROM go_daily_archive_parts p WHERE p.station_id=?1 AND p.day=?2 AND p.part LIKE 'h%'
				AND p.status IN ('rendered','verified','empty'))=24
			AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE f.station_id=?1 AND f.day=?2 AND f.status IN ('failed','conflict'))
			AND NOT EXISTS (SELECT 1 FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.station_id=?1 AND u.day=?2
				AND u.status='failed')`, station, day, stamp)
		if err != nil {
			return "", err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return "", err
		}
		return "hourly", nil
	}
	var unfinished int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_parts WHERE station_id=? AND day=? AND part LIKE 'h%'
		AND status NOT IN ('rendered','verified','empty')`, station, day).Scan(&unfinished)
	var pendingFiles int
	_ = db.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE station_id=? AND day=? AND status='pending'`, station, day).Scan(&pendingFiles)
	next := status
	switch {
	case unfinished > 0 || status == "hourly":
		next = "hourly"
	case status == "verified" || status == "updating":
		next = "verified"
		if pendingFiles > 0 {
			next = "updating"
		}
	case pendingFiles > 0:
		next = "uploading"
	}
	_, err = db.ExecContext(ctx, `UPDATE go_daily_archive_days SET status=?,error='',update_error='',updated_at=? WHERE station_id=? AND day=?`,
		next, stamp, station, day)
	return next, err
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
func (s *Server) dailyUploadMetadata(title, description, day, station string) internetarchive.Metadata {
	subjects := s.ArchiveSubjects
	if subjects == nil {
		subjects = []string{"radio", "radio recording"}
	}
	return internetarchive.Metadata{Title: title, Description: description, Date: day,
		Subjects: append(slices.Clone(subjects), station)}
}

// dayStatuses are a rendered day's status and its files' status: a day
// waits ("uploading") for Archive.org, also while its keys are missing, and
// for every selected destination.
func dayStatuses(rule dailyRule) (string, string) {
	switch {
	case rule.Upload:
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
	// Part is the day part ("day" when empty); Revision counts versions of
	// the same filename (1 when 0); NoDerive skips Archive.org's derive
	// for every file but the last of an item.
	Part     string
	Revision int
	NoDerive bool
}

// insertDailyFile inserts a day file and queues one private copy per rule
// destination. A verified copy with the same content under the same name
// is reused; a different file never overwrites a verified copy and gets
// the name <base>.rN<ext> instead.
func insertDailyFile(ctx context.Context, tx *sql.Tx, f dailyFileRow, rule dailyRule, now time.Time) error {
	stamp := now.Format(time.RFC3339Nano)
	if f.Part == "" {
		f.Part = "day"
	}
	if f.Revision < 1 {
		f.Revision = 1
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,
		title,description,status,created_at,updated_at,part,revision,derive) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.StationID, f.Day, f.Kind, f.ItemID, f.Filename, f.Path, f.SHA256, f.Size, f.Title, f.Description, f.Status, stamp, stamp,
		f.Part, f.Revision, !f.NoDerive); err != nil {
		return err
	}
	for _, dest := range rule.Destinations {
		base := dailyRemoteKey(f.Slug, f.Day, f.Filename)
		for n := f.Revision; ; n++ {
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

// resolveDayFile settles a daily file in conflict with Archive.org: POST
// /api/daily-archive/files/{id}/resolve {"action":"revision"|"skip"}. A
// revision is uploaded under the name <base>.rN<ext>, so nothing on
// Archive.org is overwritten; a skipped file is not uploaded, and the day's
// recordings are then never deleted automatically.
func (s *Server) resolveDayFile(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/daily-archive/files/"), "/resolve")
	var request struct {
		Action string `json:"action"`
	}
	if decodeJSON(w, r, &request) != nil || request.Action != "revision" && request.Action != "skip" {
		failure(w, http.StatusBadRequest, "Invalid action")
		return
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The file cannot be changed")
		return
	}
	defer tx.Rollback()
	var station int64
	var day, filename, status string
	if err := tx.QueryRowContext(ctx, `SELECT station_id,day,filename,status FROM go_daily_archive_files WHERE id=?`, id).
		Scan(&station, &day, &filename, &status); err != nil {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	if status != "conflict" {
		failure(w, http.StatusConflict, "The file cannot be changed in its current state")
		return
	}
	now := s.clock()
	stamp := now.Format(time.RFC3339Nano)
	settled := func(err error, response map[string]string) {
		if err == nil {
			err = reopenDay(ctx, tx, id, now)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			failure(w, http.StatusInternalServerError, "The file cannot be changed")
			return
		}
		jsonResponse(w, http.StatusAccepted, response)
	}
	if request.Action == "skip" {
		_, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='skipped',error='Skipped by an administrator',updated_at=? WHERE id=?`,
			stamp, id)
		settled(err, map[string]string{"status": "skipped"})
		return
	}
	ext := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	for n := 2; n < 100; n++ {
		name := fmt.Sprintf("%s.r%d%s", base, n, ext)
		var used int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE station_id=? AND day=? AND filename=?`,
			station, day, name).Scan(&used); err != nil || used > 0 {
			continue
		}
		_, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_files SET filename=?,status='pending',attempts=0,next_attempt_at='',error='',
			updated_at=? WHERE id=? AND status='conflict'`, name, stamp, id)
		settled(err, map[string]string{"status": "pending", "filename": name})
		return
	}
	failure(w, http.StatusConflict, "The file cannot be changed in its current state")
}

// reopenDay lets completeDays judge a day again after one of its files was
// settled by hand: a failed hour or late part of the file goes back to
// rendered, a failed day to uploading and a verified one, where a later
// addition had failed, to updating.
func reopenDay(ctx context.Context, exec sqlExecer, fileID string, now time.Time) error {
	stamp := now.Format(time.RFC3339Nano)
	if _, err := exec.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='rendered',error='',updated_at=? WHERE status='failed'
		AND (station_id,day,part) IN (SELECT station_id,day,part FROM go_daily_archive_files WHERE id=? AND kind='audio')`, stamp, fileID); err != nil {
		return err
	}
	_, err := exec.ExecContext(ctx, `UPDATE go_daily_archive_days SET status=CASE status WHEN 'verified' THEN 'updating' ELSE 'uploading' END,
		error='',updated_at=? WHERE status IN ('failed','verified')
		AND (station_id,day) IN (SELECT station_id,day FROM go_daily_archive_files WHERE id=?)`, stamp, fileID)
	return err
}

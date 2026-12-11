package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
)

// Hourly uploads (rule period "hour"): every finished UTC hour is rendered
// as ITEM-hHH and uploaded into the day's item PREFIX-YYYYMMDD without
// derive; the notes (with derive) and one final description write follow
// at the end of the day.

func (s *Server) hourGrace() time.Duration {
	if s.ArchiveUpdates.HourGrace <= 0 {
		return 15 * time.Minute
	}
	return s.ArchiveUpdates.HourGrace
}

// scheduleHours creates the days of hourly rules as soon as their first
// hour can be rendered.
func (s *Server) scheduleHours(ctx context.Context) error {
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		return err
	}
	now := s.clock()
	for _, rule := range rules {
		if !rule.Enabled || rule.Period != "hour" || !rule.Upload {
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
		for day, n := first, 0; !day.Add(time.Hour+s.hourGrace()).After(now) && n < maxScheduledDays; day, n = day.AddDate(0, 0, 1), n+1 {
			stamp := now.Format(time.RFC3339Nano)
			item := rule.ItemPrefix + "-" + day.Format("20060102")
			if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at)
				VALUES(?,?,'hourly',?,?,?) ON CONFLICT(station_id,day) DO NOTHING`, rule.StationID, day.Format(dayLayout), item, stamp, stamp); err != nil {
				return err
			}
		}
	}
	return nil
}

// renderNextHour renders the oldest finished hour of an hourly day that
// has no part yet (or a pending one) and reports whether there was one.
func (s *Server) renderNextHour(ctx context.Context) (bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT d.station_id,d.day FROM go_daily_archive_days d
		JOIN go_daily_archive_rules r ON r.station_id=d.station_id AND r.enabled=1 AND r.period='hour'
		WHERE d.status='hourly' AND `+stationActive("d.station_id")+` ORDER BY d.day,d.station_id LIMIT 50`)
	if err != nil {
		return false, err
	}
	type candidate struct {
		station int64
		day     string
	}
	var days []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.station, &c.day); err != nil {
			rows.Close()
			return false, err
		}
		days = append(days, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	now := s.clock()
	for _, c := range days {
		start, err := time.Parse(dayLayout, c.day)
		if err != nil {
			continue
		}
		parts, err := loadParts(ctx, s.DB, c.station, c.day)
		if err != nil {
			return false, err
		}
		status := map[string]string{}
		for _, p := range parts {
			status[p.Name] = p.Status
		}
		for hour := 0; hour < 24; hour++ {
			name := fmt.Sprintf("h%02d", hour)
			from := start.Add(time.Duration(hour) * time.Hour)
			if from.Add(time.Hour + s.hourGrace()).After(now) {
				break
			}
			if st, ok := status[name]; ok && st != "pending" {
				continue
			}
			stamp := now.Format(time.RFC3339Nano)
			if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,created_at,updated_at)
				VALUES(?,?,?,?,?,'rendering',?,?) ON CONFLICT(station_id,day,part) DO UPDATE SET status='rendering',error='',updated_at=excluded.updated_at`,
				c.station, c.day, name, from.Format(time.RFC3339Nano), from.Add(time.Hour).Format(time.RFC3339Nano), stamp, stamp); err != nil {
				return false, err
			}
			if err := s.renderHour(ctx, c.station, c.day, hour); err != nil {
				if ctx.Err() != nil {
					return false, nil
				}
				log.Printf("daily archive: station %d day %s hour %02d: %v", c.station, c.day, hour, err)
				_, err = s.DB.ExecContext(context.Background(), `UPDATE go_daily_archive_parts SET status='failed',error=?,updated_at=?
					WHERE station_id=? AND day=? AND part=?`, dayFailure(err), s.clock().Format(time.RFC3339Nano), c.station, c.day, name)
				return true, err
			}
			return true, nil
		}
	}
	return false, nil
}

// dayTitleOverride is the title an admin set for a day, or "".
func dayTitleOverride(ctx context.Context, q rowQuerier, station int64, day string) string {
	var title string
	_ = q.QueryRowContext(ctx, `SELECT title_override FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&title)
	return title
}

// dayTitle is the item title of a day, at most 200 characters.
func dayTitle(name, day string) string {
	title := fmt.Sprintf("%s – %s (UTC)", name, day)
	if utf8.RuneCountInString(title) > 200 {
		title = string([]rune(title)[:200])
	}
	return title
}

func (s *Server) renderHour(ctx context.Context, station int64, day string, hour int) error {
	var name, slug, destinations string
	var rule dailyRule
	if err := s.DB.QueryRowContext(ctx, `SELECT s.name,s.slug,r.upload,r.item_prefix,r.format,r.destinations
		FROM stations s JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.id=?`, station).
		Scan(&name, &slug, &rule.Upload, &rule.ItemPrefix, &rule.Format, &destinations); err != nil {
		return err
	}
	rule.StationID, rule.Destinations = station, parseDestinationList(destinations)
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return err
	}
	from := start.Add(time.Duration(hour) * time.Hour)
	to := from.Add(time.Hour)
	part := fmt.Sprintf("h%02d", hour)
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return err
	}
	spans, gaps := archive.DaySpans(segments, from, to)
	now := s.clock()
	if len(spans) == 0 {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='empty',layout='',updated_at=? WHERE station_id=? AND day=? AND part=?`,
			now.Format(time.RFC3339Nano), station, day, part)
		return err
	}
	item := rule.ItemPrefix + "-" + start.Format("20060102")
	ext, err := archive.DayExtension(rule.Format, spans)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.Exports, "daily", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, item+"-"+part+ext)
	_ = os.Remove(path)
	release, err := s.materializeSpans(ctx, spans)
	if err != nil {
		return err
	}
	defer release()
	if _, err := archive.RenderDay(ctx, s.Recordings, path, rule.Format, spans, s.FFmpeg, s.FFprobe); err != nil {
		return err
	}
	var source string
	_ = s.DB.QueryRowContext(ctx, `SELECT codec||CASE WHEN bit_rate>0 THEN ' '||(bit_rate/1000)||' kbit/s' ELSE '' END||', '||decision
		FROM go_station_sources WHERE station_id=?`, station).Scan(&source)
	layout := newPartLayout(timeRange{from, to}, spans, gaps, rule.Format, ext, source, filepath.Base(path))
	if location, err := loadStationLocation(ctx, s.DB, station); err == nil && !location.empty() {
		layout.Location = &location
	}
	layout.Tags = s.tagArchiveFile(ctx, station, path, dayTitle(name, day), day)
	sum, size, err := fileDigest(path)
	if err != nil {
		return err
	}
	random, err := randomID(18)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	evidence := renderedLayoutEvidence{fileID: "day-" + random, sha256: sum, size: size}
	if err := saveProvenRenderedPart(ctx, tx, station, day, part, layout, now, evidence); err != nil {
		return err
	}
	// A re-rendered hour replaces its earlier, unverified file row.
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_daily_archive_files WHERE station_id=? AND day=? AND part=? AND kind='audio'
		AND status IN ('pending','failed','conflict')`, station, day, part); err != nil {
		return err
	}
	status := "local"
	if rule.Upload && s.Archive != nil {
		status = "pending"
	}
	if err := insertDailyFile(ctx, tx, dailyFileRow{ID: evidence.fileID, StationID: station, Slug: slug, Day: day, Kind: "audio", ItemID: item,
		Filename: filepath.Base(path), Path: path, SHA256: sum, Size: size, Title: dayTitle(name, day), Status: status, Part: part, NoDerive: true},
		rule, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET item_id=?,updated_at=? WHERE station_id=? AND day=?`,
		item, now.Format(time.RFC3339Nano), station, day); err != nil {
		return err
	}
	return tx.Commit()
}

// finishHourlyDays writes and queues the notes of hourly days whose 24
// hours are all done and whose end plus the daily grace has passed, and
// forces one final description write.
func (s *Server) finishHourlyDays(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT d.station_id,d.day,d.item_id FROM go_daily_archive_days d WHERE d.status='hourly'
		AND (SELECT count(*) FROM go_daily_archive_parts p WHERE p.station_id=d.station_id AND p.day=d.day AND p.part LIKE 'h%'
			AND p.status IN ('rendered','verified','empty'))=24`)
	if err != nil {
		return err
	}
	type day struct {
		station   int64
		day, item string
	}
	var days []day
	for rows.Next() {
		var d day
		if err := rows.Scan(&d.station, &d.day, &d.item); err != nil {
			rows.Close()
			return err
		}
		days = append(days, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	now := s.clock()
	for _, d := range days {
		start, err := time.Parse(dayLayout, d.day)
		if err != nil || start.AddDate(0, 0, 1).Add(s.dailyGrace()).After(now) {
			continue
		}
		if err := s.finishHourlyDay(ctx, d.station, d.day, d.item, now); err != nil {
			log.Printf("daily archive: finishing station %d day %s: %v", d.station, d.day, err)
			if err := s.setDayStatus(ctx, d.station, d.day, "failed", dayFailure(err)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) finishHourlyDay(ctx context.Context, station int64, day, item string, now time.Time) error {
	parts, err := loadParts(ctx, s.DB, station, day)
	if err != nil {
		return err
	}
	var recorded, missing float64
	var gaps, audio int
	for _, p := range parts {
		if !strings.HasPrefix(p.Name, "h") {
			continue
		}
		if p.Status == "empty" {
			missing += time.Hour.Seconds()
			gaps++
			continue
		}
		audio++
		recorded += p.Layout.recorded().Seconds()
		missing += p.Layout.missing().Seconds()
		gaps += len(p.Layout.Gaps)
	}
	if audio == 0 {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='empty',recorded_seconds=0,gap_count=1,gap_seconds=86400,updated_at=?
			WHERE station_id=? AND day=?`, now.Format(time.RFC3339Nano), station, day)
		return err
	}
	info, err := s.dayInfoFor(ctx, station, day, true)
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET recorded_seconds=?,gap_count=?,gap_seconds=? WHERE station_id=? AND day=?`,
		info.recorded.Seconds(), len(info.gaps), info.missing.Seconds(), station, day); err != nil {
		return err
	}
	if _, err := s.writeTextRevision(ctx, station, day, "notes", "day", item+"-notes.txt", []byte(info.notes())); err != nil {
		return err
	}
	if err := s.writeDayMetaRevisions(ctx, station, day, item, &info); err != nil {
		return err
	}
	if err := s.setDayStatus(ctx, station, day, "uploading", ""); err != nil {
		return err
	}
	// The interim description covered only the hours done so far.
	return s.syncDayMetadata(ctx, station, day, item, true)
}

// completeParts marks hour parts verified once their file is, removes the
// local file with delete_after_verify and the recordings of that hour with
// delete_recordings, but only once every private copy of the hour file was
// verified by checksum or download. A failed hour file makes the part
// failed, which keeps the day from finishing until it is retried.
func (s *Server) completeParts(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT p.station_id,p.day,p.part,p.window_start,p.window_end,f.id,f.status,f.error,
		r.delete_after_verify,r.delete_recordings,f.duplicate_md5,
		(SELECT count(*) FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.source_id=f.id AND u.status NOT IN ('superseded','deleted')),
		(SELECT count(*) FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.source_id=f.id AND u.status='verified'),
		(SELECT count(*) FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.source_id=f.id AND u.status='verified'
			AND u.verify_grade NOT IN ('checksum','download')),
		(SELECT count(*) FROM go_destination_uploads u WHERE u.source_kind='daily' AND u.source_id=f.id AND u.status='failed')
		FROM go_daily_archive_parts p
		JOIN go_daily_archive_days d ON d.station_id=p.station_id AND d.day=p.day
		JOIN go_daily_archive_rules r ON r.station_id=p.station_id
		JOIN go_daily_archive_files f ON f.station_id=p.station_id AND f.day=p.day AND f.part=p.part AND f.kind='audio'
		WHERE p.status='rendered' AND p.part LIKE 'h%' AND d.status IN ('hourly','uploading')
		AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)`)
	if err != nil {
		return err
	}
	type done struct {
		station                                    int64
		day, part, start, end, id, stat            string
		message                                    string
		remove, recordings, sameMD5                bool
		copies, copiesVerified, weak, copiesFailed int
	}
	var list []done
	for rows.Next() {
		var d done
		if err := rows.Scan(&d.station, &d.day, &d.part, &d.start, &d.end, &d.id, &d.stat, &d.message, &d.remove, &d.recordings, &d.sameMD5, &d.copies, &d.copiesVerified, &d.weak, &d.copiesFailed); err != nil {
			rows.Close()
			return err
		}
		list = append(list, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	now := s.clock().Format(time.RFC3339Nano)
	for _, d := range list {
		switch d.stat {
		case "failed", "conflict":
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='failed',error=?,updated_at=? WHERE station_id=? AND day=? AND part=?`,
				d.message, now, d.station, d.day, d.part); err != nil {
				return err
			}
		case "verified", "skipped_duplicate":
			if d.copiesFailed == 0 && d.copiesVerified < d.copies {
				// The private copies (S3, FTP) still read the local hour
				// file: wait for them before anything is deleted.
				continue
			}
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET status='verified',updated_at=? WHERE station_id=? AND day=? AND part=?`,
				now, d.station, d.day, d.part); err != nil {
				return err
			}
			if d.stat == "skipped_duplicate" && !d.sameMD5 {
				continue
			}
			if d.copiesFailed > 0 || d.weak > 0 {
				// A failed copy still needs the local file for its retry,
				// and size-only verification never allows deleting
				// anything; the day's completion decides about the rest.
				continue
			}
			if d.remove {
				if err := s.removeDayFile(ctx, d.id); err != nil {
					return err
				}
			}
			if d.recordings {
				start, _ := time.Parse(time.RFC3339Nano, d.start)
				end, _ := time.Parse(time.RFC3339Nano, d.end)
				if err := s.deleteVerifiedRecordings(ctx, d.station, timeRange{start, end}); err != nil {
					log.Printf("daily archive: deleting the recordings of station %d %s %s: %v", d.station, d.day, d.part, err)
				}
			}
		}
	}
	return nil
}

// removeDayFile removes one verified local day file.
func (s *Server) removeDayFile(ctx context.Context, id string) error {
	var stored string
	if err := s.DB.QueryRowContext(ctx, `SELECT path FROM go_daily_archive_files WHERE id=?`, id).Scan(&stored); err != nil {
		return err
	}
	if path, err := archive.SafePath(filepath.Join(s.Exports, "daily"), stored); err == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='removed',updated_at=? WHERE id=? AND status IN ('verified','local')`,
		s.clock().Format(time.RFC3339Nano), id)
	return err
}

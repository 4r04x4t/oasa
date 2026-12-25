package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

// Uploaded days are kept up to date on Archive.org: their title and
// description follow new titles, programmes, transcripts, later audio and
// the station name (detected by hash, written through the Metadata Write
// API with strict pacing), and later files are added to the day's item.

// ArchiveUpdatePolicy configures automatic updates of uploaded days. Its
// zero value turns them off.
type ArchiveUpdatePolicy struct {
	// Days is how long after the upload a day is kept up to date.
	Days int
	// MetadataPerDay is the rolling 24-hour cap of description writes; 0
	// means none.
	MetadataPerDay int
	// HourGrace is the delay after an hour ends before it is uploaded.
	HourGrace time.Duration
}

const (
	metadataMinGap   = 60 * time.Second
	metadataItemGap  = time.Hour
	metadataSettle   = 15 * time.Minute
	metadataMaxTries = 8
	updateScanEvery  = 10 * time.Minute
	lateMinimum      = 10 * time.Second
	lateStable       = 30 * time.Minute
	maxLateParts     = 20
)

var errLegacyHeld = errors.New(errLegacyLayout)

// metadataHash identifies the published part of the metadata.
func metadataHash(m internetarchive.Metadata) string {
	data, _ := json.Marshal(struct {
		Title, Description, Date string
		Subjects                 []string
	}{m.Title, m.Description, m.Date, m.Subjects})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// dayInfoFor rebuilds the dayInfo of an archived day from its stored parts.
// explicit uses the station's current location instead of the one stored
// at render time.
func (s *Server) dayInfoFor(ctx context.Context, station int64, day string, explicit bool) (dayInfo, error) {
	var name, slug, about, item, status, overlaps string
	if err := s.DB.QueryRowContext(ctx, `SELECT s.name,s.slug,COALESCE(s.description,''),d.item_id,d.status,d.overlaps FROM stations s
		JOIN go_daily_archive_days d ON d.station_id=s.id WHERE s.id=? AND d.day=?`, station, day).
		Scan(&name, &slug, &about, &item, &status, &overlaps); err != nil {
		return dayInfo{}, err
	}
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return dayInfo{}, err
	}
	parts, err := loadParts(ctx, s.DB, station, day)
	if err != nil {
		return dayInfo{}, err
	}
	if len(parts) == 0 {
		ok, err := s.backfillLegacyLayout(ctx, station, day)
		if err != nil {
			return dayInfo{}, err
		}
		if !ok {
			return dayInfo{}, errLegacyHeld
		}
		if parts, err = loadParts(ctx, s.DB, station, day); err != nil {
			return dayInfo{}, err
		}
	}
	end := start.AddDate(0, 0, 1)
	tracks, err := s.dayTracks(ctx, station, start, end)
	if err != nil {
		return dayInfo{}, err
	}
	zone, loc, err := loadStationZone(ctx, s.DB, station)
	if err != nil {
		return dayInfo{}, err
	}
	location, err := loadStationLocation(ctx, s.DB, station)
	if err != nil {
		return dayInfo{}, err
	}
	if !explicit {
		location = stationLocation{}
		for _, p := range parts {
			if p.Layout.Location != nil {
				location = *p.Layout.Location
				break
			}
		}
	}
	programmes, err := s.dayProgrammes(ctx, station, start, end)
	if err != nil {
		return dayInfo{}, err
	}
	if item == "" {
		item = slug + "-" + start.Format("20060102")
	}
	// The transcript and summary follow the same rules as at render time;
	// without a rule the notes are treated as public.
	upload := true
	if err := s.DB.QueryRowContext(ctx, `SELECT upload=1 FROM go_daily_archive_rules WHERE station_id=?`, station).Scan(&upload); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return dayInfo{}, err
	}
	transcript, err := s.notesTranscript(ctx, station, start, end, upload)
	if err != nil {
		return dayInfo{}, err
	}
	summary, err := s.notesSummary(ctx, station, day, upload)
	if err != nil {
		return dayInfo{}, err
	}
	info := dayInfo{station: name, about: about, day: day, start: start, tracks: tracks, notesName: item + "-notes.txt",
		zone: zone, loc: loc, location: location, programmes: programmes, transcript: transcript, summary: summary}.withParts(parts)
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT filename FROM go_daily_archive_files WHERE station_id=? AND day=?
		AND kind IN ('transcript','subtitles','summary','translation') AND status NOT IN ('superseded') ORDER BY filename`, station, day)
	if err != nil {
		return dayInfo{}, err
	}
	for rows.Next() {
		var filename string
		if rows.Scan(&filename) == nil {
			info.extras = append(info.extras, filename)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return dayInfo{}, err
	}
	if overlaps != "" {
		info.overlaps = strings.Fields(overlaps)
	}
	if status == "hourly" {
		done := 0
		for _, p := range parts {
			if strings.HasPrefix(p.Name, "h") && (p.Status == "rendered" || p.Status == "verified") {
				done++
			}
		}
		info.progress = fmt.Sprintf("Recording in progress: %d of 24 hours uploaded.", done)
	}
	return info, nil
}

// desiredDayMetadata is the metadata an uploaded day should have now, and
// its hash.
func (s *Server) desiredDayMetadata(ctx context.Context, station int64, day string) (internetarchive.Metadata, string, error) {
	return s.desiredMetadata(ctx, station, day, true)
}

func (s *Server) desiredMetadata(ctx context.Context, station int64, day string, explicit bool) (internetarchive.Metadata, string, error) {
	info, err := s.dayInfoFor(ctx, station, day, explicit)
	if err != nil {
		return internetarchive.Metadata{}, "", err
	}
	title := dayTitle(info.station, day)
	if override := dayTitleOverride(ctx, s.DB, station, day); override != "" {
		title = override
	}
	m := s.dailyUploadMetadata(title, info.description(), day, info.station)
	return m, metadataHash(m), nil
}

// notTakenDown is the SQL condition that a day d of go_daily_archive_days
// has no files that were deleted, or are being deleted, on Archive.org.
const notTakenDown = `NOT EXISTS (SELECT 1 FROM go_daily_archive_files t WHERE t.station_id=d.station_id AND t.day=d.day
		AND t.status IN ('remote_deleting','remote_deleted'))
	AND NOT EXISTS (SELECT 1 FROM go_manage_ops o WHERE o.kind='day-delete' AND o.station_id=d.station_id AND o.target=d.day
		AND o.status IN ('pending','running'))`

// takenDown reports whether a day's files were deleted, or are being
// deleted, on Archive.org. Nothing may be published for such a day until
// it is rendered again.
func (s *Server) takenDown(ctx context.Context, station int64, day string) (bool, error) {
	var taken bool
	err := s.DB.QueryRowContext(ctx, `SELECT NOT (`+notTakenDown+`) FROM go_daily_archive_days d WHERE d.station_id=? AND d.day=?`,
		station, day).Scan(&taken)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return taken, err
}

// requestDayRefresh records an explicit refresh of an uploaded day (UI
// Refresh, Telegram /refresh). It writes nothing when the day has no item.
func requestDayRefresh(ctx context.Context, exec sqlExecer, station int64, day string, now time.Time) (bool, error) {
	stamp := copyStamp(now)
	result, err := exec.ExecContext(ctx, `INSERT INTO go_daily_archive_metadata(station_id,day,item_id,status,forced,refresh_requested_at,updated_at)
		SELECT station_id,day,item_id,'init',1,?,? FROM go_daily_archive_days d WHERE station_id=? AND day=? AND item_id!=''
		AND status IN ('verified','updating','uploading','hourly') AND `+notTakenDown+`
		ON CONFLICT(station_id,day) DO UPDATE SET refresh_requested_at=excluded.refresh_requested_at,forced=1,updated_at=excluded.updated_at`,
		stamp, now.Format(time.RFC3339Nano), station, day)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// maybeScanDailyUpdates runs the detection at most every 10 minutes, or
// at once when a refresh was requested.
func (s *Server) maybeScanDailyUpdates(ctx context.Context) error {
	if s.Archive == nil {
		return nil
	}
	var requested int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_metadata WHERE refresh_requested_at!=''`).Scan(&requested); err != nil {
		return err
	}
	now := s.clock()
	s.archiveState.mu.Lock()
	due := now.Sub(s.archiveState.lastUpdateScan) >= updateScanEvery
	if due {
		s.archiveState.lastUpdateScan = now
	}
	s.archiveState.mu.Unlock()
	if requested == 0 && (!due || s.ArchiveUpdates.Days <= 0) {
		return nil
	}
	return s.scanDailyUpdates(ctx, requested > 0 && !due)
}

// dayWithheld is the SQL predicate that nothing of day d was or will be
// published: its audio (the title log of a titles-only day) was skipped, for
// example because uploading was turned off meanwhile, or is only kept here.
// Later additions to such a day stay here too: they would create a public
// item without the audio.
const dayWithheld = `EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE ` + dayMainFile + `) AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files f
	WHERE ` + dayMainFile + ` AND f.item_id!='' AND f.status NOT IN ('skipped','local'))`

const dayMainFile = `f.station_id=d.station_id AND f.day=d.day AND (f.kind='audio' OR f.kind='notes' AND f.filename LIKE '%-titles.txt')`

// scanDailyUpdates detects changes of recent uploaded days and carries out
// refresh requests. With onlyRequested, only days with such a request are
// looked at. A request is also carried out for a station that no longer
// uploads, but only for the title and description: no file is added to the
// item, and no revision that stays local replaces an uploaded file's record.
func (s *Server) scanDailyUpdates(ctx context.Context, onlyRequested bool) error {
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		return err
	}
	now := s.clock()
	oldest := utcMidnight(now).AddDate(0, 0, -s.ArchiveUpdates.Days).Format(dayLayout)
	for _, rule := range rules {
		rows, err := s.DB.QueryContext(ctx, `SELECT d.day,d.item_id,d.status,COALESCE(m.refresh_requested_at,''),`+dayWithheld+` FROM go_daily_archive_days d
			LEFT JOIN go_daily_archive_metadata m ON m.station_id=d.station_id AND m.day=d.day
			WHERE d.station_id=? AND ((d.item_id!='' AND d.status IN ('verified','updating','uploading','hourly')) OR d.status='empty')
			AND (d.day>=? OR COALESCE(m.refresh_requested_at,'')!='') ORDER BY d.day DESC LIMIT 400`, rule.StationID, oldest)
		if err != nil {
			return err
		}
		type day struct {
			day, item, status, requested string
			withheld                     bool
		}
		var days []day
		for rows.Next() {
			var d day
			if err := rows.Scan(&d.day, &d.item, &d.status, &d.requested, &d.withheld); err != nil {
				rows.Close()
				return err
			}
			if rule.Upload && !onlyRequested || d.requested != "" {
				days = append(days, d)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(days) == 0 {
			continue
		}
		if !rule.Upload {
			rule.LateTranscripts, rule.LateAudio = false, false
		}
		var segments []archive.Segment
		if rule.LateAudio && s.ArchiveUpdates.Days > 0 {
			if segments, err = archive.Segments(ctx, s.DB, rule.StationID); err != nil {
				return err
			}
		}
		for _, d := range days {
			if ctx.Err() != nil {
				return nil
			}
			if d.status == "empty" {
				if rule.LateAudio && len(segments) > 0 && d.day >= oldest && d.item == "" {
					start, _ := time.Parse(dayLayout, d.day)
					if spans, _ := archive.DaySpans(segments, start, start.AddDate(0, 0, 1)); len(spans) > 0 {
						if err := s.setDayStatus(ctx, rule.StationID, d.day, "pending", ""); err != nil {
							return err
						}
					}
				}
				continue
			}
			if taken, err := s.takenDown(ctx, rule.StationID, d.day); err != nil {
				return err
			} else if taken {
				continue
			}
			forced := d.requested != ""
			if s.ArchiveUpdates.Days > 0 || forced {
				if rule.LateTranscripts && d.status != "hourly" {
					if err := s.scanLateTranscripts(ctx, rule, d.day); err != nil {
						log.Printf("daily archive: transcripts of station %d day %s: %v", rule.StationID, d.day, err)
					}
				}
				if rule.LateAudio && (d.status == "verified" || d.status == "updating") {
					if err := s.scanLateAudio(ctx, rule, d.day, segments); err != nil {
						log.Printf("daily archive: later audio of station %d day %s: %v", rule.StationID, d.day, err)
					}
				}
			}
			if rule.Upload && (rule.UpdateMetadata || forced) && d.status != "hourly" {
				if err := s.reviseDayMetaFiles(ctx, rule, d.day); err != nil {
					log.Printf("daily archive: metadata files of station %d day %s: %v", rule.StationID, d.day, err)
				}
			}
			if rule.UpdateMetadata && !d.withheld || forced {
				if err := s.syncDayMetadata(ctx, rule.StationID, d.day, d.item, forced); err != nil {
					log.Printf("daily archive: description of station %d day %s: %v", rule.StationID, d.day, err)
				}
			}
			if forced {
				if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET refresh_requested_at='' WHERE station_id=? AND day=?`,
					rule.StationID, d.day); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// syncDayMetadata records the desired metadata of a day. A new row starts
// in "init" (one GET resolves what is published); a forced sync checks the
// item again and then writes without the settle time and item gap.
func (s *Server) syncDayMetadata(ctx context.Context, station int64, day, item string, forced bool) error {
	now := s.clock()
	stamp := now.Format(time.RFC3339Nano)
	desired, hash, err := s.desiredMetadata(ctx, station, day, forced)
	if errors.Is(err, errLegacyHeld) {
		_, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_metadata(station_id,day,item_id,status,error,updated_at) VALUES(?,?,?,'held',?,?)
			ON CONFLICT(station_id,day) DO UPDATE SET status='held',error=excluded.error,forced=0,updated_at=excluded.updated_at`,
			station, day, item, errLegacyLayout, stamp)
		return err
	}
	if err != nil {
		return err
	}
	data, err := json.Marshal(desired)
	if err != nil {
		return err
	}
	var status, current, published string
	err = s.DB.QueryRowContext(ctx, `SELECT status,desired_sha256,published_sha256 FROM go_daily_archive_metadata WHERE station_id=? AND day=?`,
		station, day).Scan(&status, &current, &published)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.DB.ExecContext(ctx, `INSERT INTO go_daily_archive_metadata(station_id,day,item_id,desired_json,desired_sha256,desired_at,status,forced,updated_at)
			VALUES(?,?,?,?,?,?,'init',?,?)`, station, day, item, string(data), hash, copyStamp(now), forced, stamp)
		return err
	}
	if err != nil {
		return err
	}
	next := status
	switch {
	case forced:
		next = "init"
	case status == "init":
	case hash == published && status != "writing":
		next = "current"
	case hash != current && status != "writing":
		next = "pending"
	}
	if hash == current && !forced && next == status {
		return nil
	}
	desiredAt := "desired_at"
	if hash != current {
		desiredAt = "?"
	}
	args := []any{string(data), hash}
	if hash != current {
		args = append(args, copyStamp(now))
	}
	args = append(args, next, forced, stamp, station, day)
	_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET desired_json=?,desired_sha256=?,desired_at=`+desiredAt+`,
		status=?,forced=max(forced,?),attempts=0,next_attempt_at='',error='',updated_at=? WHERE station_id=? AND day=?`, args...)
	return err
}

// metadataBudget reports whether a description write is allowed now.
func (s *Server) metadataBudget(ctx context.Context, now time.Time) (bool, error) {
	if s.ArchiveUpdates.MetadataPerDay <= 0 {
		return false, nil
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_metadata_writes WHERE written_at>?`,
		copyStamp(now.Add(-24*time.Hour))).Scan(&count); err != nil {
		return false, err
	}
	s.archiveState.mu.Lock()
	last := s.archiveState.lastMetadataWrite
	s.archiveState.mu.Unlock()
	return count < s.ArchiveUpdates.MetadataPerDay && now.Sub(last) >= metadataMinGap, nil
}

// dayAudioSent is the SQL predicate that audio of m's day was sent to
// Archive.org or was found there. Until then nobody has compared the day
// with what its item may already hold, and its description waits.
const dayAudioSent = `EXISTS (SELECT 1 FROM go_daily_archive_files v WHERE v.station_id=m.station_id AND v.day=m.day AND v.kind='audio'
	AND v.item_id!='' AND v.status IN ('staged','uncertain','verified','removed','skipped_duplicate'))`

// foreignDayAudio is the SQL predicate that the Archive.org item of m holds
// other audio than this database rendered for the day, for example a more
// complete day uploaded after the backup it was restored from: a file is in
// conflict, or none was sent because it was skipped, is only kept here or was
// deleted here before (it has no item then). The item's description belongs
// to that audio and is left alone; the update waits.
const foreignDayAudio = `EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE f.station_id=m.station_id AND f.day=m.day AND f.kind='audio'
	AND (f.status='conflict' OR (f.status IN ('skipped','local') OR f.item_id='') AND NOT ` + dayAudioSent + `))`

const foreignAudioMessage = "The item on Archive.org holds other audio than this server's day, so its description is not changed"

// processArchiveMetadata does at most one Archive.org metadata action: the
// initial read of a day's item, or one paced description write.
func (s *Server) processArchiveMetadata(ctx context.Context) error {
	if s.Archive == nil {
		return nil
	}
	if paused, _ := s.archivePaused(ctx); paused {
		return nil
	}
	now := s.clock()
	stamp, nowText := copyStamp(now), now.Format(time.RFC3339Nano)
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_archive_metadata_writes WHERE written_at<?`, copyStamp(now.Add(-7*24*time.Hour))); err != nil {
		return err
	}
	var station int64
	var day, item, desired, dayStatus string
	err := s.DB.QueryRowContext(ctx, `SELECT m.station_id,m.day,m.item_id,m.desired_sha256,d.status FROM go_daily_archive_metadata m
		JOIN go_daily_archive_days d ON d.station_id=m.station_id AND d.day=m.day
		WHERE m.status='init' AND m.desired_sha256!='' AND m.next_attempt_at<=? ORDER BY m.forced DESC,m.day DESC LIMIT 1`, stamp).
		Scan(&station, &day, &item, &desired, &dayStatus)
	if err == nil {
		remote, err := s.Archive.ItemMetadata(ctx, item)
		var retry *internetarchive.RetryError
		switch {
		case errors.As(err, &retry):
			_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET next_attempt_at=?,updated_at=? WHERE station_id=? AND day=?`,
				copyStamp(now.Add(max(retry.After, time.Minute))), nowText, station, day)
			return err
		case err != nil:
			_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET next_attempt_at=?,updated_at=? WHERE station_id=? AND day=?`,
				copyStamp(now.Add(10*time.Minute)), nowText, station, day)
			return err
		case !remote.Exists || remote.Pending:
			if dayStatus == "verified" && !remote.Exists {
				_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET status='failed',error=?,updated_at=? WHERE station_id=? AND day=?`,
					"The Archive.org item does not exist", nowText, station, day)
				return err
			}
			_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET next_attempt_at=?,updated_at=? WHERE station_id=? AND day=?`,
				copyStamp(now.Add(10*time.Minute)), nowText, station, day)
			return err
		}
		published := metadataHash(remote.Metadata)
		status := "pending"
		if published == desired {
			status = "current"
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET published_sha256=?,status=?,forced=CASE WHEN ?='current' THEN 0 ELSE forced END,
			updated_at=? WHERE station_id=? AND day=? AND status='init'`, published, status, status, nowText, station, day)
		return err
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.ArchiveUpdates.MetadataPerDay <= 0 {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET status='held',error=?,updated_at=? WHERE status='pending'`,
			"Description updates are turned off (OASA_ARCHIVE_METADATA_LIMIT is 0)", nowText)
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata AS m SET error=CASE WHEN error=?1 THEN '' ELSE ?1 END,updated_at=?2
		WHERE status='pending' AND (error=?1)!=(`+foreignDayAudio+`)`, foreignAudioMessage, nowText); err != nil {
		return err
	}
	if ok, err := s.metadataBudget(ctx, now); err != nil || !ok {
		return err
	}
	spacing := ""
	if s.ArchivePacing.ItemSpacing > 0 {
		spacing = copyStamp(now.Add(-s.ArchivePacing.ItemSpacing))
	}
	var desiredJSON string
	var forced bool
	var attempts int
	err = s.DB.QueryRowContext(ctx, `SELECT station_id,day,item_id,desired_json,desired_sha256,forced,attempts FROM go_daily_archive_metadata m
		WHERE status='pending' AND next_attempt_at<=? AND desired_json!='' AND (forced=1 OR (desired_at<=? AND NOT EXISTS (
			SELECT 1 FROM go_archive_metadata_writes w WHERE w.item_id=m.item_id AND w.outcome IN ('ok','nochange') AND w.written_at>?)))
		AND (?='' OR item_id NOT IN (SELECT item_id FROM go_archive_puts WHERE sent_at>?)) AND `+dayAudioSent+` AND NOT `+foreignDayAudio+`
		ORDER BY forced DESC,desired_at,day DESC LIMIT 1`,
		stamp, copyStamp(now.Add(-metadataSettle)), copyStamp(now.Add(-metadataItemGap)), spacing, spacing).
		Scan(&station, &day, &item, &desiredJSON, &desired, &forced, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var m internetarchive.Metadata
	if err := json.Unmarshal([]byte(desiredJSON), &m); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_metadata SET status='writing',updated_at=? WHERE station_id=? AND day=?`,
		nowText, station, day); err != nil {
		return err
	}
	task, writeErr := s.Archive.UpdateMetadata(ctx, item, m)
	done := context.Background()
	after := s.clock()
	s.archiveState.mu.Lock()
	s.archiveState.lastMetadataWrite = after
	s.archiveState.mu.Unlock()
	outcome := "ok"
	var retry *internetarchive.RetryError
	var rejected *internetarchive.RejectedError
	switch {
	case writeErr == nil && task == "":
		outcome = "nochange"
	case writeErr == nil:
	case errors.Is(writeErr, internetarchive.ErrAuth), errors.Is(writeErr, internetarchive.ErrForbidden), errors.Is(writeErr, internetarchive.ErrItemMissing), errors.As(writeErr, &rejected):
		outcome = "failed"
	default:
		outcome = "retry"
	}
	if _, err := s.DB.ExecContext(done, `INSERT INTO go_archive_metadata_writes(item_id,sha256,written_at,outcome) VALUES(?,?,?,?)`,
		item, desired, copyStamp(after), outcome); err != nil {
		return err
	}
	afterText := after.Format(time.RFC3339Nano)
	switch {
	case writeErr == nil:
		_, err = s.DB.ExecContext(done, `UPDATE go_daily_archive_metadata SET published_sha256=?,published_at=?,task_id=?,
			status=CASE WHEN desired_sha256=? THEN 'current' ELSE 'pending' END,forced=0,attempts=0,next_attempt_at='',error='',updated_at=?
			WHERE station_id=? AND day=?`, desired, copyStamp(after), task, desired, afterText, station, day)
		return err
	case errors.Is(writeErr, internetarchive.ErrAuth):
		if _, err := s.DB.ExecContext(done, `UPDATE go_daily_archive_metadata SET status='pending',error=?,updated_at=? WHERE station_id=? AND day=?`,
			"Archive.org rejected the keys; the queue is paused", afterText, station, day); err != nil {
			return err
		}
		return s.pauseArchiveQueue(done, "auth")
	case errors.Is(writeErr, internetarchive.ErrForbidden), errors.Is(writeErr, internetarchive.ErrItemMissing), errors.As(writeErr, &rejected):
		message := "The Archive.org item does not exist"
		if rejected != nil {
			message = fmt.Sprintf("Archive.org rejected the description update (HTTP %d)", rejected.Status)
		} else if errors.Is(writeErr, internetarchive.ErrForbidden) {
			message = archiveForbiddenMessage
		}
		_, err = s.DB.ExecContext(done, `UPDATE go_daily_archive_metadata SET status='failed',error=?,updated_at=? WHERE station_id=? AND day=?`,
			message, afterText, station, day)
		return err
	}
	attempts++
	wait := time.Duration(1<<min(attempts, 9)) * time.Minute
	if errors.As(writeErr, &retry) && retry.After > wait {
		wait = retry.After
	}
	if wait > 6*time.Hour {
		wait = 6 * time.Hour
	}
	status, message := "pending", "The description update is waiting to be tried again"
	if attempts >= metadataMaxTries {
		status, message = "failed", "The description update failed after several attempts"
	}
	log.Printf("Archive.org metadata of %s: %v", item, writeErr)
	_, err = s.DB.ExecContext(done, `UPDATE go_daily_archive_metadata SET status=?,attempts=?,next_attempt_at=?,error=?,updated_at=? WHERE station_id=? AND day=?`,
		status, attempts, copyStamp(after.Add(wait)), message, afterText, station, day)
	return err
}

// writeTextRevision stores a text file of a day (notes, transcript,
// subtitles) as a new revision when its content differs from the latest
// one, and queues it for the day's item. Revision N >= 2 keeps the same
// published name and is uploaded keeping the old version.
func (s *Server) writeTextRevision(ctx context.Context, station int64, day, kind, part, filename string, body []byte) (bool, error) {
	return s.writeDayFileRevision(ctx, station, day, kind, part, filename, body, true)
}

// writeDayFileRevision is writeTextRevision; without publish the file is
// kept locally only (no item, no destination copies, the day's status is
// unchanged).
func (s *Server) writeDayFileRevision(ctx context.Context, station int64, day, kind, part, filename string, body []byte, publish bool) (bool, error) {
	s.revisionMu.Lock()
	defer s.revisionMu.Unlock()
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	var latest int
	var latestSum string
	err := s.DB.QueryRowContext(ctx, `SELECT revision,sha256 FROM go_daily_archive_files WHERE station_id=? AND day=? AND filename=?
		ORDER BY revision DESC LIMIT 1`, station, day, filename).Scan(&latest, &latestSum)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if latestSum == digest {
		return false, nil
	}
	var slug, name, item, destinations string
	var rule dailyRule
	if err := s.DB.QueryRowContext(ctx, `SELECT s.slug,s.name,d.item_id,r.upload=1 AND NOT (`+dayWithheld+`),r.destinations FROM stations s
		JOIN go_daily_archive_days d ON d.station_id=s.id JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.id=? AND d.day=?`,
		station, day).Scan(&slug, &name, &item, &rule.Upload, &destinations); err != nil {
		return false, err
	}
	rule.StationID, rule.Destinations = station, parseDestinationList(destinations)
	if !publish {
		item, rule.Upload, rule.Destinations = "", false, nil
	} else if !rule.Upload {
		item = ""
	}
	revision := latest + 1
	local := filename
	if revision > 1 {
		ext := filepath.Ext(filename)
		local = fmt.Sprintf("%s.r%d%s", strings.TrimSuffix(filename, ext), revision, ext)
	}
	dir := filepath.Join(s.Exports, "daily", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	path := filepath.Join(dir, local)
	_ = os.Remove(path)
	if err := writeSynced(path, body); err != nil {
		return false, err
	}
	random, err := randomID(18)
	if err != nil {
		return false, err
	}
	status := "local"
	if item != "" && rule.Upload {
		status = "pending"
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := insertDailyFile(ctx, tx, dailyFileRow{ID: "day-" + random, StationID: station, Slug: slug, Day: day, Kind: kind, ItemID: item,
		Filename: filename, Path: path, SHA256: digest, Size: int64(len(body)), Title: dayTitle(name, day), Status: status, Part: part,
		Revision: revision, NoDerive: kind != "notes"}, rule, s.clock()); err != nil {
		return false, err
	}
	if !publish {
		return true, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='updating',updated_at=? WHERE station_id=? AND day=? AND status='verified'`,
		s.clock().Format(time.RFC3339Nano), station, day); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// reviseNotes writes a new notes revision when the rebuilt notes differ.
func (s *Server) reviseNotes(ctx context.Context, station int64, day string) (bool, error) {
	info, err := s.dayInfoFor(ctx, station, day, false)
	if err != nil {
		return false, err
	}
	return s.writeTextRevision(ctx, station, day, "notes", "day", info.notesName, []byte(info.notes()))
}

// transcriptLine is one recognised line of a day.
type transcriptLine struct {
	start, end time.Time
	text       string
}

// dayTranscript merges the completed transcripts overlapping a day; where
// jobs overlap, the latest one wins.
func (s *Server) dayTranscript(ctx context.Context, station int64, start, end time.Time) ([]transcriptLine, error) {
	// The text bounds are a superset, as in coveredByJobs.
	rows, err := s.DB.QueryContext(ctx, `SELECT id,start_time,end_time FROM go_transcript_jobs WHERE station_id=? AND status='completed'
		AND start_time<? AND end_time>?
		ORDER BY created_at DESC,id DESC`, station, end.Add(time.Second).UTC().Truncate(time.Second).Format(time.RFC3339),
		start.Add(-time.Second).UTC().Truncate(time.Second).Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	type job struct {
		id    string
		cover timeRange
	}
	var jobs []job
	for rows.Next() {
		var j job
		var from, to string
		if err := rows.Scan(&j.id, &from, &to); err != nil {
			rows.Close()
			return nil, err
		}
		a, okA := parseStoredTime(from)
		b, okB := parseStoredTime(to)
		if okA && okB && a.Before(end) && b.After(start) {
			j.cover = timeRange{a, b}
			jobs = append(jobs, j)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var taken []timeRange
	var lines []transcriptLine
	for _, j := range jobs {
		rows, err := s.DB.QueryContext(ctx, `SELECT start_epoch,end_epoch,text FROM go_transcript_lines WHERE job_id=? ORDER BY seq LIMIT 20000`, j.id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a, b float64
			var text string
			if err := rows.Scan(&a, &b, &text); err != nil {
				rows.Close()
				return nil, err
			}
			line := transcriptLine{time.Unix(0, int64(a*1e9)).UTC(), time.Unix(0, int64(b*1e9)).UTC(), strings.Join(strings.Fields(text), " ")}
			if line.text == "" || line.start.Before(start) || !line.start.Before(end) {
				continue
			}
			overlapped := false
			for _, t := range taken {
				if !line.start.Before(t.start) && line.start.Before(t.end) {
					overlapped = true
				}
			}
			if !overlapped {
				lines = append(lines, line)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		taken = append(taken, j.cover)
	}
	sort.SliceStable(lines, func(i, k int) bool { return lines[i].start.Before(lines[k].start) })
	return lines, nil
}

func srtClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d,%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}

// scanLateTranscripts adds the day's transcript (text plus one SRT per
// audio file, positions from the stored layouts) to the item when it
// changed. Lines in gaps are left out and counted. A rule that publishes on
// Archive.org adds them only with the stored rights confirmation
// (transcriptUploadAllowed), like the transcript in the day's notes.
func (s *Server) scanLateTranscripts(ctx context.Context, rule dailyRule, day string) error {
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return err
	}
	if rule.Upload {
		if allowed, err := transcriptUploadAllowed(ctx, s.DB, rule.StationID); err != nil || !allowed {
			return err
		}
	}
	lines, err := s.dayTranscript(ctx, rule.StationID, start, start.AddDate(0, 0, 1))
	if err != nil || len(lines) == 0 {
		return err
	}
	info, err := s.dayInfoFor(ctx, rule.StationID, day, false)
	if err != nil {
		return err
	}
	files := map[string][]partLayout{}
	var order []partLayout
	if len(info.hours) == 0 && len(info.spans) > 0 {
		var main partLayout
		parts, _ := loadParts(ctx, s.DB, rule.StationID, day)
		for _, p := range parts {
			if p.Name == "day" {
				main = p.Layout
			}
		}
		order = append(order, main)
	}
	order = append(order, info.hours...)
	order = append(order, info.late...)
	var body strings.Builder
	var kept []string
	dropped := 0
	cues := map[string][]string{}
	for _, line := range lines {
		found := false
		for _, l := range order {
			offset := l.offset(line.start)
			if offset < 0 {
				continue
			}
			found = true
			length := line.end.Sub(line.start)
			if length <= 0 {
				length = time.Second
			}
			kept = append(kept, fmt.Sprintf("%s  %s %s  %s", line.start.Format("15:04:05"), l.File, clock(offset), line.text))
			cues[l.File] = append(cues[l.File], fmt.Sprintf("%d\n%s --> %s\n%s\n", len(cues[l.File])+1, srtClock(offset), srtClock(offset+length), line.text))
			files[l.File] = append(files[l.File], l)
			break
		}
		if !found {
			dropped++
		}
	}
	fmt.Fprintf(&body, "%s – %s (UTC): transcript\n", info.station, day)
	body.WriteString("Generated by speech recognition; it can contain errors. Times are UTC, then the file and the position in it.\n")
	fmt.Fprintf(&body, "Lines in gaps of the recording, left out: %d\n\n", dropped)
	body.WriteString(strings.Join(kept, "\n"))
	body.WriteString("\n")
	item := strings.TrimSuffix(info.notesName, "-notes.txt")
	if _, err := s.writeTextRevision(ctx, rule.StationID, day, "transcript", "day", item+"-transcript.txt", []byte(body.String())); err != nil {
		return err
	}
	for _, l := range order {
		if len(cues[l.File]) == 0 {
			continue
		}
		name := strings.TrimSuffix(l.File, filepath.Ext(l.File)) + ".srt"
		if _, err := s.writeTextRevision(ctx, rule.StationID, day, "subtitles", "day", name, []byte(strings.Join(cues[l.File], "\n"))); err != nil {
			return err
		}
	}
	if err := s.writeDayLLMFiles(ctx, rule.StationID, info.station, day, item, start); err != nil {
		return err
	}
	_, err = s.reviseNotes(ctx, rule.StationID, day)
	return err
}

// uncoveredGaps are the parts of a day window no audio file covers. With
// verifiedLate, later additions count only once their upload is verified.
func uncoveredGaps(window timeRange, parts []storedPart, verifiedLate bool) []timeRange {
	var covered []layoutSpan
	for _, p := range parts {
		if p.Status == "verified" || p.Status == "rendered" && !(verifiedLate && strings.HasPrefix(p.Name, "late")) {
			covered = append(covered, p.Layout.Spans...)
		}
	}
	sort.Slice(covered, func(i, j int) bool { return covered[i].Start.Before(covered[j].Start) })
	var gaps []timeRange
	cursor := window.start
	for _, span := range covered {
		if span.Start.Sub(cursor) > 50*time.Millisecond {
			gaps = append(gaps, timeRange{cursor, minTime(span.Start, window.end)})
		}
		if span.End.After(cursor) {
			cursor = span.End
		}
	}
	if window.end.Sub(cursor) > 50*time.Millisecond {
		gaps = append(gaps, timeRange{cursor, window.end})
	}
	return gaps
}

// scanLateAudio finds recordings indexed after the upload that fill gaps
// of the day, and renders them as a supplement file once the same layout
// was seen again at least 30 minutes later.
func (s *Server) scanLateAudio(ctx context.Context, rule dailyRule, day string, segments []archive.Segment) error {
	start, err := time.Parse(dayLayout, day)
	if err != nil {
		return err
	}
	parts, err := loadParts(ctx, s.DB, rule.StationID, day)
	if err != nil || len(parts) == 0 {
		return err
	}
	var spans []archive.Span
	var gaps []archive.Gap
	for _, gap := range uncoveredGaps(timeRange{start, start.AddDate(0, 0, 1)}, parts, false) {
		// Recordings that are missing on this server cannot be added.
		lost, _, err := s.lostSegments(ctx, segments, gap)
		if err != nil {
			return err
		}
		found, missing := archive.DaySpans(withoutSegments(segments, lost), gap.start, gap.end)
		spans = append(spans, found...)
		gaps = append(gaps, missing...)
	}
	var total time.Duration
	hull := timeRange{}
	for _, span := range spans {
		total += span.Length
		if hull.start.IsZero() || span.Segment.Start.Before(hull.start) {
			hull.start = span.Segment.Start
		}
		if span.Segment.End.After(hull.end) {
			hull.end = span.Segment.End
		}
	}
	if total < lateMinimum {
		return nil
	}
	now := s.clock()
	candidate := newPartLayout(hull, spans, gaps, rule.Format, "", "", "")
	used := 0
	var detected *storedPart
	for i, p := range parts {
		if strings.HasPrefix(p.Name, "late") {
			used++
			if p.Status == "detected" {
				detected = &parts[i]
			}
		}
	}
	sameSpans := func(a, b []layoutSpan) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if !a[i].Start.Equal(b[i].Start) || !a[i].End.Equal(b[i].End) || a[i].Segment != b[i].Segment {
				return false
			}
		}
		return true
	}
	if detected != nil {
		if sameSpans(detected.Layout.Spans, candidate.Spans) {
			if now.Sub(detected.DetectedAt) >= lateStable {
				return s.renderLatePart(ctx, rule.StationID, day, detected.Name)
			}
			return nil
		}
		data, _ := json.Marshal(candidate)
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET layout=?,window_start=?,window_end=?,detected_at=?,updated_at=?
			WHERE station_id=? AND day=? AND part=?`, string(data), hull.start.Format(time.RFC3339Nano), hull.end.Format(time.RFC3339Nano),
			now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), rule.StationID, day, detected.Name)
		return err
	}
	if used >= maxLateParts {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET update_error=? WHERE station_id=? AND day=?`,
			"More than 20 later additions; no more are added", rule.StationID, day)
		return err
	}
	name := fmt.Sprintf("late%02d", used+1)
	if err := saveRenderedPart(ctx, s.DB, rule.StationID, day, name, "detected", candidate, now); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE go_daily_archive_parts SET detected_at=? WHERE station_id=? AND day=? AND part=?`,
		now.Format(time.RFC3339Nano), rule.StationID, day, name)
	return err
}

// renderLatePart renders a detected supplement into ITEM-lateNN, queues it
// and a new notes revision. Verified files are never replaced.
func (s *Server) renderLatePart(ctx context.Context, station int64, day, part string) error {
	parts, err := loadParts(ctx, s.DB, station, day)
	if err != nil {
		return err
	}
	var layout partLayout
	for _, p := range parts {
		if p.Name == part {
			layout = p.Layout
		}
	}
	var slug, name, item, format, destinations string
	var upload bool
	if err := s.DB.QueryRowContext(ctx, `SELECT s.slug,s.name,d.item_id,r.format,r.upload=1 AND NOT (`+dayWithheld+`),r.destinations FROM stations s
		JOIN go_daily_archive_days d ON d.station_id=s.id JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.id=? AND d.day=?`,
		station, day).Scan(&slug, &name, &item, &format, &upload, &destinations); err != nil {
		return err
	}
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return err
	}
	byID := map[int64]archive.Segment{}
	for _, segment := range segments {
		byID[segment.ID] = segment
	}
	var spans []archive.Span
	for _, span := range layout.Spans {
		segment, ok := byID[span.Segment]
		if !ok {
			// The recording is gone again; the supplement is dropped.
			_, err := s.DB.ExecContext(ctx, `DELETE FROM go_daily_archive_parts WHERE station_id=? AND day=? AND part=? AND status='detected'`, station, day, part)
			return err
		}
		spans = append(spans, archive.Span{Segment: segment, Offset: span.Start.Sub(segment.Start), Length: span.End.Sub(span.Start)})
	}
	ext, err := archive.DayExtension(format, spans)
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
	if _, err := archive.RenderDay(ctx, s.Recordings, path, format, spans, s.FFmpeg, s.FFprobe); err != nil {
		return err
	}
	layout.Format, layout.Ext, layout.File = format, ext, filepath.Base(path)
	layout.Tags = s.tagArchiveFile(ctx, station, path, dayTitle(name, day), day)
	sum, size, err := fileDigest(path)
	if err != nil {
		return err
	}
	random, err := randomID(18)
	if err != nil {
		return err
	}
	now := s.clock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	evidence := renderedLayoutEvidence{fileID: "day-" + random, sha256: sum, size: size}
	if err := saveProvenRenderedPart(ctx, tx, station, day, part, layout, now, evidence); err != nil {
		return err
	}
	status, itemID := "local", ""
	if upload && item != "" {
		status, itemID = "pending", item
	}
	if err := insertDailyFile(ctx, tx, dailyFileRow{ID: evidence.fileID, StationID: station, Slug: slug, Day: day, Kind: "audio", ItemID: itemID,
		Filename: filepath.Base(path), Path: path, SHA256: sum, Size: size, Title: dayTitle(name, day), Status: status, Part: part, NoDerive: true},
		dailyRule{StationID: station, Upload: upload, Destinations: parseDestinationList(destinations)}, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='updating',updated_at=? WHERE station_id=? AND day=? AND status='verified'`,
		now.Format(time.RFC3339Nano), station, day); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = s.reviseNotes(ctx, station, day)
	return err
}

// lateAudioRanges are the gaps of recently uploaded days of late_audio
// rules: retention keeps recordings there while later additions are still
// possible (until late_until).
func lateAudioRanges(ctx context.Context, q rowQuerier, station int64, now time.Time) ([]timeRange, error) {
	if exists, err := tableExists(ctx, q, "go_daily_archive_parts"); err != nil || !exists {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT d.day FROM go_daily_archive_days d JOIN go_daily_archive_rules r ON r.station_id=d.station_id
		WHERE d.station_id=? AND r.late_audio=1 AND r.upload=1 AND d.late_until>?`, station, copyStamp(now))
	if err != nil {
		return nil, err
	}
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return nil, err
		}
		days = append(days, day)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var ranges []timeRange
	for _, day := range days {
		start, err := time.Parse(dayLayout, day)
		if err != nil {
			return nil, err
		}
		parts, err := loadParts(ctx, q, station, day)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, uncoveredGaps(timeRange{start, start.AddDate(0, 0, 1)}, parts, true)...)
	}
	return ranges, nil
}

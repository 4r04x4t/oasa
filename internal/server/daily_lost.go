package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/metadata"
)

// A restored database can list recordings and day files that were lost with
// the disk. The archive index keeps such recordings, because a missing file
// may only be on a volume that is not mounted. A day with missing recordings
// therefore fails first; an administrator's Retry archives the rest of the
// day, with the missing part as a gap.

const msgRecordingsMissing = "Some recordings of this day are missing on this server; Retry archives the day without them"

var errRecordingsMissing = errors.New(msgRecordingsMissing)

// lostSegments returns the segments overlapping window that have neither a
// local file nor a verified copy in the offload storage, and how many of the
// others there are.
func (s *Server) lostSegments(ctx context.Context, segments []archive.Segment, window timeRange) (map[int64]bool, int, error) {
	lost, present := map[int64]bool{}, 0
	for _, segment := range segments {
		if !segment.End.After(window.start) || !segment.Start.Before(window.end) {
			continue
		}
		if _, err := archive.SafePath(s.Recordings, segment.Path); !errors.Is(err, fs.ErrNotExist) {
			present++
			continue
		}
		var copies int
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_segment_offloads WHERE segment_id=? AND status='verified'`, segment.ID).
			Scan(&copies); err != nil {
			return nil, 0, err
		}
		if copies > 0 {
			present++
			continue
		}
		lost[segment.ID] = true
	}
	return lost, present, nil
}

func withoutSegments(segments []archive.Segment, lost map[int64]bool) []archive.Segment {
	return slices.DeleteFunc(slices.Clone(segments), func(segment archive.Segment) bool { return lost[segment.ID] })
}

// archivableSegments leaves the lost recordings of a day out of segments and
// returns how many of them overlap window, a part of the day. When every
// recording of the day is missing, their volume is probably not mounted:
// segments is returned unchanged, and rendering reports the missing file.
func (s *Server) archivableSegments(ctx context.Context, segments []archive.Segment, dayStart time.Time, window timeRange) ([]archive.Segment, int, error) {
	lost, present, err := s.lostSegments(ctx, segments, timeRange{dayStart, dayStart.AddDate(0, 0, 1)})
	if err != nil || len(lost) == 0 || present == 0 {
		return segments, 0, err
	}
	count := 0
	for _, segment := range segments {
		if lost[segment.ID] && segment.End.After(window.start) && segment.Start.Before(window.end) {
			count++
		}
	}
	return withoutSegments(segments, lost), count, nil
}

// missingAccepted reports whether an administrator retried the day after it
// had failed because of missing recordings.
func missingAccepted(ctx context.Context, q rowQuerier, station int64, day string) (bool, error) {
	var accepted bool
	err := q.QueryRowContext(ctx, `SELECT accept_missing FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&accepted)
	return accepted, err
}

// dayDigest is what prepareDayRetry found out about a day file.
type dayDigest struct {
	sum      string
	size     int64
	modified time.Time
}

// prepareDayRetry does the slow work of a day's Retry before the write
// transaction that changes its rows: it makes lost notes and metadata files
// again, which reads through the connection pool, and takes the checksums of
// the files that may be uploaded again. Inside the transaction both would keep
// every other writer waiting.
func (s *Server) prepareDayRetry(ctx context.Context, station int64, day string) error {
	var deleted, whole, files bool
	err := s.DB.QueryRowContext(ctx, `SELECT d.status='deleted',COALESCE(r.period,'day')!='hour' OR EXISTS (SELECT 1 FROM go_daily_archive_parts p
		WHERE p.station_id=d.station_id AND p.day=d.day AND p.part='day'),d.status NOT IN ('failed','empty','skipped')
		OR COALESCE(r.period,'day')='hour' OR EXISTS (SELECT 1 FROM go_daily_archive_files k WHERE k.station_id=d.station_id AND k.day=d.day
			AND k.status IN (`+sentDayFile+`))
		FROM go_daily_archive_days d LEFT JOIN go_daily_archive_rules r ON r.station_id=d.station_id WHERE d.station_id=? AND d.day=?`,
		station, day).Scan(&deleted, &whole, &files)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !files {
		// The day is rendered as a whole.
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id,f.kind,f.filename,f.path,f.status FROM go_daily_archive_files f
		WHERE f.station_id=? AND f.day=? AND (f.status='failed'
		OR ? AND (f.status='remote_deleted' OR ? AND f.status='skipped') OR ? AND `+unsentDayFile+`)
		AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n
			WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)`, station, day, deleted, whole, s.Archive != nil)
	if err != nil {
		return err
	}
	type dayFile struct{ id, kind, filename, path, status string }
	var list []dayFile
	for rows.Next() {
		var f dayFile
		if err := rows.Scan(&f.id, &f.kind, &f.filename, &f.path, &f.status); err != nil {
			rows.Close()
			return err
		}
		list = append(list, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	digests := map[string]dayDigest{}
	for _, f := range list {
		// The notes of a deleted hourly day are written again after its hours.
		if f.status != "local" && (whole || !deleted) {
			if err := s.rebuildDayFile(ctx, station, day, f.id, f.kind, f.filename, f.path); err != nil {
				return err
			}
		}
		path, err := archive.SafePath(filepath.Join(s.Exports, "daily"), f.path)
		if err != nil {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if sum, size, err := fileDigest(path); err == nil {
			digests[path] = dayDigest{sum: sum, size: size, modified: info.ModTime()}
		}
	}
	s.retryDigests.Store(&digests)
	return nil
}

// dayFileUnchanged reports whether a day file is still here with the content
// its row describes. It does not read a file again that prepareDayRetry has
// just read.
func (s *Server) dayFileUnchanged(stored, sum string, size int64) bool {
	path, err := archive.SafePath(filepath.Join(s.Exports, "daily"), stored)
	if err != nil {
		return false
	}
	if known := s.retryDigests.Load(); known != nil {
		d, ok := (*known)[path]
		if info, err := os.Stat(path); ok && err == nil && info.Size() == d.size && info.ModTime().Equal(d.modified) {
			return d.sum == sum && d.size == size
		}
	}
	got, actual, err := fileDigest(path)
	return err == nil && got == sum && actual == size
}

// deletedDayKept reports whether the audio of a day that was rendered as a
// whole and then deleted on Archive.org is still here unchanged, under the name
// a new rendering would get. The file is uploaded again then: the new one would
// replace it, but lack every recording that was deleted since.
func (s *Server) deletedDayKept(ctx context.Context, q rowQuerier, station int64, day string) (bool, error) {
	var path, sum, item, prefix, format string
	var size int64
	var upload bool
	err := q.QueryRowContext(ctx, `SELECT f.path,f.sha256,f.size_bytes,f.item_id,r.upload,r.item_prefix,r.format FROM go_daily_archive_files f
		JOIN go_daily_archive_rules r ON r.station_id=f.station_id WHERE f.station_id=? AND f.day=? AND f.kind='audio' AND f.part='day'
		AND f.status IN ('remote_deleted','skipped') ORDER BY f.revision DESC LIMIT 1`, station, day).
		Scan(&path, &sum, &size, &item, &upload, &prefix, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if upload && item != prefix+"-"+strings.ReplaceAll(day, "-", "") || format == "flac" && filepath.Ext(path) != ".flac" {
		return false, nil
	}
	return s.dayFileUnchanged(path, sum, size), nil
}

// rebuildDayFile makes the lost local copy of a notes or metadata file of a
// day again from the database. It changes nothing for other kinds, and when
// the file is still here, even if it was changed.
func (s *Server) rebuildDayFile(ctx context.Context, station int64, day, id, kind, filename, path string) error {
	if kind != "notes" && kind != metaKind {
		return nil
	}
	s.revisionMu.Lock()
	defer s.revisionMu.Unlock()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	root := filepath.Join(s.Exports, "daily")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if !withinRoot(root, path) {
		return nil
	}
	body, err := s.dayFileBody(ctx, station, day, kind, filename)
	if errors.Is(err, errLegacyHeld) || err == nil && len(body) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// The next Retry would take what a full disk or a kill leaves of a file
	// for a changed one, so it gets its name only when it is complete.
	random, err := randomID(8)
	if err != nil {
		return err
	}
	temp := filepath.Join(filepath.Dir(path), ".day-"+random)
	defer os.Remove(temp)
	if err := writeSynced(temp, body); err != nil {
		return err
	}
	if err := os.Link(temp, path); err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	err = s.execFinal(ctx, `UPDATE go_daily_archive_files SET sha256=?,size_bytes=?,md5='',updated_at=? WHERE id=? AND status IN ('failed','remote_deleted','skipped')`,
		hex.EncodeToString(sum[:]), len(body), s.clock().Format(time.RFC3339Nano), id)
	if err != nil {
		// Without its new checksum the next Retry would take it for a changed file.
		_ = os.Remove(path)
	}
	return err
}

// dayFileBody is the current content of a day's notes, title log or metadata
// file, or nil when the day has no such file now.
func (s *Server) dayFileBody(ctx context.Context, station int64, day, kind, filename string) ([]byte, error) {
	if kind == "notes" && strings.HasSuffix(filename, "-titles.txt") {
		file, err := stationTitleLog(ctx, s.DB, station, day, metadata.FormatTimestamps)
		return file.Content, err
	}
	// A titles-only day has no audio parts, and its metadata files no
	// positions in the audio.
	parts, err := loadParts(ctx, s.DB, station, day)
	if err != nil {
		return nil, err
	}
	var info *dayInfo
	if len(parts) > 0 {
		built, err := s.dayInfoFor(ctx, station, day, false)
		if err != nil {
			return nil, err
		}
		info = &built
	}
	if kind == "notes" {
		if info == nil {
			return nil, nil
		}
		return []byte(info.notes()), nil
	}
	var slug, item string
	if err := s.DB.QueryRowContext(ctx, `SELECT s.slug,d.item_id FROM stations s JOIN go_daily_archive_days d ON d.station_id=s.id
		WHERE s.id=? AND d.day=?`, station, day).Scan(&slug, &item); err != nil {
		return nil, err
	}
	if item == "" {
		item = slug + "-" + strings.ReplaceAll(day, "-", "")
	}
	bodies, err := s.dayMetaBodies(ctx, station, day, item, info)
	if err != nil {
		return nil, err
	}
	for _, b := range bodies {
		if b.name == filename {
			return b.body, nil
		}
	}
	return nil, nil
}

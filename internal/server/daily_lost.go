package server

import (
	"context"
	"crypto/sha256"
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

// rebuildDayFile makes the lost local copy of a notes or metadata file of a
// day again from the database and queues the file for upload. It reports false
// when it cannot: for other kinds, and when the file is still here but
// changed.
func (s *Server) rebuildDayFile(ctx context.Context, db queryExecer, station int64, day, id, kind, filename, path, stamp string) (bool, error) {
	if kind != "notes" && kind != metaKind {
		return false, nil
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	root := filepath.Join(s.Exports, "daily")
	if err := os.MkdirAll(root, 0700); err != nil {
		return false, err
	}
	if !withinRoot(root, path) {
		return false, nil
	}
	body, err := s.dayFileBody(ctx, station, day, kind, filename)
	if errors.Is(err, errLegacyHeld) || err == nil && len(body) == 0 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	// The next Retry would take what a full disk or a kill leaves of a file
	// for a changed one, so it gets its name only when it is complete.
	random, err := randomID(8)
	if err != nil {
		return false, err
	}
	temp := filepath.Join(filepath.Dir(path), ".day-"+random)
	defer os.Remove(temp)
	if err := writeSynced(temp, body); err != nil {
		return false, err
	}
	if err := os.Link(temp, path); err != nil {
		return false, err
	}
	sum := sha256.Sum256(body)
	_, err = db.ExecContext(ctx, `UPDATE go_daily_archive_files SET sha256=?,size_bytes=?,md5='',status='pending',attempts=0,next_attempt_at='',
		next_check_at='',staged_at='',error='',updated_at=? WHERE id=?`, hex.EncodeToString(sum[:]), len(body), stamp, id)
	return err == nil, err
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

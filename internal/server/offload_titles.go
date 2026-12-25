package server

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
)

// Title logs and offload. A station's plain-text title logs
// (<recordings>/<slug>/metadata/YYYY-MM-DD.txt, written for titles-only
// stations and by the archive management's re-rendering) are not segments,
// so the segment offload does not cover them. Moving a range to the offload
// storage also copies the title logs of the range's finished days, as
// metadata/<slug>/<YYYY>/<day>.txt, through the destination copy queue
// (source kind "titlelog", source id "<station id>:<day>"). A log that
// changed after its copy was verified is copied again over the same name;
// an unchanged one is not copied twice. Local title logs are never removed
// by offload: they are small, and retention handles them.

// titleLogRemoteKey is metadata/<slug>/<YYYY>/<day>.txt.
func titleLogRemoteKey(slug, day string) string {
	return "metadata/" + slug + "/" + day[:4] + "/" + day + ".txt"
}

// titleLogSource resolves a "titlelog" source id to its path relative to
// the recordings directory; ok is false for an invalid id or an
// unfinished day.
func (s *Server) titleLogSource(ctx context.Context, sourceID string) (string, bool, error) {
	stationText, day, found := strings.Cut(sourceID, ":")
	station, err := strconv.ParseInt(stationText, 10, 64)
	if !found || err != nil || !titleLogName.MatchString(day+".txt") {
		return "", false, nil
	}
	if day >= s.clock().UTC().Format(dayLayout) {
		return "", false, nil
	}
	var slug string
	err = s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, station).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !stationSlug.MatchString(slug) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return filepath.Join(slug, "metadata", day+".txt"), true, nil
}

// titleLog is the plain-text title log of one finished day.
type titleLog struct {
	day       time.Time
	name      string
	path, key string
}

// titleLogs lists the station's title logs of the finished days between
// start and end.
func (s *Server) titleLogs(ctx context.Context, station int64, start, end time.Time) ([]titleLog, error) {
	var slug string
	if err := s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, station).Scan(&slug); err != nil {
		return nil, err
	}
	if !stationSlug.MatchString(slug) {
		return nil, nil
	}
	today := s.clock().UTC().Format(dayLayout)
	var logs []titleLog
	for day := start.UTC().Truncate(24 * time.Hour); day.Before(end); day = day.AddDate(0, 0, 1) {
		name := day.Format(dayLayout)
		if name >= today {
			break
		}
		path := filepath.Join(s.Recordings, slug, "metadata", name+".txt")
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() == 0) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if key := titleLogRemoteKey(slug, name); destination.ValidKey(key) {
			logs = append(logs, titleLog{day, name, path, key})
		}
	}
	return logs, nil
}

// queueTitleLogOffload queues offload copies of the station's title logs
// of the finished days between start and end. It stops after 50 copies, or
// with errCopyQueueFull, and returns the day to go on with; that day is not
// before end when every log was handled.
func (s *Server) queueTitleLogOffload(ctx context.Context, station int64, start, end time.Time) (time.Time, error) {
	logs, err := s.titleLogs(ctx, station, start, end)
	if err != nil {
		return start, err
	}
	queued := 0
	for _, l := range logs {
		if queued == 50 {
			return l.day, nil
		}
		sum, size, err := fileDigest(l.path)
		if err != nil || size == 0 {
			continue
		}
		ok, err := s.queueTitleLogCopy(ctx, station, l.name, l.key, l.path, sum)
		if err != nil {
			return l.day, err
		}
		if ok {
			queued++
		}
	}
	return end.UTC().Add(24*time.Hour - 1).Truncate(24 * time.Hour), nil
}

func (s *Server) queueTitleLogCopy(ctx context.Context, station int64, day, key, path, sum string) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id, status, stored string
	err = tx.QueryRowContext(ctx, `SELECT id,status,sha256 FROM go_destination_uploads WHERE destination=? AND remote_key=?
		AND status NOT IN ('failed','deleted','superseded')`, s.Offload.Destination, key).Scan(&id, &status, &stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, err
	case status != "verified" || stored == sum:
		// In progress, or already copied with this content.
		return false, nil
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='superseded',updated_at=? WHERE id=?`,
			s.clock().UTC().Format(time.RFC3339Nano), id); err != nil {
			return false, err
		}
	}
	if _, err := queueDestinationCopy(ctx, tx, destinationCopy{Destination: s.Offload.Destination, SourceKind: "titlelog",
		SourceID: strconv.FormatInt(station, 10) + ":" + day, Path: path, RemoteKey: key, Day: day, StationID: station}, s.clock()); err != nil {
		if errors.Is(err, errDuplicateCopy) {
			return false, nil
		}
		return false, err
	}
	return true, tx.Commit()
}

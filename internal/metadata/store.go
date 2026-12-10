package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Store records a change at an explicitly supplied observation time in the
// legacy metadata table. Repeated consecutive announcements within the
// caller-supplied continuity window are ignored, including after reopening
// the database. Durations are not inferred.
func Store(ctx context.Context, db *sql.DB, stationID int64, track Track, observedAt, continuityStart time.Time) (bool, error) {
	if db == nil || stationID <= 0 || observedAt.IsZero() || continuityStart.IsZero() || continuityStart.After(observedAt) {
		return false, errors.New("invalid metadata observation")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var previous string
	var lastEpoch float64
	err = tx.QueryRowContext(ctx, `SELECT raw_text, timestamp_epoch FROM metadata_logs
		WHERE station_id=? ORDER BY timestamp_epoch DESC,id DESC LIMIT 1`, stationID).Scan(&previous, &lastEpoch)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	epoch := float64(observedAt.Unix()) + float64(observedAt.Nanosecond())/1e9
	if err == nil {
		if epoch < lastEpoch {
			return false, errors.New("metadata observation predates latest stored event")
		}
		startEpoch := float64(continuityStart.Unix()) + float64(continuityStart.Nanosecond())/1e9
		if previous == track.Raw && lastEpoch >= startEpoch {
			return false, tx.Commit()
		}
		if epoch == lastEpoch {
			return false, errors.New("conflicting metadata at the same time")
		}
	}
	stamp := observedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO metadata_logs
		(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES (?,?,?,?,?,?,0,?)`, stationID, track.Artist, track.Title, track.Raw, stamp, epoch, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return false, fmt.Errorf("store metadata: %w", err)
	}
	return true, tx.Commit()
}

// At returns the last observed track at or before the requested time.
// Callers must also verify the time is covered by a recording, and should
// not carry this observation across recording gaps or metadata reconnects.
func At(ctx context.Context, db *sql.DB, stationID int64, at, notBefore time.Time) (Track, error) {
	if stationID <= 0 || db == nil || at.IsZero() || notBefore.IsZero() || at.Before(notBefore) {
		return Track{}, errors.New("invalid metadata time range")
	}

	epoch := func(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }
	var track Track
	err := db.QueryRowContext(ctx, `SELECT raw_text,COALESCE(artist,''),COALESCE(title,'') FROM metadata_logs
		WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<=?
		ORDER BY timestamp_epoch DESC,id DESC LIMIT 1`, stationID, epoch(notBefore), epoch(at)).Scan(&track.Raw, &track.Artist, &track.Title)
	return track, err
}

// AtCovered reports only observations whose metadata connection was verified
// through the requested time. Legacy entries remain available in history but
// have no recorded coverage and cannot safely imply a current title. A title
// that a reconnect confirmed as still playing (the connection's carried_id)
// counts as observed from the connection's start. A "no title" entry is
// returned with an empty Raw.
func AtCovered(ctx context.Context, db *sql.DB, stationID int64, at, notBefore time.Time) (Track, error) {
	if stationID <= 0 || db == nil || at.IsZero() || notBefore.IsZero() || at.Before(notBefore) {
		return Track{}, errors.New("invalid metadata time range")
	}
	epoch := func(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }
	target := epoch(at)
	var track Track
	err := db.QueryRowContext(ctx, `SELECT m.raw_text,COALESCE(m.artist,''),COALESCE(m.title,'')
		FROM metadata_logs m JOIN go_metadata_coverage c ON c.station_id=m.station_id
		WHERE m.station_id=? AND c.id=(SELECT id FROM go_metadata_coverage
		  WHERE station_id=? AND start_epoch<=? ORDER BY start_epoch DESC,id DESC LIMIT 1) AND c.end_epoch>=?
		  AND (m.id=c.carried_id OR m.timestamp_epoch>=c.start_epoch AND m.timestamp_epoch>=?)
		  AND m.timestamp_epoch<=? AND m.timestamp_epoch<=c.end_epoch
		ORDER BY c.start_epoch DESC,c.id DESC,m.timestamp_epoch DESC,m.id DESC LIMIT 1`,
		stationID, stationID, target, target, epoch(notBefore), target).Scan(&track.Raw, &track.Artist, &track.Title)
	return track, err
}

package server

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"
)

// unindexableAttempts matches the recorder's limit: a segment that failed
// this often because of its content is no longer probed.
const unindexableAttempts = 6

// unindexableSegments lists recorded files the recorder gave up indexing,
// with the reason, so the timeline can show that audio exists there even
// though it cannot be played or exported. At most 200, oldest first.
func unindexableSegments(ctx context.Context, db *sql.DB, stationID int64, start, end time.Time, windowed bool) ([]map[string]any, error) {
	rows, err := db.QueryContext(ctx, `SELECT filepath,start_time,end_time,reason,attempts,updated_at FROM go_unindexable_segments
		WHERE station_id=? AND attempts>=? ORDER BY start_time,filepath LIMIT 1000`, stationID, unindexableAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := make([]map[string]any, 0)
	for rows.Next() {
		var path, from, to, reason, updated string
		var attempts int
		if err := rows.Scan(&path, &from, &to, &reason, &attempts, &updated); err != nil {
			return nil, err
		}
		a, errA := time.Parse(time.RFC3339Nano, from)
		b, errB := time.Parse(time.RFC3339Nano, to)
		if errA != nil || errB != nil {
			continue
		}
		if windowed && (!b.After(start) || !a.Before(end)) {
			continue
		}
		if len(list) == 200 {
			break
		}
		list = append(list, map[string]any{"start_time": a.UTC().Format(time.RFC3339Nano), "end_time": b.UTC().Format(time.RFC3339Nano),
			"file": filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path), "reason": reason, "attempts": attempts, "updated_at": updated})
	}
	return list, rows.Err()
}

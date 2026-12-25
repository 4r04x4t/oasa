package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"

	"onlineaudiostreamarchiver/internal/destination"
)

const (
	dailyCleanupScanLimit = 100
	dailyCleanupReadbacks = 10
)

type dailyCleanupCandidate struct {
	station                   int64
	candidate                 retentionCandidate
	status, offload, grade    string
	local                     string
	offloadSize               int64
	enabled, deleteRecordings bool
	startText, endText        string
}

// dailySourceCleanup scans a bounded, persistent slice of segment IDs. The
// cursor wraps so a copy verified after its day completed is retried.
func (s *Server) dailySourceCleanup(ctx context.Context) error {
	if !s.RetentionDelete || s.Offload == nil || s.Offload.Err != nil {
		return nil
	}
	var rules int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_rules WHERE enabled=1 AND delete_recordings=1`).Scan(&rules); err != nil {
		return err
	}
	if rules == 0 {
		return nil
	}
	// A retention pass can read copies back for hours; the next pass goes on
	// from the cursor instead of holding up the daily archive.
	if !s.retentionMu.TryLock() {
		return nil
	}
	defer s.retentionMu.Unlock()
	now := stamp(s.clock())
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_daily_source_cleanup_cursor(id,last_segment_id,updated_at)
		VALUES(1,0,?) ON CONFLICT(id) DO NOTHING`, now); err != nil {
		return err
	}
	var cursor int64
	if err := s.DB.QueryRowContext(ctx, `SELECT last_segment_id FROM go_daily_source_cleanup_cursor WHERE id=1`).Scan(&cursor); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT g.id,g.station_id,g.filepath,g.start_time,COALESCE(g.end_time,''),COALESCE(g.size_bytes,0),g.status,
		v.segment_id IS NOT NULL,COALESCE(r.enabled,0),COALESCE(r.delete_recordings,0),
		COALESCE(o.status,''),COALESCE(o.verify_grade,''),COALESCE(o.local_state,''),COALESCE(o.size_bytes,0)
		FROM (SELECT id,station_id,filepath,start_time,end_time,size_bytes,status FROM segments WHERE id>? ORDER BY id LIMIT ?) g
		LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		LEFT JOIN go_daily_archive_rules r ON r.station_id=g.station_id
		LEFT JOIN go_segment_offloads o ON o.segment_id=g.id ORDER BY g.id`, cursor, dailyCleanupScanLimit)
	if err != nil {
		return err
	}
	var candidates []dailyCleanupCandidate
	for rows.Next() {
		var c dailyCleanupCandidate
		if err := rows.Scan(&c.candidate.id, &c.station, &c.candidate.stored, &c.startText, &c.endText, &c.candidate.size, &c.status,
			&c.candidate.salvaged, &c.enabled, &c.deleteRecordings, &c.offload, &c.grade, &c.local, &c.offloadSize); err != nil {
			return errors.Join(err, rows.Close())
		}
		candidates = append(candidates, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(candidates) == 0 {
		if cursor == 0 {
			return nil
		}
		_, err := s.DB.ExecContext(ctx, `UPDATE go_daily_source_cleanup_cursor SET last_segment_id=0,updated_at=? WHERE id=1`, now)
		return err
	}
	checkers := make(map[int64]*dailyCoverageChecker)
	var failures []error
	var attempted, removed int
	last := cursor
	for _, row := range candidates {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		c := row.candidate
		eligible := row.enabled && row.deleteRecordings && (row.status == "completed" || row.status == "duplicate") &&
			row.offload == "verified" && (row.grade == destination.GradeChecksum || row.grade == destination.GradeDownload) &&
			(row.local == "present" || row.local == "hydrated")
		if eligible && (c.size <= 0 || c.size != row.offloadSize) {
			failures = append(failures, fmt.Errorf("segment %d daily cleanup: source and offload sizes do not match", c.id))
			eligible = false
		}
		if eligible {
			var startOK, endOK bool
			c.start, startOK = parseStoredTime(row.startText)
			c.end, endOK = parseStoredTime(row.endText)
			eligible = startOK && endOK && c.end.After(c.start)
			if !eligible {
				failures = append(failures, fmt.Errorf("segment %d daily cleanup: invalid recording times", c.id))
			}
		}
		if eligible {
			checker := checkers[row.station]
			if checker == nil {
				checker, err = newDailyCoverageChecker(ctx, s.DB, row.station)
				if err != nil {
					failures = append(failures, fmt.Errorf("station %d daily cleanup: %w", row.station, err))
					last = c.id
					continue
				}
				checkers[row.station] = checker
			}
			covered, err := checker.covers(ctx, c)
			if err != nil {
				failures = append(failures, fmt.Errorf("segment %d daily coverage: %w", c.id, err))
			} else if covered {
				if attempted == dailyCleanupReadbacks {
					break
				}
				attempted++
				didRemove, err := s.startLocalRemoval(ctx, c.id, &automaticRemoval{station: row.station, candidate: c, reason: "daily"})
				if err != nil {
					failures = append(failures, fmt.Errorf("segment %d daily cleanup: %w", c.id, err))
				} else if didRemove {
					removed++
					if s.Usage != nil {
						s.Usage.freed(row.station, c.size)
					}
					s.systemAudit(ctx, "daily.delete_recordings", "station", strconv.FormatInt(row.station, 10),
						map[string]any{"deleted": 1, "freed_bytes": c.size, "local_only": true})
				}
			}
		}
		last = c.id
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_source_cleanup_cursor SET last_segment_id=?,updated_at=? WHERE id=1`,
		last, stamp(s.clock())); err != nil {
		failures = append(failures, err)
	}
	if removed != 0 {
		log.Printf("daily archive: removed %d local segment copies after verified offload readback", removed)
	}
	return errors.Join(failures...)
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
)

// Time-range operations: delete, move to another station and move to the
// offload storage. Only segments lying fully inside [start,end) are
// touched; segments that only partly overlap are counted as partial and
// kept. Deletion reuses the retention path (deleteBatch and its
// tombstones), with reason 'manual'.

type rangeParams struct {
	Start           string `json:"start"`
	End             string `json:"end"`
	IncludeMetadata bool   `json:"include_metadata,omitempty"`
	TargetStation   int64  `json:"target_station_id,omitempty"`
	TargetSlug      string `json:"target_slug,omitempty"`
	MoveMetadata    bool   `json:"move_metadata,omitempty"`
	FreeLocal       bool   `json:"free_local,omitempty"`
}

func (p rangeParams) times() (time.Time, time.Time, error) {
	return parseRange(p.Start, p.End, 366*24*time.Hour)
}

// parseRange reads an RFC3339 range: end after start and at most max long.
func parseRange(startText, endText string, max time.Duration) (time.Time, time.Time, error) {
	start, err1 := time.Parse(time.RFC3339Nano, startText)
	end, err2 := time.Parse(time.RFC3339Nano, endText)
	if err1 != nil || err2 != nil || !end.After(start) || end.Sub(start) > max {
		return time.Time{}, time.Time{}, errors.New("Invalid time range")
	}
	return start.UTC(), end.UTC(), nil
}

// rangeFilter selects segments fully inside [start,end).
func rangeFilter(start, end time.Time) func(retentionCandidate) string {
	return func(c retentionCandidate) string {
		switch {
		case !c.start.Before(start) && !c.end.After(end):
			return "in"
		case c.start.Before(end) && c.end.After(start):
			return "partial"
		}
		return ""
	}
}

// rangeCandidates plans a range operation on a station.
func (s *Server) rangeCandidates(ctx context.Context, q rowQuerier, station int64, start, end time.Time, forOffload bool) (rangePlan, retentionProtections, error) {
	var plan rangePlan
	protections, err := loadProtections(ctx, q, station, s.clock())
	if err != nil {
		return plan, protections, err
	}
	if forOffload {
		protections.offload = nil
	}
	err = s.scanCandidates(ctx, q, station, rangeFilter(start, end), protections, &plan)
	return plan, protections, err
}

// previewRange describes what a range operation would do; it changes
// nothing.
func (s *Server) previewRange(ctx context.Context, kind string, station, target int64, start, end time.Time) (map[string]any, error) {
	plan, _, err := s.rangeCandidates(ctx, s.DB, station, start, end, kind == "range-offload")
	if err != nil {
		return nil, err
	}
	var metadataRows, overlap int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?`,
		station, epochSeconds(start), epochSeconds(end)).Scan(&metadataRows); err != nil {
		return nil, err
	}
	if target > 0 {
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE station_id=? AND status='completed'
			AND start_time<? AND COALESCE(end_time,start_time)>?`, target, end.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano)).
			Scan(&overlap); err != nil {
			return nil, err
		}
	}
	days, err := archivedDays(ctx, s.DB, station, start, end)
	if err != nil {
		return nil, err
	}
	titleLogs := 0
	if kind == "range-offload" {
		logs, err := s.titleLogs(ctx, station, start, end)
		if err != nil {
			return nil, err
		}
		titleLogs = len(logs)
	}
	_, maintenance, err := underMaintenance(ctx, s.DB, station)
	if err != nil {
		return nil, err
	}
	return map[string]any{"kind": kind, "station_id": station, "start": start.Format(time.RFC3339), "end": end.Format(time.RFC3339),
		"candidates": plan.Count, "candidate_bytes": plan.Bytes, "protected": plan.Protected, "protected_bytes": plan.ProtectedBytes,
		"protected_by": plan.ProtectedBy, "partial": plan.Partial, "missing_files": plan.Missing, "skipped": plan.Skipped,
		"target_overlap": overlap, "archived_days": days, "metadata_rows": metadataRows, "title_logs": titleLogs,
		"under_maintenance": maintenance}, nil
}

// archivedDays lists the daily archive days of a range that are already
// made; their notes and audio do not change by themselves.
func archivedDays(ctx context.Context, q rowQuerier, station int64, start, end time.Time) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT day FROM go_daily_archive_days WHERE station_id=? AND day>=? AND day<=?
		AND status NOT IN ('pending','skipped','empty','deleted') ORDER BY day`, station, start.Format(dayLayout), end.Add(-time.Nanosecond).Format(dayLayout))
	if err != nil {
		return nil, err
	}
	days := []string{}
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return nil, err
		}
		days = append(days, day)
	}
	return days, errors.Join(rows.Err(), rows.Close())
}

// rangeDays lists the UTC days a range touches.
func rangeDays(start, end time.Time) []string {
	var days []string
	for day := start.UTC().Truncate(24 * time.Hour); day.Before(end); day = day.Add(24 * time.Hour) {
		days = append(days, day.Format(dayLayout))
	}
	return days
}

func (op *manageOp) rangeParams() (rangeParams, time.Time, time.Time, error) {
	var p rangeParams
	if err := json.Unmarshal(op.Params, &p); err != nil {
		return p, time.Time{}, time.Time{}, failOp("Invalid operation parameters")
	}
	start, end, err := p.times()
	if err != nil {
		return p, start, end, failOp("Invalid operation parameters")
	}
	return p, start, end, nil
}

// opRangeDelete deletes the unprotected segments of a range in batches,
// then (when asked) the track history of the range.
func (s *Server) opRangeDelete(ctx context.Context, op *manageOp) error {
	p, start, end, err := op.rangeParams()
	if err != nil {
		return err
	}
	if op.Phase == "" {
		if err := s.finishTombstones(ctx); err != nil {
			log.Printf("archive management %s: unfinished deletions: %v", op.ID, err)
		}
		if err := s.setPhase(ctx, op, "segments"); err != nil {
			return err
		}
	}
	if op.Phase == "segments" {
		more, err := s.deleteRangeStep(ctx, op, start, end)
		if err != nil || more {
			return err
		}
		if err := s.setPhase(ctx, op, "metadata"); err != nil {
			return err
		}
	}
	if op.Phase == "metadata" {
		if p.IncludeMetadata {
			if err := s.deleteMetadataRange(ctx, op.StationID, start, end); err != nil {
				return err
			}
			s.refreshDerived(ctx, op.StationID, rangeDays(start, end))
		}
		s.requestIndexRebuild()
	}
	return nil
}

// deleteRangeStep deletes up to four batches and reports whether more
// remain; the worker releases its lock between steps.
func (s *Server) deleteRangeStep(ctx context.Context, op *manageOp, start, end time.Time) (bool, error) {
	plan, _, err := s.rangeCandidates(ctx, s.DB, op.StationID, start, end, false)
	if err != nil {
		return false, err
	}
	if op.Progress.Total == 0 {
		op.Progress.Total = plan.Count
	}
	op.Progress.Protected, op.Progress.Partial, op.Progress.Missing = plan.Protected, plan.Partial, plan.Missing
	deleted := 0
	for i := 0; i < 4*retentionBatch && i < len(plan.Candidates); i += retentionBatch {
		batch := plan.Candidates[i:min(i+retentionBatch, len(plan.Candidates))]
		s.retentionMu.Lock()
		n, freed, err := s.deleteBatch(ctx, op.StationID, batch, "manual", op.ID)
		s.retentionMu.Unlock()
		deleted += n
		op.Progress.Done += n
		op.Progress.Bytes += freed
		if err != nil {
			_ = s.saveProgress(context.WithoutCancel(ctx), op)
			return false, err
		}
	}
	if err := s.saveProgress(ctx, op); err != nil {
		return false, err
	}
	if deleted == 0 || len(plan.Candidates) <= 4*retentionBatch && deleted == len(plan.Candidates) {
		return false, nil
	}
	return true, retryIn(0)
}

// deleteMetadataRange deletes a station's track history inside [start,end)
// and cuts its coverage at the range edges.
func (s *Server) deleteMetadataRange(ctx context.Context, station int64, start, end time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, b := epochSeconds(start), epochSeconds(end)
	if err := deleteTitleDocs(ctx, tx, station, a, b); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?`, station, a, b); err != nil {
		return err
	}
	if err := splitCoverage(ctx, tx, station, 0, a, b); err != nil {
		return err
	}
	return tx.Commit()
}

// splitCoverage cuts the coverage rows of station at [a,b): the parts
// outside stay, and the part inside moves to target (or is deleted when
// target is 0).
func splitCoverage(ctx context.Context, tx *sql.Tx, station, target int64, a, b float64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,start_epoch,end_epoch FROM go_metadata_coverage WHERE station_id=? AND start_epoch<? AND end_epoch>?`,
		station, b, a)
	if err != nil {
		return err
	}
	type cov struct {
		id         int64
		start, end float64
	}
	var list []cov
	for rows.Next() {
		var c cov
		if err := rows.Scan(&c.id, &c.start, &c.end); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, c := range list {
		if _, err := tx.ExecContext(ctx, `DELETE FROM go_metadata_coverage WHERE id=?`, c.id); err != nil {
			return err
		}
		insert := func(owner int64, from, to float64) error {
			if to <= from {
				return nil
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(?,?,?)`, owner, from, to)
			return err
		}
		if err := insert(station, c.start, min(c.end, a)); err != nil {
			return err
		}
		if err := insert(station, max(c.start, b), c.end); err != nil {
			return err
		}
		if target > 0 {
			if err := insert(target, max(c.start, a), min(c.end, b)); err != nil {
				return err
			}
		}
	}
	return nil
}

// refreshDerived rebuilds what is derived from the track history of the
// given days after an operation changed it: the plain-text title logs of
// finished days, the per-day metadata files of archived days and the
// station index. Failures are logged; they never undo the operation.
func (s *Server) refreshDerived(ctx context.Context, station int64, days []string) {
	if err := s.rewriteTitleLogs(ctx, station, days); err != nil {
		log.Printf("archive management: title logs of station %d: %v", station, err)
	}
	rules, err := s.dailyRules(ctx, s.DB)
	if err == nil {
		for _, rule := range rules {
			if rule.StationID != station {
				continue
			}
			for _, day := range days {
				var exists int
				if s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&exists) != nil || exists == 0 {
					continue
				}
				if err := s.reviseDayMetaFiles(ctx, rule, day); err != nil {
					log.Printf("archive management: metadata files of station %d, %s: %v", station, day, err)
				}
			}
		}
	}
	s.requestIndexRebuild()
}

// rewriteTitleLogs renders the plain-text title logs
// (<recordings>/<slug>/metadata/YYYY-MM-DD.txt) of finished days again
// from the database. Only existing files are rewritten; today's file is
// still written by the recorder and is left alone.
func (s *Server) rewriteTitleLogs(ctx context.Context, station int64, days []string) error {
	if s.Recordings == "" || len(days) == 0 {
		return nil
	}
	var name, slug, stream string
	if err := s.DB.QueryRowContext(ctx, `SELECT name,slug,stream_url FROM stations WHERE id=?`, station).Scan(&name, &slug, &stream); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !stationSlug.MatchString(slug) {
		return nil
	}
	options, err := loadTitleOptions(ctx, s.DB, station)
	if err != nil {
		return err
	}
	root, err := filepath.Abs(s.Recordings)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, slug, "metadata")
	today := s.clock().UTC().Format(dayLayout)
	var failures []error
	for _, day := range days {
		if day >= today {
			continue
		}
		path := filepath.Join(dir, day+".txt")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		start, err := time.Parse(dayLayout, day)
		if err != nil {
			continue
		}
		content, err := renderTitleLog(ctx, s.DB, station, name, stream, start, options.MetadataLog)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if err := writeFileAtomic(path, content); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// opRangeReassign moves the segments of a range to another station: each
// file is linked (or copied) into recordings/<target>/moved-<op>/<run>/,
// the row is moved in one transaction with a 'moved' tombstone on the old
// path, and then the old path is removed. Segment IDs are kept, so
// publication, salvage and finalization rows follow.
func (s *Server) opRangeReassign(ctx context.Context, op *manageOp) error {
	p, start, end, err := op.rangeParams()
	if err != nil {
		return err
	}
	if op.Phase == "" {
		if err := s.finishTombstones(ctx); err != nil {
			log.Printf("archive management %s: unfinished deletions: %v", op.ID, err)
		}
		if err := s.setPhase(ctx, op, "segments"); err != nil {
			return err
		}
	}
	if op.Phase == "segments" {
		var slug string
		if err := s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, p.TargetStation).Scan(&slug); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return failOp("The target station no longer exists")
			}
			return err
		}
		if _, busy, err := underMaintenance(ctx, s.DB, p.TargetStation); err != nil {
			return err
		} else if busy {
			return retryIn(time.Minute)
		}
		more, err := s.reassignStep(ctx, op, p.TargetStation, slug, start, end)
		if err != nil || more {
			return err
		}
		if err := s.setPhase(ctx, op, "metadata"); err != nil {
			return err
		}
	}
	if op.Phase == "metadata" {
		intervals, err := movedIntervals(ctx, s.DB, op.ID)
		if err != nil {
			return err
		}
		if p.MoveMetadata && len(intervals) > 0 {
			if err := moveMetadata(ctx, s.DB, op.StationID, p.TargetStation, intervals); err != nil {
				return err
			}
		}
		days := rangeDays(start, end)
		s.refreshDerived(ctx, op.StationID, days)
		s.refreshDerived(ctx, p.TargetStation, days)
	}
	return nil
}

// reassignStep moves up to 100 segments and reports whether more remain.
// Segments that cannot be moved do not count, so any number of them may come
// before the ones that can.
func (s *Server) reassignStep(ctx context.Context, op *manageOp, target int64, targetSlug string, start, end time.Time) (bool, error) {
	plan, _, err := s.rangeCandidates(ctx, s.DB, op.StationID, start, end, false)
	if err != nil {
		return false, err
	}
	if op.Progress.Total == 0 {
		op.Progress.Total = plan.Count
	}
	op.Progress.Protected, op.Progress.Partial, op.Progress.Missing = plan.Protected, plan.Partial, plan.Missing
	op.Progress.Skipped = 0
	moved := 0
	var failures []error
	for _, c := range plan.Candidates {
		if moved+len(failures) >= 100 || ctx.Err() != nil {
			break
		}
		ok, err := s.moveSegment(ctx, op, c, target, targetSlug)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if ok {
			moved++
			op.Progress.Done++
			op.Progress.Bytes += c.size
		}
	}
	if err := s.saveProgress(context.WithoutCancel(ctx), op); err != nil {
		return false, err
	}
	if len(failures) > 0 {
		return false, errors.Join(failures...)
	}
	if moved == 0 || len(plan.Candidates) <= 100 && moved == len(plan.Candidates) {
		return false, nil
	}
	return true, retryIn(0)
}

// moveSegment moves one segment to the target station; false means it was
// skipped (in use, or changed meanwhile).
func (s *Server) moveSegment(ctx context.Context, op *manageOp, c retentionCandidate, target int64, targetSlug string) (bool, error) {
	if s.pinned(c.id) {
		return false, nil
	}
	if _, err := os.Stat(c.path); err != nil {
		// A file offload removed cannot be linked; it stays.
		op.Progress.Skipped++
		return false, nil
	}
	root, err := filepath.EvalSymlinks(s.Recordings)
	if err != nil {
		return false, err
	}
	if !stationSlug.MatchString(targetSlug) {
		return false, failOp("The target station identifier cannot be used as a folder name")
	}
	dir := filepath.Join(root, targetSlug, "moved-"+opShort(op.ID), filepath.Base(filepath.Dir(c.path)))
	dst := filepath.Join(dir, filepath.Base(c.path))
	if !withinRoot(s.Recordings, dst) {
		return false, failOp("The target folder is outside the recordings directory")
	}
	if err := linkOrCopy(c.path, dst); err != nil {
		return false, failOp("A file could not be linked or copied to the target station: " + err.Error())
	}
	type extra struct{ from, to string }
	var extras []extra
	if c.salvaged {
		if original, _, ok := salvagedOriginal(c.path); ok {
			var indexed int
			if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, original).Scan(&indexed); err != nil {
				return false, err
			}
			if indexed == 0 {
				to := filepath.Join(dir, filepath.Base(original))
				if err := linkOrCopy(original, to); err != nil {
					return false, failOp("A file could not be linked or copied to the target station: " + err.Error())
				}
				extras = append(extras, extra{original, to})
			}
		}
	}
	moved, err := os.Stat(dst)
	if err != nil {
		return false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE segments SET station_id=?,filepath=? WHERE id=? AND station_id=? AND filepath=? AND status IN ('completed','duplicate')`,
		target, dst, c.id, op.StationID, c.stored)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		tx.Rollback()
		// The segment changed meanwhile: the new link is not needed.
		_ = os.Remove(dst)
		for _, e := range extras {
			_ = os.Remove(e.to)
		}
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_finalized_segments SET size_bytes=?,mtime_ns=? WHERE segment_id=?`,
		moved.Size(), moved.ModTime().UnixNano(), c.id); err != nil {
		return false, err
	}
	now := s.clock().Format(time.RFC3339Nano)
	var stones []tombstone
	tomb := func(path string, size int64) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO go_retention_deletions
			(station_id,filepath,start_time,end_time,size_bytes,deleted_at,file_removed,reason,op_id) VALUES (?,?,?,?,?,?,0,'moved',?)`,
			op.StationID, path, c.start.Format(time.RFC3339Nano), c.end.Format(time.RFC3339Nano), size, now, op.ID)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		stones = append(stones, tombstone{id, path})
		return err
	}
	if err := tomb(c.path, c.size); err != nil {
		return false, err
	}
	for _, e := range extras {
		if st, err := os.Stat(e.from); err == nil {
			if err := tomb(e.from, st.Size()); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, s.removeTombstoned(ctx, stones)
}

// opShort is a short folder-safe form of an op id.
func opShort(id string) string {
	id = strings.TrimPrefix(id, "op-")
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

// movedIntervals merges the time ranges of the segments an operation
// moved, from its 'moved' tombstones.
func movedIntervals(ctx context.Context, q rowQuerier, opID string) ([]timeRange, error) {
	rows, err := q.QueryContext(ctx, `SELECT start_time,end_time FROM go_retention_deletions WHERE op_id=? AND reason='moved'`, opID)
	if err != nil {
		return nil, err
	}
	ranges, err := scanRanges(rows, nil)
	if err != nil {
		return nil, err
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].start.Before(ranges[j].start) })
	var merged []timeRange
	for _, r := range ranges {
		if n := len(merged); n > 0 && !r.start.After(merged[n-1].end.Add(time.Second)) {
			if r.end.After(merged[n-1].end) {
				merged[n-1].end = r.end
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged, nil
}

// moveMetadata moves the track history and coverage of the given
// intervals from one station to another in one transaction. Coverage rows
// crossing an interval edge are split there.
func moveMetadata(ctx context.Context, db *sql.DB, from, to int64, intervals []timeRange) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range intervals {
		a, b := epochSeconds(r.start), epochSeconds(r.end)
		// The search index holds the station of each title too.
		if _, err := tx.ExecContext(ctx, `UPDATE go_search_docs SET station_id=? WHERE kind='track' AND ref IN (SELECT CAST(id AS TEXT)
			FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?)`, to, from, a, b); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE metadata_logs SET station_id=? WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<?`,
			to, from, a, b); err != nil {
			return err
		}
		if err := splitCoverage(ctx, tx, from, to, a, b); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// opRangeOffload moves the segments of a range to the offload storage
// (backups-offload): it queues the copies, waits until they are verified,
// and then, when asked, frees the local copies through the offload
// engine's crash-safe removal.
func (s *Server) opRangeOffload(ctx context.Context, op *manageOp) error {
	p, start, end, err := op.rangeParams()
	if err != nil {
		return err
	}
	c := s.Offload
	if c == nil || c.Err != nil || c.Store == nil {
		return failOp("Offload storage is not configured")
	}
	if op.Phase == "" {
		if err := s.setPhase(ctx, op, "queue"); err != nil {
			return err
		}
	}
	plan, protections, err := s.rangeCandidates(ctx, s.DB, op.StationID, start, end, true)
	if err != nil {
		return err
	}
	op.Progress.Total = plan.Count
	op.Progress.Protected, op.Progress.Partial, op.Progress.Missing = plan.Protected, plan.Partial, plan.Missing
	if op.Phase == "queue" {
		from := start
		if day, err := time.Parse(dayLayout, op.Progress.TitleLogDay); err == nil {
			from = day
		}
		next, err := s.queueTitleLogOffload(ctx, op.StationID, from, end)
		op.Progress.TitleLogDay = next.Format(dayLayout)
		full := errors.Is(err, errCopyQueueFull)
		if err != nil && !full {
			return err
		}
		queued := 0
		for _, cand := range plan.Candidates {
			if queued >= 50 || ctx.Err() != nil {
				break
			}
			ok, err := s.queueSegmentOffload(ctx, op.StationID, cand)
			if err != nil {
				return err
			}
			if ok {
				queued++
			}
		}
		if queued > 0 || next.Before(end) {
			_ = s.saveProgress(ctx, op)
			s.WakeOffload()
			if queued == 0 && full {
				return retryIn(30 * time.Second)
			}
			return retryIn(0)
		}
		if err := s.setPhase(ctx, op, "upload"); err != nil {
			return err
		}
	}
	if op.Phase == "upload" {
		var pending, verified, failed int
		var bytes int64
		for _, cand := range plan.Candidates {
			var status string
			var size int64
			err := s.DB.QueryRowContext(ctx, `SELECT status,size_bytes FROM go_segment_offloads WHERE segment_id=?`, cand.id).Scan(&status, &size)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			switch status {
			case "pending":
				pending++
			case "verified":
				verified++
				bytes += size
			default:
				failed++
			}
		}
		op.Progress.Done, op.Progress.Bytes, op.Progress.Skipped = verified, bytes, failed
		_ = s.saveProgress(ctx, op)
		if pending > 0 {
			s.WakeOffload()
			return retryIn(30 * time.Second)
		}
		if err := s.setPhase(ctx, op, "free"); err != nil {
			return err
		}
	}
	if op.Phase == "free" && p.FreeLocal {
		var failures []error
		for _, cand := range plan.Candidates {
			var status, grade, local string
			err := s.DB.QueryRowContext(ctx, `SELECT status,verify_grade,local_state FROM go_segment_offloads WHERE segment_id=?`, cand.id).
				Scan(&status, &grade, &local)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if status != "verified" || local != "present" || (grade != "checksum" && grade != "download") || protections.protects(cand) {
				continue
			}
			if err := s.removeLocal(ctx, cand.id); err != nil {
				failures = append(failures, fmt.Errorf("segment %d: %w", cand.id, err))
			}
		}
		if len(failures) > 0 {
			return errors.Join(failures...)
		}
	}
	return nil
}

// queueSegmentOffload adds an offload row for a segment that has none,
// with its SHA-256 and object name (the same naming as the offload
// worker), and reports whether it added one.
func (s *Server) queueSegmentOffload(ctx context.Context, station int64, cand retentionCandidate) (bool, error) {
	var exists int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_segment_offloads WHERE segment_id=?`, cand.id).Scan(&exists); err != nil {
		return false, err
	}
	if exists > 0 {
		return false, nil
	}
	var slug string
	if err := s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, station).Scan(&slug); err != nil {
		return false, err
	}
	path, err := archive.SafePath(s.Recordings, cand.stored)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, sha, size, err := fileDigests(ctx, path)
	if err != nil {
		return false, err
	}
	key := offloadKey(slug, cand.start, cand.end.Sub(cand.start), cand.salvaged, sha, filepath.Ext(path))
	if !destination.ValidKey(key) {
		return false, nil
	}
	result, err := s.DB.ExecContext(ctx, `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,error,created_at)
		VALUES(?,?,?,?,?,'pending','',?) ON CONFLICT DO NOTHING`, cand.id, s.Offload.Destination, key, size, sha, stamp(s.clock()))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

// stationIDText formats a station id for audit rows.
func stationIDText(id int64) string { return strconv.FormatInt(id, 10) }

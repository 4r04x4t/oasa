package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
)

// retentionBatch bounds how many segment rows one transaction deletes.
const retentionBatch = 500

type rowQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type retentionCandidate struct {
	id       int64
	stored   string
	path     string
	start    time.Time
	end      time.Time
	size     int64
	salvaged bool
}

// StationRetention describes what retention would delete for one station.
// Disabled stations get the same preview so operators can review a policy
// before enabling it.
type StationRetention struct {
	StationID      int64      `json:"station_id"`
	Name           string     `json:"name"`
	Enabled        bool       `json:"enabled"`
	KeepDays       int64      `json:"keep_days"`
	Cutoff         *time.Time `json:"cutoff,omitempty"`
	Candidates     int        `json:"candidates"`
	CandidateBytes int64      `json:"candidate_bytes"`
	OldestStart    *time.Time `json:"oldest_start,omitempty"`
	NewestEnd      *time.Time `json:"newest_end,omitempty"`
	Protected      int        `json:"protected"`
	ProtectedBytes int64      `json:"protected_bytes"`
	AwaitingCopy   int        `json:"awaiting_copy"`
	AwaitingBytes  int64      `json:"awaiting_copy_bytes"`
	MissingFiles   int        `json:"missing_files"`
	Skipped        int        `json:"skipped"`
	candidates     []retentionCandidate
}

type retentionPass struct {
	At         time.Time `json:"at"`
	Mode       string    `json:"mode"`
	Deleted    int       `json:"deleted"`
	FreedBytes int64     `json:"freed_bytes"`
	Failed     bool      `json:"failed"`
}

type timeRange struct{ start, end time.Time }

type retentionProtections struct {
	published map[int64]bool
	offload   map[int64]bool
	ranges    []timeRange
	// kinds names why each range is protected: export, transcript or
	// daily; it is parallel to ranges.
	kinds []string
}

// tag labels the ranges added since the last tag with kind.
func (p *retentionProtections) tag(kind string) {
	for len(p.kinds) < len(p.ranges) {
		p.kinds = append(p.kinds, kind)
	}
}

// protectedBy says why a segment must be kept: "published" (an
// Archive.org job or an unfinished private copy), "export", "transcript",
// "daily", or "" when nothing protects it.
func (p retentionProtections) protectedBy(c retentionCandidate) string {
	if p.published[c.id] || p.offload[c.id] {
		return "published"
	}
	for i, r := range p.ranges {
		if c.start.Before(r.end) && c.end.After(r.start) {
			if i < len(p.kinds) {
				return p.kinds[i]
			}
			return "export"
		}
	}
	return ""
}

func (p retentionProtections) protects(c retentionCandidate) bool {
	return p.protectedBy(c) != ""
}

func tableExists(ctx context.Context, q rowQuerier, name string) (bool, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&count)
	return count > 0, err
}

func scanRanges(rows *sql.Rows, ranges []timeRange) ([]timeRange, error) {
	defer rows.Close()
	for rows.Next() {
		var startText, endText string
		if err := rows.Scan(&startText, &endText); err != nil {
			return nil, err
		}
		start, okStart := parseStoredTime(startText)
		end, okEnd := parseStoredTime(endText)
		if !okStart || !okEnd {
			// An unreadable range protects the whole station rather than nothing.
			return nil, fmt.Errorf("unreadable job range %q-%q", startText, endText)
		}
		ranges = append(ranges, timeRange{start, end})
	}
	return ranges, rows.Err()
}

// loadProtections returns segments retention must keep: segments that have
// any Archive.org segment job, a private copy or offload that is not
// strongly verified or definitively removed, and time ranges needed by unfinished export or
// transcript jobs, the days the daily archive still needs (whole
// days, or from the first unrendered hour of an hourly day) and the gaps of
// recently uploaded days that later recovered audio may still fill. The
// transcript table is optional so this works with and without the
// transcription feature.
func loadProtections(ctx context.Context, q rowQuerier, stationID int64, now time.Time) (retentionProtections, error) {
	p := retentionProtections{published: make(map[int64]bool), offload: make(map[int64]bool)}
	rows, err := q.QueryContext(ctx, `SELECT segment_id FROM go_archive_segment_jobs`)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return p, err
		}
		p.published[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return p, err
	}
	// Failed and unknown copy states also protect the source. Only a
	// strongly verified, deleted or superseded copy ceases to protect it.
	if copies, err := tableExists(ctx, q, "go_destination_uploads"); err != nil {
		return p, err
	} else if copies {
		rows, err = q.QueryContext(ctx, `SELECT CAST(source_id AS INTEGER) FROM go_destination_uploads
			WHERE source_kind='segment' AND (status NOT IN ('verified','deleted','superseded')
			OR (status='verified' AND (verify_grade NOT IN ('checksum','download') OR size_bytes<=0
			OR length(sha256)!=64 OR sha256 GLOB '*[^0-9a-fA-F]*')))`)
		if err != nil {
			return p, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return p, err
			}
			p.published[id] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return p, err
		}
	}
	if offloads, err := tableExists(ctx, q, "go_segment_offloads"); err != nil {
		return p, err
	} else if offloads {
		rows, err = q.QueryContext(ctx, `SELECT segment_id FROM go_segment_offloads
			WHERE status!='verified' OR verify_grade NOT IN ('checksum','download') OR local_state='removing'
			OR size_bytes<=0 OR length(sha256)!=64 OR sha256 GLOB '*[^0-9a-fA-F]*'`)
		if err != nil {
			return p, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return p, err
			}
			p.offload[id] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return p, err
		}
	}
	rows, err = q.QueryContext(ctx, `SELECT start_time,end_time FROM export_jobs
		WHERE station_id=? AND id LIKE 'go-%' AND status IN ('pending','running')`, stationID)
	if err != nil {
		return p, err
	}
	if p.ranges, err = scanRanges(rows, p.ranges); err != nil {
		return p, err
	}
	p.tag("export")
	// Days the daily archive has not rendered yet stay complete until it has.
	if from, ok, err := dailyProtectFrom(ctx, q, stationID); err != nil {
		return p, err
	} else if ok {
		p.ranges = append(p.ranges, timeRange{from, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)})
	}
	late, err := lateAudioRanges(ctx, q, stationID, now)
	if err != nil {
		return p, err
	}
	p.ranges = append(p.ranges, late...)
	p.tag("daily")
	transcripts, err := tableExists(ctx, q, "go_transcript_jobs")
	if err != nil || !transcripts {
		return p, err
	}
	rows, err = q.QueryContext(ctx, `SELECT start_time,end_time FROM go_transcript_jobs
		WHERE station_id=? AND status NOT IN ('completed','failed')`, stationID)
	if err != nil {
		return p, err
	}
	p.ranges, err = scanRanges(rows, p.ranges)
	p.tag("transcript")
	return p, err
}

// RetentionPlan computes, for every station, the segments a retention pass
// would delete now. It reads only indexed rows and never changes anything.
func (s *Server) RetentionPlan(ctx context.Context) ([]StationRetention, error) {
	if s.Recordings == "" {
		return nil, errors.New("recordings directory is not configured")
	}
	now := s.clock()
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id,s.name,s.retention_days,p.station_id IS NOT NULL
		FROM stations s LEFT JOIN go_retention_policies p ON p.station_id=s.id WHERE `+stationActive("s.id")+` ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	var plan []StationRetention
	for rows.Next() {
		var station StationRetention
		var days sql.NullInt64
		if err := rows.Scan(&station.StationID, &station.Name, &days, &station.Enabled); err != nil {
			rows.Close()
			return nil, err
		}
		station.KeepDays = days.Int64
		plan = append(plan, station)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for i := range plan {
		if err := s.planStation(ctx, now, &plan[i]); err != nil {
			return nil, fmt.Errorf("station %d: %w", plan[i].StationID, err)
		}
	}
	return plan, nil
}

func (s *Server) planStation(ctx context.Context, now time.Time, station *StationRetention) error {
	if station.KeepDays < 1 || station.KeepDays > 3650 {
		// Invalid legacy values never select anything.
		station.Enabled = false
		return nil
	}
	cutoff := now.Add(-time.Duration(station.KeepDays) * 24 * time.Hour)
	station.Cutoff = &cutoff
	protections, err := loadProtections(ctx, s.DB, station.StationID, now)
	if err != nil {
		return err
	}
	var plan rangePlan
	err = s.scanCandidates(ctx, s.DB, station.StationID, func(c retentionCandidate) string {
		if c.end.Before(cutoff) {
			return "in"
		}
		return ""
	}, protections, &plan)
	if err != nil {
		return err
	}
	eligible, err := s.eligibleOffloads(ctx, station.StationID)
	if err != nil {
		return err
	}
	for _, c := range plan.Candidates {
		info, err := os.Stat(c.path)
		if errors.Is(err, fs.ErrNotExist) {
			// A remote-only segment already has no local copy to remove.
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			plan.Skipped++
			continue
		}
		if size, ok := eligible[c.id]; !ok || size != info.Size() || size != c.size {
			station.AwaitingCopy++
			station.AwaitingBytes += c.size
			continue
		}
		station.candidates = append(station.candidates, c)
		station.Candidates++
		station.CandidateBytes += c.size
		if station.OldestStart == nil || c.start.Before(*station.OldestStart) {
			start := c.start
			station.OldestStart = &start
		}
		if station.NewestEnd == nil || c.end.After(*station.NewestEnd) {
			end := c.end
			station.NewestEnd = &end
		}
	}
	station.Protected, station.ProtectedBytes = plan.Protected, plan.ProtectedBytes
	station.MissingFiles, station.Skipped = plan.Missing, plan.Skipped
	return nil
}

// eligibleOffloads identifies locally present copies whose stored verification
// is strong enough for a fresh readback. The readback itself happens before
// removal; this query alone is not evidence that an object still exists.
func (s *Server) eligibleOffloads(ctx context.Context, stationID int64) (map[int64]int64, error) {
	eligible := make(map[int64]int64)
	if s.Offload == nil || s.Offload.Err != nil {
		return eligible, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT o.segment_id,o.destination,o.object_key,o.size_bytes
		FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
		WHERE g.station_id=? AND o.status='verified' AND o.local_state IN ('present','hydrated')
		AND o.verify_grade IN ('checksum','download') AND o.size_bytes>0
		AND length(o.sha256)=64 AND o.sha256 NOT GLOB '*[^0-9a-fA-F]*'
		AND NOT EXISTS (SELECT 1 FROM go_offload_remote_deletions d
			WHERE d.object_key=o.object_key AND d.state IN ('pending','failed'))`, stationID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, size int64
		var dest, key string
		if err := rows.Scan(&id, &dest, &key, &size); err != nil {
			rows.Close()
			return nil, err
		}
		if strings.HasPrefix(key, "segments/") && destination.ValidKey(key) && s.offloadStore(dest) != nil {
			eligible[id] = size
		}
	}
	return eligible, errors.Join(rows.Err(), rows.Close())
}

// rangePlan is what a deletion or move would touch.
type rangePlan struct {
	Candidates     []retentionCandidate
	Count          int
	Bytes          int64
	Protected      int
	ProtectedBytes int64
	ProtectedBy    map[string]int
	Partial        int
	Missing        int
	Skipped        int
	Oldest, Newest *time.Time
}

// scanCandidates reads a station's completed segments. filter returns
// "in" for a segment to consider, "partial" for one that only partly
// overlaps the selection (it is counted, never touched), and "" for others.
// Protected segments and segments whose file is missing are counted and
// left out.
func (s *Server) scanCandidates(ctx context.Context, q rowQuerier, stationID int64, filter func(retentionCandidate) string,
	protections retentionProtections, plan *rangePlan) error {
	if plan.ProtectedBy == nil {
		plan.ProtectedBy = map[string]int{"published": 0, "export": 0, "transcript": 0, "daily": 0}
	}
	rows, err := q.QueryContext(ctx, `SELECT g.id,g.filepath,g.start_time,COALESCE(g.end_time,''),COALESCE(g.size_bytes,0),
		v.segment_id IS NOT NULL FROM segments g LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		WHERE g.station_id=? AND g.status IN ('completed','duplicate') ORDER BY g.start_time,g.id`, stationID)
	if err != nil {
		return err
	}
	var list []retentionCandidate
	for rows.Next() {
		var c retentionCandidate
		var startText, endText string
		if err := rows.Scan(&c.id, &c.stored, &startText, &endText, &c.size, &c.salvaged); err != nil {
			rows.Close()
			return err
		}
		var okStart, okEnd bool
		c.start, okStart = parseStoredTime(startText)
		c.end, okEnd = parseStoredTime(endText)
		if !okStart || !okEnd {
			plan.Skipped++
			continue
		}
		list = append(list, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	folders := map[string]string{}
	for _, c := range list {
		switch filter(c) {
		case "in":
		case "partial":
			plan.Partial++
			continue
		default:
			continue
		}
		if kind := protections.protectedBy(c); kind != "" {
			plan.Protected++
			plan.ProtectedBytes += c.size
			plan.ProtectedBy[kind]++
			continue
		}
		c.path, err = s.scanPath(folders, c.stored)
		if errors.Is(err, fs.ErrNotExist) {
			// A segment whose local copy offload removed is still deleted,
			// with its remote copy tombstoned.
			if path, ok, offErr := s.offloadRemovedPath(ctx, q, c.id, c.stored); offErr != nil {
				return offErr
			} else if ok {
				c.path, err = path, nil
			}
		}
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// A missing file may be an unmounted volume; its row is kept.
			plan.Missing++
			continue
		case err != nil:
			plan.Skipped++
			continue
		}
		plan.Candidates = append(plan.Candidates, c)
		plan.Count++
		plan.Bytes += c.size
		if plan.Oldest == nil || c.start.Before(*plan.Oldest) {
			start := c.start
			plan.Oldest = &start
		}
		if plan.Newest == nil || c.end.After(*plan.Newest) {
			end := c.end
			plan.Newest = &end
		}
	}
	return nil
}

// scanPath is archive.SafePath for the many files of one scan: folders keeps
// the resolved run folders, so that they are resolved once and not again for
// every file. Whoever removes or moves a file checks its path again.
func (s *Server) scanPath(folders map[string]string, stored string) (string, error) {
	dir, name := filepath.Split(stored)
	folder, known := folders[dir]
	if !known && filepath.IsAbs(stored) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil && withinRoot(s.Recordings, filepath.Join(resolved, name)) {
			folder = resolved
		}
		folders[dir] = folder
	}
	if folder != "" {
		path := filepath.Join(folder, name)
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			return path, nil
		}
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return archive.SafePath(s.Recordings, stored)
}

// withinRoot is a lexical check used before removing a recorded path. It
// accepts root as configured and with its symbolic links resolved.
func withinRoot(root, path string) bool {
	_, ok := rootOf(root, path)
	return ok
}

// rootOf returns the form of root, as configured or with its symbolic links
// resolved, that path lies below. Stored paths may use either.
func rootOf(root, path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	path = filepath.Clean(path)
	for _, prefix := range append(rootPrefixes(root), rootPrefixes(resolved)...) {
		if strings.HasPrefix(path, prefix) {
			return filepath.Clean(prefix), true
		}
	}
	return "", false
}

type tombstone struct {
	id   int64
	path string
}

// removeTombstoned deletes files whose rows were already removed and records
// the outcome. A file whose path was indexed again meanwhile is left alone.
func (s *Server) removeTombstoned(ctx context.Context, stones []tombstone) error {
	var failures []error
	for _, stone := range stones {
		if err := s.removeTombstone(ctx, stone); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Server) removeTombstone(ctx context.Context, stone tombstone) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored, reason string
	err = tx.QueryRowContext(ctx, `SELECT filepath,reason FROM go_retention_deletions WHERE id=? AND file_removed=0`, stone.id).Scan(&stored, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if stored != stone.path {
		return fmt.Errorf("tombstone %d changed path", stone.id)
	}
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, stone.path).Scan(&live); err != nil {
		return err
	}
	state := 1
	switch {
	case live > 0:
		state = 2
	case reason == "retention" || reason == "cap" || reason == "daily":
		return fmt.Errorf("automatic deletion %d has no verified-copy evidence; the file needs manual inspection", stone.id)
	case !withinRoot(s.Recordings, stone.path):
		return fmt.Errorf("tombstone %d is outside the recordings directory", stone.id)
	default:
		parent, err := filepath.EvalSymlinks(filepath.Dir(stone.path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("tombstone %d: %w", stone.id, err)
		}
		if err == nil {
			path := filepath.Join(parent, filepath.Base(stone.path))
			if !withinRoot(s.Recordings, path) {
				return fmt.Errorf("tombstone %d is outside the recordings directory", stone.id)
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("tombstone %d: %w", stone.id, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_retention_deletions SET file_removed=? WHERE id=?`, state, stone.id); err != nil {
		return err
	}
	return tx.Commit()
}

// finishTombstones completes deletions interrupted between the database
// commit and the file removal.
func (s *Server) finishTombstones(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,filepath FROM go_retention_deletions WHERE file_removed=0 ORDER BY id`)
	if err != nil {
		return err
	}
	var stones []tombstone
	for rows.Next() {
		var stone tombstone
		if err := rows.Scan(&stone.id, &stone.path); err != nil {
			rows.Close()
			return err
		}
		stones = append(stones, stone)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return s.removeTombstoned(ctx, stones)
}

// salvagedOriginal returns the unindexed interrupted file a salvaged copy was
// made from, if it still exists next to it.
func salvagedOriginal(path string) (string, int64, bool) {
	name := filepath.Base(path)
	rest, ok := strings.CutPrefix(name, "salvaged-")
	if !ok {
		return "", 0, false
	}
	original := filepath.Join(filepath.Dir(path), "segment-"+rest)
	info, err := os.Lstat(original)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, false
	}
	return original, info.Size(), true
}

// offloadRemovedPath returns the cleaned stored path of a segment whose local
// copy offload removed (or is removing), when it lies inside the
// recordings directory.
func (s *Server) offloadRemovedPath(ctx context.Context, q rowQuerier, segmentID int64, stored string) (string, bool, error) {
	var state string
	err := q.QueryRowContext(ctx, `SELECT local_state FROM go_segment_offloads WHERE segment_id=? AND object_key LIKE 'segments/%'`, segmentID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	path := filepath.Clean(stored)
	if (state != "removed" && state != "removing") || !filepath.IsAbs(path) || !withinRoot(s.Recordings, path) {
		return "", false, nil
	}
	return path, true, nil
}

// tombstoneRemoteCopies records the offloaded copies of segments about to be
// deleted. They are deleted by the offload worker only when
// OASA_OFFLOAD_DELETE_REMOTE is on; otherwise they are kept. Every path
// that deletes segment rows must call it first (deleteBatch does).
func (s *Server) tombstoneRemoteCopies(ctx context.Context, tx *sql.Tx, stationID int64, segmentIDs []int64, reason string) error {
	state := "kept"
	if s.Offload != nil && s.Offload.DeleteRemote {
		state = "pending"
	}
	now := s.clock().UTC().Format(time.RFC3339Nano)
	for _, id := range segmentIDs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_offload_remote_deletions
			(destination,object_key,station_id,size_bytes,reason,state,attempts,error,created_at,updated_at)
			SELECT o.destination,o.object_key,?,o.size_bytes,?,?,0,'',?,?
			FROM go_segment_offloads o JOIN segments s ON s.id=o.segment_id
			WHERE o.segment_id=? AND s.station_id=? AND o.object_key LIKE 'segments/%'`,
			stationID, reason, state, now, now, id, stationID); err != nil {
			return err
		}
	}
	return nil
}

func candidateStillMatches(ctx context.Context, q rowQuerier, stationID int64, c retentionCandidate) (bool, error) {
	var startText, endText string
	var size int64
	var salvaged bool
	err := q.QueryRowContext(ctx, `SELECT g.start_time,COALESCE(g.end_time,''),COALESCE(g.size_bytes,0),
		v.segment_id IS NOT NULL FROM segments g LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		WHERE g.id=? AND g.station_id=? AND g.filepath=? AND g.status IN ('completed','duplicate')`,
		c.id, stationID, c.stored).Scan(&startText, &endText, &size, &salvaged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	start, validStart := parseStoredTime(startText)
	end, validEnd := parseStoredTime(endText)
	return validStart && validEnd && start.Equal(c.start) && end.Equal(c.end) &&
		size == c.size && salvaged == c.salvaged, nil
}

// deleteBatch deletes segment rows and then their files, crash-safely. reason
// is retention, daily, manual, moved or offload; opID names the operation
// that asked for it, if any. Segments in use right now are skipped.
func (s *Server) deleteBatch(ctx context.Context, stationID int64, batch []retentionCandidate, reason, opID string) (int, int64, error) {
	if reason == "retention" || reason == "cap" || reason == "daily" {
		return 0, 0, errors.New("automatic deletion requires a verified-copy removal path")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	// Protections are read again inside the transaction; a job committed
	// after this snapshot makes the transaction's first write fail instead.
	protections, err := loadProtections(ctx, tx, stationID, s.clock())
	if err != nil {
		return 0, 0, err
	}
	now := s.clock().Format(time.RFC3339Nano)
	var stones []tombstone
	deleted, freed := 0, int64(0)
	insert := func(path string, c retentionCandidate, size int64, state int) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO go_retention_deletions
			(station_id,filepath,start_time,end_time,size_bytes,deleted_at,file_removed,reason,op_id) VALUES (?,?,?,?,?,?,?,?,?)`,
			stationID, path, c.start.Format(time.RFC3339Nano), c.end.Format(time.RFC3339Nano), size, now, state, reason, opID)
		if err != nil {
			return err
		}
		if state != 0 {
			return nil
		}
		id, err := result.LastInsertId()
		stones = append(stones, tombstone{id, path})
		return err
	}
	for _, c := range batch {
		if protections.protects(c) || s.pinned(c.id) {
			continue
		}
		current, err := candidateStillMatches(ctx, tx, stationID, c)
		if err != nil {
			return 0, 0, err
		}
		if !current {
			continue
		}
		if err := s.tombstoneRemoteCopies(ctx, tx, stationID, []int64{c.id}, reason); err != nil {
			return 0, 0, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM segments WHERE id=? AND station_id=? AND filepath=?`, c.id, stationID, c.stored)
		if err != nil {
			return 0, 0, err
		}
		if n, err := result.RowsAffected(); err != nil {
			return 0, 0, err
		} else if n != 1 {
			continue
		}
		if err := insert(c.path, c, c.size, 0); err != nil {
			return 0, 0, err
		}
		deleted++
		freed += c.size
		if !c.salvaged {
			continue
		}
		if path, size, ok := salvagedOriginal(c.path); ok {
			var indexed int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, path).Scan(&indexed); err != nil {
				return 0, 0, err
			}
			if indexed == 0 {
				// Preserve the unverified interrupted original, but keep
				// recovery from indexing it as a new segment.
				if err := insert(path, c, size, 2); err != nil {
					return 0, 0, err
				}
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return deleted, freed, s.removeTombstoned(ctx, stones)
}

// RetentionPass applies every enabled station's policy once. Without
// RetentionDelete it only logs what it would remove locally. Every removal
// reads the remote copy back, so other deletions get their turn in between.
func (s *Server) RetentionPass(ctx context.Context) (retentionPass, error) {
	pass := retentionPass{At: s.clock(), Mode: "report"}
	if s.RetentionDelete {
		pass.Mode = "delete"
	}
	var failures []error
	s.retentionMu.Lock()
	if err := s.finishTombstones(ctx); err != nil {
		failures = append(failures, fmt.Errorf("unfinished deletions: %w", err))
	}
	plan, err := s.RetentionPlan(ctx)
	s.retentionMu.Unlock()
	if err != nil {
		failures = append(failures, err)
	}
	for _, station := range plan {
		if station.Enabled && station.Cutoff != nil {
			if err := s.retainTitleLogs(ctx, station.StationID, *station.Cutoff); err != nil {
				failures = append(failures, fmt.Errorf("station %d title logs: %w", station.StationID, err))
			}
		}
		if !station.Enabled || station.Candidates == 0 {
			continue
		}
		if !s.RetentionDelete {
			log.Printf("retention station %d (report only): would remove %d local copies, %d bytes, ended before %s",
				station.StationID, station.Candidates, station.CandidateBytes, station.Cutoff.Format(time.RFC3339))
			continue
		}
		deleted, freed := 0, int64(0)
		for _, c := range station.candidates {
			s.retentionMu.Lock()
			removed, err := s.startLocalRemoval(ctx, c.id, &automaticRemoval{station: station.StationID, candidate: c, reason: "retention"})
			s.retentionMu.Unlock()
			if err != nil {
				failures = append(failures, fmt.Errorf("station %d: %w", station.StationID, err))
				continue
			}
			if removed {
				deleted++
				freed += c.size
			}
		}
		pass.Deleted += deleted
		pass.FreedBytes += freed
		if deleted > 0 {
			s.systemAudit(ctx, "retention.delete", "station", strconv.FormatInt(station.StationID, 10),
				map[string]any{"deleted": deleted, "freed_bytes": freed, "local_only": true})
		}
		log.Printf("retention station %d: removed %d local copies, %d bytes, ended before %s",
			station.StationID, deleted, freed, station.Cutoff.Format(time.RFC3339))
	}
	err = errors.Join(failures...)
	pass.Failed = err != nil
	s.retentionLast.Store(&pass)
	return pass, err
}

// RunRetention runs a pass after initialDelay, so recovery can index earlier
// runs first, and then at every interval.
func (s *Server) RunRetention(ctx context.Context, initialDelay, interval time.Duration) error {
	if interval <= 0 {
		interval = time.Hour
	}
	timer := time.NewTimer(initialDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if _, err := s.RetentionPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("retention: %v", err)
		}
		timer.Reset(interval)
	}
}

func setRetentionPolicy(ctx context.Context, exec sqlExecer, stationID int64, enabled bool, now time.Time) error {
	if !enabled {
		_, err := exec.ExecContext(ctx, `DELETE FROM go_retention_policies WHERE station_id=?`, stationID)
		return err
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO go_retention_policies(station_id,enabled_at) VALUES (?,?)
		ON CONFLICT(station_id) DO NOTHING`, stationID, now.Format(time.RFC3339Nano))
	return err
}

func (s *Server) retentionReport(w http.ResponseWriter, r *http.Request) {
	plan, err := s.RetentionPlan(r.Context())
	if err != nil {
		log.Printf("retention preview: %v", err)
		failure(w, http.StatusInternalServerError, "The retention preview cannot be prepared")
		return
	}
	var deleted, freed, pending, remotePending int64
	if err := s.DB.QueryRowContext(r.Context(), `SELECT
		COALESCE(sum(CASE WHEN file_removed=1 AND reason!='moved' THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN file_removed=1 AND reason!='moved' THEN size_bytes ELSE 0 END),0),
		COALESCE(sum(CASE WHEN file_removed=0 AND reason IN ('retention','cap','daily') THEN 1 ELSE 0 END),0)
		FROM go_retention_deletions`).Scan(&deleted, &freed, &pending); err != nil {
		failure(w, http.StatusInternalServerError, "The retention log cannot be read")
		return
	}
	if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM go_offload_remote_deletions
		WHERE state='pending' AND reason IN ('retention','cap','daily')`).Scan(&remotePending); err != nil {
		failure(w, http.StatusInternalServerError, "The retention log cannot be read")
		return
	}
	last := s.retentionLast.Load()
	if plan == nil {
		plan = []StationRetention{}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"delete_enabled": s.RetentionDelete, "stations": plan,
		"last_pass": last, "deleted_files": deleted, "freed_bytes": freed, "unverified_pending": pending,
		"unverified_remote_pending": remotePending})
}

var titleLogName = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.txt$`)

// retainTitleLogs reports old title logs; they stay until their own copy
// verification and crash-safe removal are supported.
func (s *Server) retainTitleLogs(ctx context.Context, stationID int64, cutoff time.Time) error {
	var slug string
	if err := s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, stationID).Scan(&slug); err != nil {
		return err
	}
	if !stationSlug.MatchString(slug) {
		return nil
	}
	root, err := filepath.Abs(s.Recordings)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, slug, "metadata")
	for _, part := range []string{filepath.Join(root, slug), dir} {
		info, err := os.Lstat(part)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("the title log directory is not a plain directory")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var old []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !titleLogName.MatchString(entry.Name()) {
			continue
		}
		day, err := time.Parse(dayLayout, strings.TrimSuffix(entry.Name(), ".txt"))
		if err != nil || day.Add(24*time.Hour).After(cutoff) {
			continue
		}
		old = append(old, entry.Name())
	}
	if len(old) == 0 {
		return nil
	}
	log.Printf("retention station %d: kept %d title log files without verified-copy removal, ended before %s",
		stationID, len(old), cutoff.Format(time.RFC3339))
	return nil
}

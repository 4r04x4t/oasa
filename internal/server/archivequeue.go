package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
	"onlineaudiostreamarchiver/internal/limits"
)

// The Archive.org queue is one worker (RunArchiveUploads) for every
// Archive.org call: clips, segments and daily files are uploaded one at a
// time, paced (minimum interval, spacing per item, a daily file cap,
// check_limit before each PUT), backed off on 503 SlowDown and 429, paused
// on rejected keys, and never re-upload content Archive.org already holds.

// ArchivePacing spaces Archive.org writes. Its zero value means no pacing.
type ArchivePacing struct {
	// MinInterval is the minimum time between two PUTs.
	MinInterval time.Duration
	// ItemSpacing is the minimum time between two writes to one item.
	ItemSpacing time.Duration
	// DailyFileCap is the number of PUTs per UTC day; 0 means no cap.
	DailyFileCap int
	// MinRateKbps is the slowest upload speed the upload deadline assumes,
	// in kbit/s (OASA_ARCHIVE_MIN_KBPS); 0 means 200.
	MinRateKbps int
}

// archiveQueueMemory is the worker's in-memory pacing state.
type archiveQueueMemory struct {
	mu                sync.Mutex
	slowUntil         time.Time
	limitSince        time.Time
	limitUntil        time.Time
	nextAllowed       time.Time
	reason            string
	items             map[string]cachedItem
	searches          map[string]cachedSearch
	searchLogged      bool
	lastMetadataWrite time.Time
	lastUpdateScan    time.Time
	// lastLimit is the last check_limit call: when, whether Archive.org
	// reported the account over its limit, and whether the call failed.
	lastLimitAt     time.Time
	lastLimitOver   bool
	lastLimitFailed bool
	// current is the file being sent now, nil between uploads.
	current *currentUpload
}

// currentUpload is the Archive.org upload in progress. The queue sends one
// file at a time.
type currentUpload struct {
	name, item string
	station    int64
	size       int64
	since      time.Time
	sent       atomic.Int64
}

// currentArchiveUpload describes the upload in progress for the interface, or
// nil. The sent bytes are those handed to the network; Archive.org's own check
// follows after the last one.
func (s *Server) currentArchiveUpload() any {
	s.archiveState.mu.Lock()
	defer s.archiveState.mu.Unlock()
	c := s.archiveState.current
	if c == nil {
		return nil
	}
	return map[string]any{"name": c.name, "item_id": c.item, "station_id": c.station, "size_bytes": c.size,
		"sent_bytes": min(c.sent.Load(), c.size), "since": c.since.UTC().Format(time.RFC3339)}
}

// manualPause is the paused_reason of a pause requested by an admin; it
// lasts until an admin resumes, also when the keys change.
const manualPause = "Paused by an administrator"

// archiveDeferredMessage explains a file deferred because Archive.org
// stayed over its upload limit (check_limit) for an hour.
const archiveDeferredMessage = "Archive.org stayed over its upload limit for an hour; nothing was sent, and the upload is tried again later"

// sourceUnavailableMessage explains a file that waits because its audio
// could not be prepared, usually a segment stored only at the offload
// destination.
const sourceUnavailableMessage = "The audio is not available right now, for example because the offload destination cannot be reached; retrying"

// archiveWithdrawnMessage explains a file that was queued under a rights
// confirmation that the station's rule no longer has.
const archiveWithdrawnMessage = "Not uploaded: Archive.org uploading was turned off in the station's rule"

// archiveForbiddenMessage explains a 403 for one item: the keys work, but
// may not write to it.
const archiveForbiddenMessage = "Archive.org refused writing to this item (HTTP 403); it may belong to another account. It is not retried automatically"

type cachedItem struct {
	at   time.Time
	item internetarchive.Item
}

type cachedSearch struct {
	at   time.Time
	hits []internetarchive.SearchHit
	err  bool
}

const (
	checkLimitCap    = time.Hour
	itemCacheTTL     = 10 * time.Minute
	searchCacheTTL   = 6 * time.Hour
	uploadBackoffMin = 30 * time.Second
	uploadBackoffMax = 30 * time.Minute
)

func (s *Server) setQueueState(next time.Time, reason string) {
	s.archiveState.mu.Lock()
	s.archiveState.nextAllowed, s.archiveState.reason = next, reason
	s.archiveState.mu.Unlock()
}

// archiveQueueState is the queue state shown in the UI and the dashboard:
// next_allowed_at and one of the reasons min_interval, item_spacing,
// slowdown_backoff, over_limit, daily_cap, cap_reached (usage-caps),
// paused_auth, rate_limited, idle.
func (s *Server) archiveQueueState(ctx context.Context) map[string]any {
	s.archiveState.mu.Lock()
	next, reason := s.archiveState.nextAllowed, s.archiveState.reason
	s.archiveState.mu.Unlock()
	if paused, why := s.archivePaused(ctx); paused {
		reason = "paused_auth"
		if why == manualPause {
			reason = "paused_manual"
		}
	}
	if reason == "" {
		reason = "idle"
	}
	state := map[string]any{"reason": reason, "next_allowed_at": ""}
	if !next.IsZero() && reason != "idle" && reason != "paused_auth" && reason != "paused_manual" {
		state["next_allowed_at"] = next.UTC().Format(time.RFC3339)
	}
	var today int
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_puts WHERE sent_at>=?`, copyStamp(utcMidnight(s.clock()))).Scan(&today)
	state["files_today"], state["daily_file_cap"] = today, s.ArchivePacing.DailyFileCap
	var skipped int
	var saved int64
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(size_bytes),0) FROM go_daily_archive_files WHERE status='skipped_duplicate'`).Scan(&skipped, &saved)
	state["skipped_duplicates"], state["bytes_saved"] = skipped, saved
	return state
}

func utcMidnight(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// defaultMinUploadKbps is the upload speed the deadline assumes when
// ArchivePacing.MinRateKbps is 0 (OASA_ARCHIVE_MIN_KBPS default).
const defaultMinUploadKbps = 200

// uploadDeadline bounds one upload: 6 hours, or longer when a file of size
// bytes would need more at minKbps kbit/s, so large daily files are not cut
// off at moderate speeds.
func uploadDeadline(size int64, minKbps int) time.Duration {
	if minKbps <= 0 {
		minKbps = defaultMinUploadKbps
	}
	const floor = 6 * time.Hour
	if size <= 0 {
		return floor
	}
	seconds := float64(size) * 8 / (float64(minKbps) * 1000)
	if need := time.Duration(seconds * float64(time.Second)); need > floor {
		return need
	}
	return floor
}

// uploadBackoff is the wait after the n-th refused attempt (n >= 1): from
// 30 s doubling up to 30 min, plus up to 20 % jitter, and at least after.
func uploadBackoff(n int, after time.Duration) time.Duration {
	d := uploadBackoffMin
	for i := 1; i < n && d < uploadBackoffMax; i++ {
		d *= 2
	}
	if d > uploadBackoffMax {
		d = uploadBackoffMax
	}
	d += time.Duration(rand.Int64N(int64(d)/5 + 1))
	if after > d {
		d = after
	}
	return d
}

// verifyBackoff is the wait before the next verification of a staged file:
// 1, 2, 5, 15 and 30 minutes, then hourly.
func verifyBackoff(n int) time.Duration {
	steps := []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}
	if n >= 1 && n <= len(steps) {
		return steps[n-1]
	}
	return time.Hour
}

// archivePaused reports whether the queue is paused after the keys were
// refused. A pause ends by itself when the configured keys change.
func (s *Server) archivePaused(ctx context.Context) (bool, string) {
	var reason, fingerprint string
	err := s.DB.QueryRowContext(ctx, `SELECT paused_reason,key_fingerprint FROM go_archive_queue_state WHERE id=1`).Scan(&reason, &fingerprint)
	if err != nil || reason == "" {
		return false, ""
	}
	if fingerprint != s.ArchiveKeyFingerprint && reason != manualPause {
		_, _ = s.DB.ExecContext(ctx, `UPDATE go_archive_queue_state SET paused_reason='',paused_at='',updated_at=? WHERE id=1`, copyStamp(s.clock()))
		return false, ""
	}
	return true, reason
}

func (s *Server) pauseArchiveQueue(ctx context.Context, reason string) error {
	now := copyStamp(s.clock())
	_, err := s.DB.ExecContext(ctx, `INSERT INTO go_archive_queue_state(id,paused_reason,paused_at,key_fingerprint,updated_at) VALUES(1,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET paused_reason=excluded.paused_reason,paused_at=excluded.paused_at,
		key_fingerprint=excluded.key_fingerprint,updated_at=excluded.updated_at`, reason, now, s.ArchiveKeyFingerprint, now)
	log.Printf("Archive.org queue paused: %s", reason)
	return err
}

func (s *Server) resumeArchiveQueue(w http.ResponseWriter, r *http.Request) {
	if err := resumeArchiveQueueWith(r.Context(), s.DB, s.clock()); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "resumed"})
}

// resumeArchiveQueueWith ends any pause of the Archive.org queue.
func resumeArchiveQueueWith(ctx context.Context, exec sqlExecer, now time.Time) error {
	_, err := exec.ExecContext(ctx, `UPDATE go_archive_queue_state SET paused_reason='',paused_at='',updated_at=? WHERE id=1`, copyStamp(now))
	return err
}

// pauseArchiveQueueWith pauses the Archive.org queue until an admin
// resumes it. Uploads already running finish.
func pauseArchiveQueueWith(ctx context.Context, exec sqlExecer, now time.Time, fingerprint string) error {
	stamp := copyStamp(now)
	_, err := exec.ExecContext(ctx, `INSERT INTO go_archive_queue_state(id,paused_reason,paused_at,key_fingerprint,updated_at) VALUES(1,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET paused_reason=excluded.paused_reason,paused_at=excluded.paused_at,
		key_fingerprint=excluded.key_fingerprint,updated_at=excluded.updated_at`, manualPause, stamp, fingerprint, stamp)
	return err
}

// pauseArchiveQueueRequest is POST /api/archiveorg/pause.
func (s *Server) pauseArchiveQueueRequest(w http.ResponseWriter, r *http.Request) {
	if err := pauseArchiveQueueWith(r.Context(), s.DB, s.clock(), s.ArchiveKeyFingerprint); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
		return
	}
	log.Printf("Archive.org queue paused by an administrator")
	jsonResponse(w, http.StatusOK, map[string]string{"status": "paused"})
}

// archiveJobAction retries a failed or unverified clip upload, or skips a job
// in conflict or, without keys, one that waits: POST
// /api/archiveorg/jobs/{id}/retry|skip.
func (s *Server) archiveJobAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/archiveorg/jobs/"), "/")
	if len(parts) != 2 || !safeJobID.MatchString(parts[0]) {
		http.NotFound(w, r)
		return
	}
	var statement string
	switch parts[1] {
	case "retry":
		statement = `UPDATE %s SET status='pending',attempts=0,next_attempt_at='',next_check_at='',staged_at='',error='',updated_at=?
			WHERE id=? AND status IN ('failed','conflict')`
	case "skip":
		statement = `UPDATE %s SET status='skipped',error='Skipped by an administrator',updated_at=? WHERE id=? AND status IN (` +
			s.skippableStates(`'failed','conflict','pending'`) + `)`
	default:
		http.NotFound(w, r)
		return
	}
	var changed int64
	for _, table := range []string{"go_archive_jobs", "go_archive_segment_jobs"} {
		result, err := s.DB.ExecContext(r.Context(), fmt.Sprintf(statement, table), s.clock().Format(time.RFC3339Nano), parts[0])
		if err != nil {
			failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
			return
		}
		n, _ := result.RowsAffected()
		changed += n
	}
	if changed == 0 {
		failure(w, http.StatusConflict, "The upload cannot be changed in its current state")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": map[string]string{"retry": "pending", "skip": "skipped"}[parts[1]]})
}

// RunArchiveUploads must run once on the durable worker, independently of
// capture.
func (s *Server) RunArchiveUploads(ctx context.Context) error {
	if s.Archive == nil {
		return errors.New("Archive.org is not configured")
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.processArchiveUpload(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Archive.org queue: %v", err)
		}
		if err := s.processArchiveMetadata(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Archive.org metadata: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// resetInterruptedArchiveWork settles what an earlier pass or process left in
// progress: after a crash, or when the last status write failed. Interrupted
// uploads are verified before anything is sent again.
func (s *Server) resetInterruptedArchiveWork(ctx context.Context) error {
	now := s.clock()
	for _, table := range []string{"go_archive_jobs", "go_archive_segment_jobs", "go_daily_archive_files", "go_archive_index_files"} {
		if err := s.execRetry(ctx, `UPDATE `+table+` SET status='uncertain',staged_at=?,
			error='The upload was interrupted; waiting for verification',updated_at=? WHERE status='uploading'`,
			copyStamp(now), now.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return s.execRetry(ctx, `UPDATE go_daily_archive_metadata SET status='pending' WHERE status='writing'`)
}

// ResetUnservedJobs handles the interrupted transcripts and Archive.org
// uploads when no transcription engine or no Archive.org key is configured
// any more, so that no worker does it. A job left 'running' or 'uploading'
// could not be deleted, and renaming or deleting its station would wait for
// it. main calls it at startup.
func (s *Server) ResetUnservedJobs(ctx context.Context) error {
	var transcripts, uploads error
	if len(s.Transcribers) == 0 {
		transcripts = s.resetInterruptedTranscripts(ctx)
	}
	if s.Archive == nil {
		uploads = s.resetInterruptedArchiveWork(ctx)
	}
	return errors.Join(transcripts, uploads)
}

// processArchiveUpload uploads at most one file, or, when nothing could be
// uploaded now, verifies staged files.
func (s *Server) processArchiveUpload(ctx context.Context) error {
	if s.Archive == nil {
		return errors.New("Archive.org is not configured")
	}
	// One worker does all Archive.org writes, so nothing is in progress now.
	if err := s.resetInterruptedArchiveWork(ctx); err != nil {
		return err
	}
	worked, err := s.uploadNextArchiveFile(ctx)
	if err != nil || worked {
		return err
	}
	for _, table := range []string{"go_archive_jobs", "go_archive_segment_jobs", "go_daily_archive_files", "go_archive_index_files"} {
		if err := s.verifyArchiveUpload(ctx, table); err != nil {
			return err
		}
	}
	return nil
}

// archiveCandidate is the next file to upload.
type archiveCandidate struct {
	kind, id, sourceID, item, name, title, description string
	station                                            int64
	day, part, fileKind                                string
	revision                                           int
	derive                                             bool
	start, end                                         time.Time
}

// archiveUploadAllowed is the SQL predicate that a queued file of the kind
// may still be published; table is its table or alias. Day files, index
// files and automatic clips need the rule's current rights confirmation;
// clips and segments published by hand carry their own.
func archiveUploadAllowed(kind, table string) string {
	const confirmed = "r.upload=1 AND r.rights_confirmed_at!=''"
	switch kind {
	case "daily", "index":
		return "EXISTS (SELECT 1 FROM go_daily_archive_rules r WHERE r.station_id=" + table + ".station_id AND " + confirmed + ")"
	case "export":
		return "(" + table + ".automatic=0 OR EXISTS (SELECT 1 FROM export_jobs ae JOIN go_daily_archive_rules r ON r.station_id=ae.station_id " +
			"WHERE ae.id=" + table + ".export_id AND r.upload_clips=1 AND " + confirmed + "))"
	}
	return "1"
}

// skipWithdrawnUploads takes the files that may no longer be published out
// of the queue, so their days can finish. They are skipped, not "local":
// they may have no other copy, and skipped files are never deleted.
func (s *Server) skipWithdrawnUploads(ctx context.Context) error {
	for kind, table := range map[string]string{"daily": "go_daily_archive_files", "index": "go_archive_index_files", "export": "go_archive_jobs"} {
		if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='skipped',error=?,updated_at=? WHERE status='pending' AND item_id!=''
			AND NOT `+archiveUploadAllowed(kind, table), archiveWithdrawnMessage, s.clock().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) nextArchiveCandidate(ctx context.Context, now time.Time) (archiveCandidate, bool, error) {
	var c archiveCandidate
	spacing := ""
	if s.ArchivePacing.ItemSpacing > 0 {
		spacing = copyStamp(now.Add(-s.ArchivePacing.ItemSpacing))
	}
	stamp := copyStamp(now)
	var start, end string
	// Daily rows of one item are ordered so the derive-carrying file (the
	// notes) goes last; only the latest revision of a name is uploaded, and
	// nothing whose uploading was turned off (see archiveUploadAllowed).
	err := s.DB.QueryRowContext(ctx, `SELECT kind,id,source_id,item_id,filename,title,description,station_id,day,part,file_kind,revision,derive,
		start_time,end_time FROM (
		SELECT 'export' AS kind,j.id,j.export_id AS source_id,j.item_id,j.filename,j.title,j.description,COALESCE(e.station_id,0) AS station_id,
			'' AS day,'' AS part,'clip' AS file_kind,1 AS revision,1 AS derive,e.start_time,e.end_time,j.created_at,0 AS seq
			FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE j.status='pending' AND j.next_attempt_at<=? AND `+archiveUploadAllowed("export", "j")+`
		UNION ALL
		SELECT 'segment',j.id,CAST(j.segment_id AS TEXT),j.item_id,j.filename,j.title,j.description,s.station_id,'','','clip',1,1,
			s.start_time,COALESCE(s.end_time,''),j.created_at,0 FROM go_archive_segment_jobs j
			JOIN segments s ON s.id=j.segment_id JOIN go_finalized_segments f ON f.segment_id=s.id WHERE j.status='pending' AND j.next_attempt_at<=?
		UNION ALL
		SELECT 'daily',f.id,f.id,f.item_id,f.filename,f.title,f.description,f.station_id,f.day,f.part,f.kind,f.revision,f.derive,
			'','',f.created_at,f.derive FROM go_daily_archive_files f WHERE f.status='pending' AND f.next_attempt_at<=? AND `+archiveUploadAllowed("daily", "f")+`
			AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day
				AND n.filename=f.filename AND n.revision>f.revision)
		UNION ALL
		SELECT 'index',x.id,x.id,x.item_id,x.filename,x.title,x.description,0,'','','index',x.revision,0,'','',x.created_at,0
			FROM go_archive_index_files x WHERE x.status='pending' AND x.item_id!='' AND x.next_attempt_at<=? AND `+archiveUploadAllowed("index", "x")+`
			AND NOT EXISTS (SELECT 1 FROM go_archive_index_files n WHERE n.station_id=x.station_id AND n.filename=x.filename AND n.revision>x.revision)
		) q WHERE (?='' OR q.item_id NOT IN (SELECT item_id FROM go_archive_puts WHERE sent_at>?))
		AND (q.kind='index' OR `+stationActive("q.station_id")+`)
		ORDER BY seq,created_at,id LIMIT 1`, stamp, stamp, stamp, stamp, spacing, spacing).
		Scan(&c.kind, &c.id, &c.sourceID, &c.item, &c.name, &c.title, &c.description, &c.station, &c.day, &c.part, &c.fileKind,
			&c.revision, &c.derive, &start, &end)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	c.start, _ = parseStoredTime(start)
	c.end, _ = parseStoredTime(end)
	return c, true, nil
}

// archiveWriteWait reports when the next IA-S3 write (a PUT or a DELETE)
// may be sent and why it has to wait: the slowdown and over-limit backoffs,
// the daily file cap, the minimum interval between writes and, for a named
// item, the item spacing. A zero time means now. Uploads pass "" and apply
// the item spacing in their candidate query instead.
func (s *Server) archiveWriteWait(ctx context.Context, item string, now time.Time) (time.Time, string, error) {
	mem := &s.archiveState
	mem.mu.Lock()
	slowUntil, limitUntil := mem.slowUntil, mem.limitUntil
	mem.mu.Unlock()
	if now.Before(slowUntil) {
		return slowUntil, "slowdown_backoff", nil
	}
	if now.Before(limitUntil) {
		return limitUntil, "over_limit", nil
	}
	if limit := s.ArchivePacing.DailyFileCap; limit > 0 {
		var today int
		midnight := utcMidnight(now)
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_puts WHERE sent_at>=?`, copyStamp(midnight)).Scan(&today); err != nil {
			return time.Time{}, "", err
		}
		if today >= limit {
			return midnight.Add(24 * time.Hour), "daily_cap", nil
		}
	}
	if gap := s.ArchivePacing.MinInterval; gap > 0 {
		var last sql.NullString
		if err := s.DB.QueryRowContext(ctx, `SELECT max(sent_at) FROM go_archive_puts`).Scan(&last); err != nil {
			return time.Time{}, "", err
		}
		if last.Valid {
			if at, err := time.Parse(copyStampLayout, last.String); err == nil && now.Before(at.Add(gap)) {
				return at.Add(gap), "min_interval", nil
			}
		}
	}
	if gap := s.ArchivePacing.ItemSpacing; gap > 0 && item != "" {
		var last sql.NullString
		if err := s.DB.QueryRowContext(ctx, `SELECT max(sent_at) FROM go_archive_puts WHERE item_id=?`, item).Scan(&last); err != nil {
			return time.Time{}, "", err
		}
		if last.Valid {
			if at, err := time.Parse(copyStampLayout, last.String); err == nil && now.Before(at.Add(gap)) {
				return at.Add(gap), "item_spacing", nil
			}
		}
	}
	return time.Time{}, "", nil
}

// noteCheckLimit records a check_limit answer. While Archive.org reports
// the account over its limit, or the check failed (fail closed), it returns
// blocked with the time of the next check (30 s doubling up to 15 minutes)
// and how long the account has been over.
func (s *Server) noteCheckLimit(now time.Time, over bool, limitErr error) (until time.Time, waited time.Duration, blocked bool) {
	mem := &s.archiveState
	mem.mu.Lock()
	defer mem.mu.Unlock()
	mem.lastLimitAt, mem.lastLimitOver, mem.lastLimitFailed = now, over, limitErr != nil
	if !over && limitErr == nil {
		mem.limitSince = time.Time{}
		return time.Time{}, 0, false
	}
	if mem.limitSince.IsZero() {
		mem.limitSince = now
	}
	waited = now.Sub(mem.limitSince)
	n := int(waited/uploadBackoffMin) + 1
	mem.limitUntil = now.Add(min(uploadBackoff(n, 0), 15*time.Minute))
	return mem.limitUntil, waited, true
}

// recordArchiveWrite counts an IA-S3 write (PUT or DELETE) for the pacing
// and forgets the cached item metadata.
func (s *Server) recordArchiveWrite(ctx context.Context, item, name string, now time.Time, size int64) error {
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_archive_puts(item_id,filename,sent_at,size_bytes) VALUES(?,?,?,?)`, item, name, copyStamp(now),
		size); err != nil {
		return err
	}
	s.archiveState.mu.Lock()
	delete(s.archiveState.items, item)
	s.archiveState.mu.Unlock()
	return nil
}

// idleReason explains why no pending file can be uploaded now.
func (s *Server) idleReason(ctx context.Context, now time.Time) {
	var waiting int
	var next sql.NullString
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*),min(next_attempt_at) FROM (
		SELECT next_attempt_at FROM go_archive_jobs WHERE status='pending' UNION ALL
		SELECT next_attempt_at FROM go_archive_segment_jobs WHERE status='pending' UNION ALL
		SELECT next_attempt_at FROM go_daily_archive_files WHERE status='pending' UNION ALL
		SELECT next_attempt_at FROM go_archive_index_files WHERE status='pending' AND item_id!='')`).Scan(&waiting, &next)
	switch {
	case waiting == 0:
		s.setQueueState(time.Time{}, "idle")
	case next.Valid && next.String > copyStamp(now):
		at, _ := time.Parse(copyStampLayout, next.String)
		s.setQueueState(at, "rate_limited")
	default:
		s.setQueueState(now.Add(s.ArchivePacing.ItemSpacing), "item_spacing")
	}
}

func (s *Server) uploadNextArchiveFile(ctx context.Context) (bool, error) {
	now := s.clock()
	if paused, _ := s.archivePaused(ctx); paused {
		s.setQueueState(time.Time{}, "paused_auth")
		return false, nil
	}
	// usage-caps: uploads wait while the outgoing data cap is reached.
	if s.Usage.OutboundBlocked(0) {
		s.setQueueState(s.Usage.HoldUntil(""), "cap_reached")
		return false, nil
	}
	// The pacing shared with remote deletes (deleteDayRemote).
	if until, reason, err := s.archiveWriteWait(ctx, "", now); err != nil {
		return false, err
	} else if !until.IsZero() {
		s.setQueueState(until, reason)
		return false, nil
	}
	c, ok, err := s.nextArchiveCandidate(ctx, now)
	if err != nil {
		return false, err
	}
	if !ok {
		s.idleReason(ctx, now)
		return false, nil
	}
	table := map[string]string{"export": "go_archive_jobs", "segment": "go_archive_segment_jobs", "daily": "go_daily_archive_files",
		"index": "go_archive_index_files"}[c.kind]
	src, message, err := s.resolveUploadSource(ctx, c.kind, c.sourceID)
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		// Only this file waits: nothing was sent, so the queue goes on with
		// the verification and, in the next pass, with the other files.
		log.Printf("Archive.org job %s: %v", c.id, err)
		failed := s.clock()
		var attempts int
		_ = s.DB.QueryRowContext(ctx, `SELECT attempts FROM `+table+` WHERE id=?`, c.id).Scan(&attempts)
		_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET attempts=attempts+1,next_attempt_at=?,error=?,updated_at=? WHERE id=? AND status='pending'`,
			copyStamp(failed.Add(uploadBackoff(attempts+1, 0))), sourceUnavailableMessage, failed.Format(time.RFC3339Nano), c.id)
		return false, err
	}
	defer src.release()
	if message != "" {
		return true, s.archiveJobStatus(ctx, table, c.id, "failed", message)
	}
	// check_limit before every PUT; a failed check counts as over the
	// limit (fail closed). Nothing is sent while it is over: after an hour
	// over the limit the file is deferred (pending with a later attempt),
	// still without sending it, and the queue keeps checking.
	over, limitErr := s.Archive.CheckLimit(ctx, c.item)
	if until, waited, blocked := s.noteCheckLimit(now, over, limitErr); blocked {
		s.setQueueState(until, "over_limit")
		if waited < checkLimitCap {
			return false, nil
		}
		_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET next_attempt_at=?,error=?,updated_at=? WHERE id=? AND status='pending'`,
			copyStamp(now.Add(uploadBackoffMax)), archiveDeferredMessage, now.Format(time.RFC3339Nano), c.id)
		return true, err
	}
	source := ""
	if c.station > 0 {
		source = s.stationSourceHash(ctx, c.station)
	}
	plan, handled, err := s.checkArchiveDuplicates(ctx, c, table, src.MD5, src.Size, source, now)
	if err != nil || handled {
		return handled, err
	}
	metadata, metaHash, err := s.uploadMetadata(ctx, c, source, src.MD5, plan)
	if err != nil {
		return false, err
	}
	// The checks above take time: uploading may have been turned off since,
	// or the station's files may be on the move (a rename or a deletion).
	result, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='uploading',md5=?,size_bytes=?,error='',updated_at=? WHERE id=? AND status='pending'
		AND `+archiveUploadAllowed(c.kind, table)+` AND `+stationActive("?"),
		src.MD5, src.Size, now.Format(time.RFC3339Nano), c.id, c.station)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	if !src.unchanged() {
		// The station was renamed during the checks. Nothing was sent: the
		// next pass reads the file's new place.
		log.Printf("Archive.org job %s: the file moved or changed while its upload was prepared; it is prepared again", c.id)
		_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='pending',updated_at=? WHERE id=? AND status='uploading'`,
			s.clock().Format(time.RFC3339Nano), c.id)
		return false, err
	}
	if c.kind == "daily" && metaHash != "" {
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET metadata_sha256=? WHERE id=?`, metaHash, c.id); err != nil {
			return false, err
		}
	}
	if err := s.recordArchiveWrite(ctx, c.item, c.name, now, src.Size); err != nil {
		return false, err
	}
	uploadCtx, cancel := context.WithTimeout(ctx, uploadDeadline(src.Size, s.ArchivePacing.MinRateKbps))
	defer cancel()
	opts := internetarchive.UploadOptions{KeepOldVersion: plan.keepOld, SkipDerive: !c.derive, SizeHint: plan.sizeHint, NoMeta: plan.itemExists}
	// The queue sends one file at a time; the slot only shows the upload
	// in the capacity panel (Archive.org's pool always has size 1).
	release, _ := s.Limits.UploadPool(limits.ArchiveOrg).TryAcquire()
	current := &currentUpload{name: c.name, item: c.item, station: c.station, size: src.Size, since: s.clock()}
	opts.Progress = func(sent int64) { current.sent.Store(sent) }
	s.archiveState.mu.Lock()
	s.archiveState.current = current
	s.archiveState.mu.Unlock()
	err = s.Archive.UploadWith(uploadCtx, c.item, c.name, src.Path, metadata, opts)
	s.archiveState.mu.Lock()
	s.archiveState.current = nil
	s.archiveState.mu.Unlock()
	release()
	after, statErr := os.Stat(src.Path)
	done := context.Background()
	stampNow := s.clock()
	var retry *internetarchive.RetryError
	var rejected *internetarchive.RejectedError
	switch {
	case errors.As(err, &retry):
		var attempts int
		_ = s.DB.QueryRowContext(done, `SELECT attempts FROM `+table+` WHERE id=?`, c.id).Scan(&attempts)
		wait := uploadBackoff(attempts+1, retry.After)
		s.archiveState.mu.Lock()
		s.archiveState.slowUntil = stampNow.Add(wait)
		s.archiveState.mu.Unlock()
		s.setQueueState(stampNow.Add(wait), "slowdown_backoff")
		_, err = s.DB.ExecContext(done, `UPDATE `+table+` SET status='pending',attempts=attempts+1,next_attempt_at=?,error=?,updated_at=? WHERE id=?`,
			copyStamp(stampNow.Add(wait)), "Archive.org asked to slow down; the upload waits and is tried again", stampNow.Format(time.RFC3339Nano), c.id)
		return true, err
	case errors.Is(err, internetarchive.ErrSpam):
		log.Printf("Archive.org job %s: %v", c.id, err)
		return true, s.archiveJobStatus(done, table, c.id, "failed", "Archive.org rejected the upload as spam; contact info@archive.org. It is not retried automatically")
	case errors.Is(err, internetarchive.ErrForbidden):
		// One item refused (for example another account's): fail only this
		// file, so the rest of the queue goes on.
		log.Printf("Archive.org job %s: %v", c.id, err)
		return true, s.archiveJobStatus(done, table, c.id, "failed", archiveForbiddenMessage)
	case errors.Is(err, internetarchive.ErrAuth):
		if _, err := s.DB.ExecContext(done, `UPDATE `+table+` SET status='pending',error=?,updated_at=? WHERE id=?`,
			"Archive.org rejected the keys; the queue is paused until the keys change or an administrator resumes it", stampNow.Format(time.RFC3339Nano), c.id); err != nil {
			return true, err
		}
		return true, s.pauseArchiveQueue(done, "auth")
	case errors.As(err, &rejected):
		log.Printf("Archive.org job %s: %v", c.id, err)
		return true, s.archiveJobStatus(done, table, c.id, "failed", fmt.Sprintf("Archive.org rejected the upload (HTTP %d)", rejected.Status))
	case err != nil || statErr != nil || !os.SameFile(src.Before, after) || after.Size() != src.Size || !src.Before.ModTime().Equal(after.ModTime()):
		if err != nil {
			log.Printf("Archive.org job %s upload: %v", c.id, err)
		}
		_, err := s.DB.ExecContext(done, `UPDATE `+table+` SET status='uncertain',staged_at=?,error=?,updated_at=? WHERE id=?`, copyStamp(stampNow),
			"The upload state is uncertain; waiting for verification", stampNow.Format(time.RFC3339Nano), c.id)
		return true, err
	}
	_, err = s.DB.ExecContext(done, `UPDATE `+table+` SET status='staged',staged_at=?,attempts=0,next_check_at='',error=?,updated_at=? WHERE id=?`,
		copyStamp(stampNow), "Processing and verification are in progress", stampNow.Format(time.RFC3339Nano), c.id)
	return true, err
}

// uploadPlan is what the duplicate checks decided for an upload.
type uploadPlan struct {
	itemExists bool
	keepOld    bool
	sizeHint   int64
	overlaps   []string
}

// cachedItemMetadata reads an item, cached for 10 minutes.
func (s *Server) cachedItemMetadata(ctx context.Context, item string, now time.Time) (internetarchive.Item, error) {
	mem := &s.archiveState
	mem.mu.Lock()
	if cached, ok := mem.items[item]; ok && now.Sub(cached.at) < itemCacheTTL {
		mem.mu.Unlock()
		return cached.item, nil
	}
	mem.mu.Unlock()
	remote, err := s.Archive.ItemMetadata(ctx, item)
	if err != nil {
		return remote, err
	}
	mem.mu.Lock()
	if mem.items == nil {
		mem.items = map[string]cachedItem{}
	}
	mem.items[item] = cachedItem{at: now, item: remote}
	mem.mu.Unlock()
	return remote, nil
}

// cachedSearch finds items of a source, cached for 6 hours. A failure
// returns nil (unknown) and is logged once.
func (s *Server) cachedSearchSource(ctx context.Context, source string, now time.Time) []internetarchive.SearchHit {
	if source == "" {
		return nil
	}
	mem := &s.archiveState
	mem.mu.Lock()
	if cached, ok := mem.searches[source]; ok && now.Sub(cached.at) < searchCacheTTL {
		mem.mu.Unlock()
		return cached.hits
	}
	mem.mu.Unlock()
	hits, err := s.Archive.SearchSource(ctx, source)
	mem.mu.Lock()
	defer mem.mu.Unlock()
	if err != nil {
		if !mem.searchLogged {
			mem.searchLogged = true
			log.Printf("Archive.org search by oasa-source failed (%v); only the identifier and local checks avoid duplicates", err)
		}
		hits = nil
	}
	if mem.searches == nil {
		mem.searches = map[string]cachedSearch{}
	}
	mem.searches[source] = cachedSearch{at: now, hits: hits, err: err != nil}
	return hits
}

// stationSourceHash is the hex SHA-256 of the station's stream URL without
// credentials, query and fragment: the oasa-source field of its items.
func (s *Server) stationSourceHash(ctx context.Context, station int64) string {
	var stream string
	if err := s.DB.QueryRowContext(ctx, `SELECT stream_url FROM stations WHERE id=?`, station).Scan(&stream); err != nil {
		return ""
	}
	return sourceHash(stream)
}

func sourceHash(stream string) string {
	u, err := url.Parse(strings.TrimSpace(stream))
	if err != nil || u.Host == "" {
		return ""
	}
	u.User, u.RawQuery, u.Fragment, u.ForceQuery = nil, "", "", false
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	sum := sha256.Sum256([]byte(u.String()))
	return hex.EncodeToString(sum[:])
}

// indexFileSent is the SQL predicate for an index file that was sent to
// Archive.org. A superseded one counts only if it was: files that were
// refused or never sent are superseded by the next revision too.
const indexFileSent = `(status IN ('staged','uncertain','verified','removed') OR status='superseded' AND staged_at!='')`

// itemIsOurs reports whether this database already wrote to the item.
func (s *Server) itemIsOurs(ctx context.Context, item string) bool {
	var n int
	_ = s.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_daily_archive_files WHERE item_id=? AND status IN ('staged','uncertain','verified','removed','superseded'))
		+ (SELECT count(*) FROM go_archive_jobs WHERE item_id=? AND status IN ('staged','uncertain','verified'))
		+ (SELECT count(*) FROM go_archive_segment_jobs WHERE item_id=? AND status IN ('staged','uncertain','verified'))
		+ (SELECT count(*) FROM go_archive_index_files WHERE item_id=? AND `+indexFileSent+`)`,
		item, item, item, item).Scan(&n)
	return n > 0
}

// checkArchiveDuplicates runs the identifier check and, for the first PUT
// of an item, the search layer. handled means the row was settled without
// an upload (adopted, conflict, skipped or deferred).
func (s *Server) checkArchiveDuplicates(ctx context.Context, c archiveCandidate, table, md5 string, size int64, source string,
	now time.Time) (uploadPlan, bool, error) {
	plan := uploadPlan{sizeHint: size}
	remote, err := s.cachedItemMetadata(ctx, c.item, now)
	if err != nil {
		// The identifier check must pass before any PUT: try later.
		var retry *internetarchive.RetryError
		after := time.Duration(0)
		if errors.As(err, &retry) {
			after = retry.After
		}
		var attempts int
		_ = s.DB.QueryRowContext(ctx, `SELECT attempts FROM `+table+` WHERE id=?`, c.id).Scan(&attempts)
		wait := uploadBackoff(attempts+1, after)
		_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET attempts=attempts+1,next_attempt_at=?,error=?,updated_at=? WHERE id=?`,
			copyStamp(now.Add(wait)), "Archive.org could not be checked for this item; trying again later", now.Format(time.RFC3339Nano), c.id)
		return plan, true, err
	}
	stamp := now.Format(time.RFC3339Nano)
	if remote.Exists && !remote.Pending {
		plan.itemExists = true
		ours := s.itemIsOurs(ctx, c.item) || source != "" && remote.Metadata.Extra["oasa-source"] == source
		if !ours {
			_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='conflict',error=?,updated_at=? WHERE id=?`,
				"The Archive.org item exists and was not created by OASA for this station; nothing was added to it", stamp, c.id)
			return plan, true, err
		}
		for _, f := range remote.Files {
			if f.Name != c.name {
				continue
			}
			if f.MD5 == md5 && f.Size == size {
				_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='verified',md5=?,size_bytes=?,error=?,updated_at=? WHERE id=?`,
					md5, size, "Already on Archive.org with the same content; not uploaded again", stamp, c.id)
				return plan, true, err
			}
			if c.kind == "daily" && c.revision > 1 {
				var earlier int
				_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE station_id=? AND day=? AND filename=?
					AND revision<? AND md5=?`, c.station, c.day, c.name, c.revision, f.MD5).Scan(&earlier)
				if earlier > 0 {
					plan.keepOld = true
					break
				}
			}
			if c.kind == "index" {
				// An index item holds only OASA's own index files: a file
				// that OASA wrote there before is replaced (Archive.org
				// keeps the old version), also when its content comes from
				// a revision made after the backup this server was restored
				// from. Anything else is never overwritten.
				var earlier int
				_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_index_files WHERE item_id=? AND filename=? AND revision<?
					AND (md5=? OR `+indexFileSent+`)`, c.item, c.name, c.revision, f.MD5).Scan(&earlier)
				if earlier > 0 {
					plan.keepOld = true
					break
				}
			}
			_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='conflict',md5=?,size_bytes=?,error=?,updated_at=? WHERE id=?`, md5, size,
				"Archive.org already has a different file with this name; it is never overwritten. Upload it as a revision or skip it", stamp, c.id)
			return plan, true, err
		}
		if c.kind == "daily" && c.revision > 1 || c.kind == "index" && c.revision > 1 {
			plan.keepOld = true
		}
		return plan, false, nil
	}
	if remote.Pending {
		// The item is being created; it is ours or will be judged later.
		plan.itemExists = true
		return plan, false, nil
	}
	// First PUT of the item: the size hint covers every file still queued
	// for it, and other items of the same source may already hold it.
	if c.kind == "daily" {
		_ = s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(size_bytes),0) FROM go_daily_archive_files WHERE item_id=? AND status='pending'`,
			c.item).Scan(&plan.sizeHint)
		if plan.sizeHint < size {
			plan.sizeHint = size
		}
	}
	if c.kind == "index" {
		return plan, false, nil
	}
	hits := s.cachedSearchSource(ctx, source, now)
	if len(hits) == 0 || c.start.IsZero() && c.kind != "daily" {
		return plan, false, nil
	}
	start, end, coverage := c.start, c.end, 0.0
	whole := c.kind == "daily" && c.fileKind == "audio" && c.part == "day"
	if c.kind == "daily" {
		parts, err := loadParts(ctx, s.DB, c.station, c.day)
		if err != nil {
			return plan, false, err
		}
		found := false
		for _, p := range parts {
			if p.Name == c.part {
				start, end, found = p.Window.start, p.Window.end, true
				coverage = 100 * p.Layout.recorded().Seconds() / end.Sub(start).Seconds()
			}
		}
		if !found || !(whole || strings.HasPrefix(c.part, "h")) || c.fileKind != "audio" {
			return plan, false, nil
		}
	}
	var covering *internetarchive.SearchHit
	var overlapping []timeRange
	for i, hit := range hits {
		if hit.Identifier == c.item || hit.Start.IsZero() || hit.End.IsZero() {
			if hit.Identifier != c.item && hit.AudioMD5 != "" && hit.AudioMD5 == md5 {
				covering = &hits[i]
			}
			continue
		}
		if hit.AudioMD5 != "" && hit.AudioMD5 == md5 || !hit.Start.After(start) && !hit.End.Before(end) && (!whole || hit.Coverage+0.05 >= coverage) {
			covering = &hits[i]
			break
		}
		if hit.Start.Before(end) && hit.End.After(start) {
			overlapping = append(overlapping, timeRange{maxTime(hit.Start, start), minTime(hit.End, end)})
			plan.overlaps = append(plan.overlaps, hit.Identifier)
		}
	}
	skipAll := func(identifier, message string, md5Match bool) (uploadPlan, bool, error) {
		if c.kind != "daily" {
			_, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='skipped_duplicate',duplicate_of=?,md5=?,size_bytes=?,error=?,updated_at=? WHERE id=?`,
				identifier, md5, size, message, stamp, c.id)
			return plan, true, err
		}
		query := `UPDATE go_daily_archive_files SET status='skipped_duplicate',duplicate_of=?,duplicate_md5=?,error=?,updated_at=? WHERE id=?`
		args := []any{identifier, md5Match, message, stamp, c.id}
		if whole {
			// The whole day is there: its notes are not uploaded either.
			query = `UPDATE go_daily_archive_files SET status='skipped_duplicate',duplicate_of=?,duplicate_md5=(id=? AND ?),error=?,updated_at=?
				WHERE station_id=? AND day=? AND status='pending'`
			args = []any{identifier, c.id, md5Match, message, stamp, c.station, c.day}
		}
		_, err := s.DB.ExecContext(ctx, query, args...)
		return plan, true, err
	}
	if covering != nil {
		message := "Already on Archive.org: " + covering.Identifier
		if !whole && !covering.Start.IsZero() && !c.start.IsZero() {
			message += " at " + clock(start.Sub(covering.Start))
		}
		return skipAll(covering.Identifier, message, covering.AudioMD5 != "" && covering.AudioMD5 == md5)
	}
	if whole && len(overlapping) > 0 {
		var skipPartial bool
		_ = s.DB.QueryRowContext(ctx, `SELECT skip_partial FROM go_daily_archive_rules WHERE station_id=?`, c.station).Scan(&skipPartial)
		uncovered := end.Sub(start) - unionLength(overlapping)
		if skipPartial && uncovered < end.Sub(start)/10 {
			return skipAll(plan.overlaps[0], "Mostly on Archive.org already: "+strings.Join(plan.overlaps, ", "), false)
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET overlaps=? WHERE station_id=? AND day=?`,
			strings.Join(plan.overlaps, " "), c.station, c.day); err != nil {
			return plan, false, err
		}
	}
	return plan, false, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// unionLength is the total length covered by the ranges.
func unionLength(ranges []timeRange) time.Duration {
	var total time.Duration
	var covered []timeRange
	for _, r := range ranges {
		covered = append(covered, r)
	}
	for i := 1; i < len(covered); i++ {
		for j := i; j > 0 && covered[j].start.Before(covered[j-1].start); j-- {
			covered[j], covered[j-1] = covered[j-1], covered[j]
		}
	}
	var cursor time.Time
	for _, r := range covered {
		if r.start.Before(cursor) {
			r.start = cursor
		}
		if r.end.After(r.start) {
			total += r.end.Sub(r.start)
			cursor = r.end
		}
	}
	return total
}

// uploadMetadata is the item metadata sent with a PUT. Daily files carry
// the desired day metadata (rebuilt from stored layouts when possible) and
// its hash.
func (s *Server) uploadMetadata(ctx context.Context, c archiveCandidate, source, md5 string, plan uploadPlan) (internetarchive.Metadata, string, error) {
	metadata := internetarchive.Metadata{Title: c.title, Description: c.description}
	hash := ""
	// What OASA knows about the item replaces a field of the settings.
	extra := make(map[string]string, len(s.ArchiveExtra))
	maps.Copy(extra, s.ArchiveExtra)
	if c.kind == "index" {
		metadata.Subjects = []string{"radio", "archive index"}
	}
	if c.kind == "daily" {
		var name string
		if err := s.DB.QueryRowContext(ctx, `SELECT name FROM stations WHERE id=?`, c.station).Scan(&name); err != nil {
			return metadata, "", err
		}
		metadata = s.dailyUploadMetadata(c.title, c.description, c.day, name)
		if desired, sum, err := s.desiredDayMetadata(ctx, c.station, c.day); err == nil {
			metadata, hash = desired, sum
		}
		if start, err := time.Parse(dayLayout, c.day); err == nil {
			c.start, c.end = start, start.AddDate(0, 0, 1)
		}
		var recorded float64
		var period string
		_ = s.DB.QueryRowContext(ctx, `SELECT d.recorded_seconds,COALESCE(r.period,'day') FROM go_daily_archive_days d
			LEFT JOIN go_daily_archive_rules r ON r.station_id=d.station_id WHERE d.station_id=? AND d.day=?`, c.station, c.day).Scan(&recorded, &period)
		if period != "hour" && c.fileKind == "audio" && c.part == "day" {
			extra["oasa-coverage"] = fmt.Sprintf("%.1f", 100*recorded/86400)
			extra["oasa-audio-md5"] = md5
		}
	} else if md5 != "" {
		extra["oasa-audio-md5"] = md5
	}
	if c.station > 0 {
		location, err := loadStationLocation(ctx, s.DB, c.station)
		if err != nil {
			return metadata, "", err
		}
		for k, v := range location.archiveMetadata() {
			extra[k] = v
		}
		var slug string
		_ = s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, c.station).Scan(&slug)
		if source != "" {
			extra["oasa-source"] = source
		}
		if slug != "" {
			extra["oasa-station"] = slug
		}
		if !c.start.IsZero() && !c.end.IsZero() {
			extra["oasa-start"], extra["oasa-end"] = c.start.UTC().Format(time.RFC3339), c.end.UTC().Format(time.RFC3339)
		}
	}
	if len(plan.overlaps) > 0 {
		extra["oasa-overlaps"] = strings.Join(plan.overlaps, " ")
	}
	if len(extra) > 0 {
		metadata.Extra = extra
	}
	return metadata, hash, nil
}

// verifyArchiveUpload checks one staged or uncertain file, with a growing
// interval per file, and gives up after ArchiveVerifyDeadline.
func (s *Server) verifyArchiveUpload(ctx context.Context, table string) error {
	var id, item, name, checksum, staged string
	var size int64
	var checks int
	now := s.clock()
	cutoff := now.Add(-30 * time.Second).Format(time.RFC3339Nano)
	newest := ""
	if table == "go_daily_archive_files" {
		newest = ` AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=t.station_id AND n.day=t.day
			AND n.filename=t.filename AND n.revision>t.revision)`
	}
	if table == "go_archive_index_files" {
		newest = ` AND NOT EXISTS (SELECT 1 FROM go_archive_index_files n WHERE n.station_id=t.station_id
			AND n.filename=t.filename AND n.revision>t.revision)`
	}
	err := s.DB.QueryRowContext(ctx, `SELECT id,item_id,filename,md5,size_bytes,staged_at,attempts FROM `+table+` t
		WHERE status IN ('staged','uncertain') AND md5!='' AND updated_at<=? AND next_check_at<=?`+newest+`
		ORDER BY updated_at,id LIMIT 1`, cutoff, copyStamp(now)).Scan(&id, &item, &name, &checksum, &size, &staged, &checks)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	verified, err := s.Archive.Verify(ctx, item, name, checksum, size)
	if verified && err == nil {
		return s.archiveJobStatus(ctx, table, id, "verified", "")
	}
	if at, parseErr := time.Parse(copyStampLayout, staged); parseErr == nil && now.Sub(at) > orDefault(s.ArchiveVerifyDeadline, 24*time.Hour) {
		return s.archiveJobStatus(ctx, table, id, "failed", "Not verified on Archive.org in time; check the item and retry")
	}
	wait := verifyBackoff(checks + 1)
	message := ""
	var retry *internetarchive.RetryError
	if errors.As(err, &retry) && retry.After > wait {
		wait = retry.After
	}
	if err != nil {
		log.Printf("Archive.org job %s verification: %v", id, err)
		message = "Archive.org verification failed; retrying"
	}
	_, err = s.DB.ExecContext(ctx, "UPDATE "+table+" SET attempts=attempts+1,next_check_at=?,error=CASE WHEN ?='' THEN error ELSE ? END,updated_at=? WHERE id=?",
		copyStamp(now.Add(wait)), message, message, now.Format(time.RFC3339Nano), id)
	return err
}

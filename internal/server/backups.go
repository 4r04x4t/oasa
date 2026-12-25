package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
)

// BackupConfig makes encrypted database backups to a private destination.
type BackupConfig struct {
	Store       destination.Store
	Destination string
	Interval    time.Duration
	// Keep is how many backups stay at the destination (at least 2).
	Keep int
	// Key is the passphrase the backups are encrypted with.
	Key        string
	OnShutdown bool
	// Err is a configuration or resolve error shown in the status.
	Err error
}

// backupMemory is the in-process backup state.
type backupMemory struct {
	mu      sync.Mutex
	run     sync.Mutex
	started time.Time
	state   string
	alerted bool
	wake    chan struct{}
}

var errBackupsOff = errors.New("Backups are not configured")

// errBackupStage is an operator-safe backup error.
type errBackupStage struct {
	message string
	err     error
}

func (e *errBackupStage) Error() string { return e.message + ": " + e.err.Error() }
func (e *errBackupStage) Unwrap() error { return e.err }

func stage(message string, err error) error {
	if err == nil {
		return nil
	}
	return &errBackupStage{message: message, err: err}
}

// backupMessage is the text stored and shown for a failed backup, without
// keys, hosts or credentials.
func backupMessage(err error) string {
	var de *destination.Error
	if errors.As(err, &de) {
		return de.Message
	}
	var se *errBackupStage
	if errors.As(err, &se) {
		return se.message
	}
	return "The backup failed; details are in the server log"
}

func (s *Server) backupWake() chan struct{} {
	s.backupMem.mu.Lock()
	defer s.backupMem.mu.Unlock()
	if s.backupMem.wake == nil {
		s.backupMem.wake = make(chan struct{}, 1)
	}
	return s.backupMem.wake
}

// RunBackups makes scheduled and requested backups. A running row left by
// a crash is marked failed first.
func (s *Server) RunBackups(ctx context.Context, notifier LivenessNotifier) error {
	if s.Backups == nil {
		<-ctx.Done()
		return nil
	}
	now := s.clock()
	if err := s.execRetry(ctx, `UPDATE go_backups SET status='failed',error='interrupted',updated_at=? WHERE status='running'`,
		now.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if s.Storage != "" {
		dir := filepath.Join(s.Storage, ".backup")
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("backups: cleaning the snapshot folder: %v", err)
		}
	}
	s.backupMem.mu.Lock()
	s.backupMem.started = now
	s.backupMem.mu.Unlock()
	tick := s.backupTick
	if tick <= 0 {
		tick = time.Minute
	}
	wake := s.backupWake()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		if due, by, err := s.backupDue(ctx); err != nil {
			if ctx.Err() == nil {
				log.Printf("backups: %v", err)
			}
		} else if due {
			if _, err := s.BackupNow(ctx, by); err != nil && ctx.Err() == nil && !errors.Is(err, errBackupBusy) {
				log.Printf("backup failed: %v", err)
			}
		}
		s.notifyBackups(ctx, notifier)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-wake:
		}
	}
}

// backupDue reports whether a backup was requested or the last one is
// older than the interval.
func (s *Server) backupDue(ctx context.Context) (bool, string, error) {
	var by string
	err := s.DB.QueryRowContext(ctx, `SELECT requested_by FROM go_backups WHERE status='requested' ORDER BY id LIMIT 1`).Scan(&by)
	if err == nil {
		return true, by, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", err
	}
	last, err := s.lastBackupAttempt(ctx)
	if err != nil {
		return false, "", err
	}
	return last.IsZero() || s.clock().Sub(last) >= s.Backups.Interval, "schedule", nil
}

// lastBackupAttempt is when the last scheduled attempt finished, so a
// failing destination is retried at the interval, not every minute.
func (s *Server) lastBackupAttempt(ctx context.Context) (time.Time, error) {
	var text string
	err := s.DB.QueryRowContext(ctx, `SELECT created_at FROM go_backups WHERE status IN ('verified','skipped','failed','pruned')
		ORDER BY id DESC LIMIT 1`).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, _ := parseStoredTime(text)
	return t, nil
}

func (s *Server) lastBackupSuccess(ctx context.Context) (time.Time, error) {
	var text string
	err := s.DB.QueryRowContext(ctx, `SELECT updated_at FROM go_backups WHERE status IN ('verified','skipped')
		ORDER BY id DESC LIMIT 1`).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, _ := parseStoredTime(text)
	return t, nil
}

var errBackupBusy = errors.New("A backup is already running")

// BackupNow makes a backup: snapshot, skip when unchanged, seal, upload,
// verify, store the configuration export next to it and prune old
// backups. It returns the go_backups row ID.
func (s *Server) BackupNow(ctx context.Context, requestedBy string) (int64, error) {
	c := s.Backups
	if c == nil {
		return 0, errBackupsOff
	}
	if !s.backupMem.run.TryLock() {
		return 0, errBackupBusy
	}
	defer s.backupMem.run.Unlock()
	now := s.clock()
	stampText := now.UTC().Format(time.RFC3339Nano)
	// backupMem.run is held: a backup still marked as running has ended without
	// storing how.
	if err := s.execRetry(ctx, `UPDATE go_backups SET status='failed',error='interrupted',updated_at=? WHERE status='running'`, stampText); err != nil {
		return 0, err
	}
	key := backup.Key(now)
	for i := 0; i < 5; i++ {
		var used int
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_backups WHERE object_key=?`, key).Scan(&used); err != nil {
			return 0, err
		}
		if used == 0 {
			break
		}
		key = backup.Key(now.Add(time.Duration(i+1) * time.Second))
	}
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM go_backups WHERE status='requested' ORDER BY id LIMIT 1`).Scan(&id)
	switch {
	case err == nil:
		_, err = s.DB.ExecContext(ctx, `UPDATE go_backups SET status='running',destination=?,object_key=?,updated_at=? WHERE id=?`,
			c.Destination, key, stampText, id)
	case errors.Is(err, sql.ErrNoRows):
		var result sql.Result
		result, err = s.DB.ExecContext(ctx, `INSERT INTO go_backups(destination,object_key,status,requested_by,created_at,updated_at)
			VALUES(?,?,'running',?,?,?)`, c.Destination, key, requestedBy, stampText, stampText)
		if err == nil {
			id, err = result.LastInsertId()
		}
	}
	if err != nil {
		return 0, err
	}
	finish := func(status, set string, args ...any) error {
		return s.execFinal(ctx, `UPDATE go_backups SET status=?,updated_at=?`+set+` WHERE id=?`,
			append(append([]any{status, s.clock().UTC().Format(time.RFC3339Nano)}, args...), id)...)
	}
	runErr := s.backupOnce(ctx, id, key, finish)
	if runErr != nil {
		message := backupMessage(runErr)
		if ctx.Err() != nil {
			message = "interrupted"
		}
		return id, errors.Join(runErr, finish("failed", ",error=?", message))
	}
	return id, nil
}

func (s *Server) backupOnce(ctx context.Context, id int64, key string, finish func(string, string, ...any) error) error {
	c := s.Backups
	if c.Err != nil || c.Store == nil {
		return stage("The backup destination is not available", errors.New("not configured"))
	}
	if s.Storage == "" {
		return stage("The data directory is not known", errors.New("no storage"))
	}
	dir := filepath.Join(s.Storage, ".backup")
	// The snapshot and its encrypted copy need about twice the database.
	if info, err := os.Stat(filepath.Join(s.Storage, "data.db")); err == nil {
		if free, _, err := s.diskFree(s.Storage); err == nil && free < 2*uint64(info.Size()) {
			return stage("Not enough free space for the backup", fmt.Errorf("%d bytes free", free))
		}
	}
	snap, _, dbBytes, err := backup.Snapshot(ctx, s.DB, dir)
	if err != nil {
		return stage("The database snapshot failed", err)
	}
	defer os.Remove(snap)
	digest, err := backup.Digest(ctx, snap, "go_backups")
	if err != nil {
		return stage("The database snapshot failed", err)
	}
	var last string
	if err := s.DB.QueryRowContext(ctx, `SELECT db_sha256 FROM go_backups WHERE status IN ('verified','skipped') AND db_sha256!=''
		ORDER BY id DESC LIMIT 1`).Scan(&last); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if last == digest {
		os.Remove(snap)
		return finish("skipped", ",object_key='',db_bytes=?,db_sha256=?,error=''", dbBytes, digest)
	}
	name, err := randomID(8)
	if err != nil {
		return err
	}
	sealed := filepath.Join(dir, "snap-"+name+".enc")
	defer os.Remove(sealed)
	if err := sealFile(snap, sealed, c.Key); err != nil {
		return stage("The backup could not be encrypted", err)
	}
	os.Remove(snap)
	if err := s.putVerified(ctx, c.Store, key, sealed); err != nil {
		return err
	}
	info, err := os.Stat(sealed)
	if err != nil {
		return err
	}
	// The configuration export (without secrets) goes next to it, readable
	// without the key.
	doc, err := ExportConfig(ctx, s.DB, false, s.clock())
	if err != nil {
		return stage("The configuration export failed", err)
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	configPath := filepath.Join(dir, "config-"+name+".json")
	defer os.Remove(configPath)
	if err := writeSynced(configPath, raw); err != nil {
		return stage("The configuration export failed", err)
	}
	if err := s.putVerified(ctx, c.Store, backup.ConfigKey(key), configPath); err != nil {
		return err
	}
	if err := finish("verified", ",size_bytes=?,db_bytes=?,db_sha256=?,error=''", info.Size(), dbBytes, digest); err != nil {
		return err
	}
	// The backup is stored and verified: a problem from here on is logged, never
	// returned, or this backup would be recorded as failed.
	protect, err := s.protectedBackup(ctx)
	if err != nil {
		log.Printf("backups: pruning old backups: %v", err)
		return nil
	}
	deleted, pruneErr := backup.Prune(ctx, c.Store, c.Keep, protect)
	for _, k := range deleted {
		if err := s.execFinal(ctx, `UPDATE go_backups SET status='pruned',updated_at=? WHERE object_key=? AND status='verified'`,
			s.clock().UTC().Format(time.RFC3339Nano), k); err != nil {
			log.Printf("backups: recording a pruned backup: %v", err)
		}
	}
	if pruneErr != nil {
		log.Printf("backups: pruning old backups: %v", pruneErr)
	}
	if len(deleted) > 0 {
		s.systemAudit(ctx, "backup.prune", "backup", c.Destination, map[string]any{"deleted": deleted})
	}
	return nil
}

func (s *Server) diskFree(path string) (uint64, uint64, error) {
	statfs := diskSpace
	if s.statfs != nil {
		statfs = s.statfs
	}
	return statfs(path)
}

// protectedBackup is the key this database was restored from, during the
// first 24 hours after the restore.
func (s *Server) protectedBackup(ctx context.Context) (string, error) {
	from, err := getMeta(ctx, s.DB, "restored_from")
	if err != nil || from == "" {
		return "", err
	}
	at, err := getMeta(ctx, s.DB, "restored_at")
	if err != nil {
		return "", err
	}
	if t, ok := parseStamp(at); !ok || s.clock().Sub(t) > 24*time.Hour {
		return "", nil
	}
	_, key, _ := strings.Cut(from, ":")
	return key, nil
}

func sealFile(src, dst, key string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	err = backup.Seal(out, in, key)
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// putVerified uploads a file and verifies the stored copy.
func (s *Server) putVerified(ctx context.Context, store destination.Store, key, path string) error {
	md5Hex, sha, size, err := fileDigests(ctx, path)
	if err != nil {
		return err
	}
	want := destination.Fingerprint{Size: size, MD5: md5Hex, SHA256: sha}
	receipt, err := store.Put(ctx, key, path, want, noParts)
	if err != nil {
		return err
	}
	if _, err := verifyObject(ctx, store, key, want, receipt.ExpectedETag); err != nil {
		var de *destination.Error
		if errors.As(err, &de) {
			return err
		}
		return stage("The stored backup could not be verified", err)
	}
	return nil
}

// ShutdownBackup makes a best-effort backup when the program stops, unless
// the last successful one is less than 5 minutes old.
func (s *Server) ShutdownBackup(ctx context.Context) error {
	if s.Backups == nil || !s.Backups.OnShutdown || s.Backups.Err != nil {
		return nil
	}
	last, err := s.lastBackupSuccess(ctx)
	if err != nil {
		return err
	}
	if !last.IsZero() && s.clock().Sub(last) < 5*time.Minute {
		return nil
	}
	_, err = s.BackupNow(ctx, "shutdown")
	return err
}

// backupStatusState is off, ok, failing or overdue.
func (s *Server) backupStatusState(ctx context.Context) (string, string, time.Time, error) {
	c := s.Backups
	if c == nil {
		return "off", "", time.Time{}, nil
	}
	if c.Err != nil || c.Store == nil {
		return "failing", "The backup destination is not available", time.Time{}, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT status,error FROM go_backups WHERE status IN ('verified','skipped','failed')
		ORDER BY id DESC LIMIT 2`)
	if err != nil {
		return "", "", time.Time{}, err
	}
	var statuses, errorsText []string
	for rows.Next() {
		var status, message string
		if err := rows.Scan(&status, &message); err != nil {
			rows.Close()
			return "", "", time.Time{}, err
		}
		statuses, errorsText = append(statuses, status), append(errorsText, message)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", "", time.Time{}, err
	}
	last, err := s.lastBackupSuccess(ctx)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if len(statuses) == 2 && statuses[0] == "failed" && statuses[1] == "failed" {
		return "failing", errorsText[0], last, nil
	}
	s.backupMem.mu.Lock()
	started := s.backupMem.started
	s.backupMem.mu.Unlock()
	reference := last
	if reference.IsZero() {
		reference = started
	}
	if !reference.IsZero() && s.clock().Sub(reference) > 2*c.Interval {
		message := ""
		if len(statuses) > 0 && statuses[0] == "failed" {
			message = errorsText[0]
		}
		return "overdue", message, last, nil
	}
	return "ok", "", last, nil
}

func (s *Server) notifyBackups(ctx context.Context, notifier LivenessNotifier) {
	notifier = s.alerts(alertBackup, notifier)
	state, message, last, err := s.backupStatusState(ctx)
	if err != nil {
		return
	}
	s.backupMem.mu.Lock()
	s.backupMem.state = state
	alerted := s.backupMem.alerted
	s.backupMem.mu.Unlock()
	if notifier == nil {
		return
	}
	var text string
	bad := state == "failing" || state == "overdue"
	switch {
	case bad && !alerted:
		if message == "" {
			message = "No recent backup."
		}
		when := "–"
		if !last.IsZero() {
			when = last.UTC().Format(time.RFC3339)
		}
		text = i18n.Tf(s.Language, "Backup failed: %s. The last successful backup was at %s.",
			strings.TrimSuffix(i18n.T(s.Language, message), "."), when)
	case !bad && alerted:
		text = i18n.T(s.Language, "Backups work again.")
	default:
		return
	}
	if err := notifier.Notify(ctx, text); err != nil {
		if ctx.Err() == nil {
			log.Printf("backup alert: %v", err)
		}
		return
	}
	s.backupMem.mu.Lock()
	s.backupMem.alerted = bad
	s.backupMem.mu.Unlock()
}

func (s *Server) cachedBackupState() string {
	if s.Backups == nil {
		return "off"
	}
	s.backupMem.mu.Lock()
	defer s.backupMem.mu.Unlock()
	if s.backupMem.state == "" {
		return "ok"
	}
	return s.backupMem.state
}

// queueBackup durably requests a backup unless one is queued or running.
func queueBackup(ctx context.Context, exec sqlExecer, requestedBy string, now time.Time) (int64, bool, error) {
	stampText := now.UTC().Format(time.RFC3339Nano)
	result, err := exec.ExecContext(ctx, `INSERT INTO go_backups(destination,status,requested_by,created_at,updated_at)
		SELECT '','requested',?,?,? WHERE NOT EXISTS(SELECT 1 FROM go_backups WHERE status IN ('requested','running'))`,
		requestedBy, stampText, stampText)
	if err != nil {
		return 0, false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return 0, false, err
	}
	id, err := result.LastInsertId()
	return id, true, err
}

func (s *Server) requestBackup(w http.ResponseWriter, r *http.Request, user User) {
	if s.Backups == nil {
		failure(w, http.StatusServiceUnavailable, "Backups are not configured")
		return
	}
	var request struct{}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	id, queued, err := queueBackup(r.Context(), s.DB, fmt.Sprintf("web:%d", user.ID), s.clock())
	if err != nil {
		failure(w, http.StatusInternalServerError, "The backup cannot be queued")
		return
	}
	if !queued {
		failure(w, http.StatusConflict, "A backup is already queued or running")
		return
	}
	select {
	case s.backupWake() <- struct{}{}:
	default:
	}
	jsonResponse(w, http.StatusAccepted, map[string]any{"status": "queued", "id": id})
}

func (s *Server) backupsStatus(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	ctx := r.Context()
	fail := func(err error) {
		log.Printf("backup status: %v", err)
		failure(w, http.StatusInternalServerError, "The backup status cannot be read")
	}
	b := map[string]any{"enabled": s.Backups != nil, "state": "off", "encrypted": true, "recent": []any{}}
	if c := s.Backups; c != nil {
		state, message, last, err := s.backupStatusState(ctx)
		if err != nil {
			fail(err)
			return
		}
		b["destination"], b["interval_sec"], b["keep"], b["on_shutdown"] = c.Destination, int64(c.Interval.Seconds()), c.Keep, c.OnShutdown
		b["state"], b["error"] = state, message
		if c.Err != nil {
			b["error"] = "The backup destination is not available"
		}
		if !last.IsZero() {
			b["last_success_at"] = last.UTC().Format(time.RFC3339)
		}
		if attempt, err := s.lastBackupAttempt(ctx); err == nil {
			next := attempt.Add(c.Interval)
			if attempt.IsZero() || next.Before(s.clock()) {
				next = s.clock()
			}
			b["next_at"] = next.UTC().Format(time.RFC3339)
		}
		var running int
		s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_backups WHERE status IN ('requested','running')`).Scan(&running)
		b["running"] = running > 0
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id,object_key,status,size_bytes,db_bytes,requested_by,created_at,error
		FROM go_backups ORDER BY id DESC LIMIT 20`)
	if err != nil {
		fail(err)
		return
	}
	var recent []map[string]any
	for rows.Next() {
		var id, size, dbBytes int64
		var key, status, by, created, message string
		if err := rows.Scan(&id, &key, &status, &size, &dbBytes, &by, &created, &message); err != nil {
			rows.Close()
			fail(err)
			return
		}
		recent = append(recent, map[string]any{"id": id, "object_key": key, "status": status, "size_bytes": size, "db_bytes": dbBytes,
			"requested_by": by, "created_at": created, "error": message})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		fail(err)
		return
	}
	if recent != nil {
		b["recent"] = recent
	}
	o := map[string]any{"enabled": s.Offload != nil, "state": "off"}
	view, err := s.offloadStatus(ctx)
	if err != nil {
		fail(err)
		return
	}
	o["state"], o["pending"], o["verified"], o["failed"] = view.State, view.Pending, view.Verified, view.Failed
	o["oldest_pending_at"], o["last_error"], o["local_removed"], o["remote_bytes"] = view.OldestPending, view.LastError, view.LocalRemoved, view.RemoteBytes
	o["hydrated"], o["hydrated_bytes"] = view.Hydrated, view.HydratedBytes
	if c := s.Offload; c != nil {
		o["destination"], o["delete_local"], o["local_keep_sec"] = c.Destination, c.DeleteLocal, int64(c.LocalKeep.Seconds())
		o["delete_remote"], o["backfill"], o["cache_limit_bytes"], o["error"] = c.DeleteRemote, c.Backfill, c.CacheBytes, ""
		if c.Err != nil {
			o["error"] = "The offload destination is not available"
		}
	}
	deletions := map[string]int64{"pending": 0, "kept": 0, "deleted": 0, "failed": 0}
	drows, err := s.DB.QueryContext(ctx, `SELECT state,count(*) FROM go_offload_remote_deletions GROUP BY state`)
	if err != nil {
		fail(err)
		return
	}
	for drows.Next() {
		var state string
		var n int64
		if err := drows.Scan(&state, &n); err != nil {
			drows.Close()
			fail(err)
			return
		}
		deletions[state] = n
	}
	if err := errors.Join(drows.Err(), drows.Close()); err != nil {
		fail(err)
		return
	}
	o["remote_deletions"] = deletions
	restore := map[string]any{}
	for _, key := range []string{"restored_from", "restored_at", "reindex_pending", "reindexed_segments", "reindex_skipped"} {
		value, err := getMeta(ctx, s.DB, key)
		if err != nil {
			fail(err)
			return
		}
		switch key {
		case "reindex_pending":
			restore[key] = value == "1"
		case "reindexed_segments", "reindex_skipped":
			n := 0
			fmt.Sscan(value, &n)
			restore[key] = n
		case "restored_at":
			if t, ok := parseStamp(value); ok {
				value = t.Format(time.RFC3339)
			}
			restore[key] = value
		default:
			restore[key] = value
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"backup": b, "offload": o, "restore": restore})
}

// restoreCancelledMessage is the error of a management job that a database
// restore cancelled.
const restoreCancelledMessage = "Cancelled by a database restore; start it again if it is still needed"

// RestoreFixup records a restore in the restored database: the backup's own
// row becomes verified, a restored row is added and a re-index of the
// offload destination is requested. Unfinished management jobs of the
// snapshot are cancelled. dir holds the database, which may still be staged;
// storage is the data directory it is for.
func RestoreFixup(ctx context.Context, dir, storage, dest, key string) (result error) {
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	now := time.Now()
	text := now.UTC().Format(time.RFC3339Nano)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE go_backups SET status='verified',error='',updated_at=? WHERE object_key=?`, text, key); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_backups(destination,object_key,status,requested_by,created_at,updated_at)
		VALUES(?,?,'restored','restore',?,?)`, dest, key, text, text); err != nil {
		return err
	}
	// Management jobs in the snapshot may have been cancelled after the
	// backup was taken: none of them runs again without a new request.
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_station_maintenance WHERE op_id IN (SELECT id FROM go_manage_ops
		WHERE status IN ('awaiting_confirmation','pending','running'))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='cancelled',error=?,updated_at=?
		WHERE status IN ('awaiting_confirmation','pending','running')`, restoreCancelledMessage, text); err != nil {
		return err
	}
	for k, v := range map[string]string{"restored_from": dest + ":" + key, "restored_at": stamp(now), "reindex_pending": "1", "reindex_from_day": "",
		"reindex_attempts": "0", "reindex_next_at": ""} {
		if err := setMeta(ctx, tx, k, v, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	recordings, err := filepath.Abs(filepath.Join(storage, "recordings"))
	if err != nil {
		return err
	}
	prefix := recordings + string(filepath.Separator)
	var outside int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT filepath FROM segments ORDER BY id DESC LIMIT 20)
		WHERE substr(filepath,1,length(?))!=?`, prefix, prefix).Scan(&outside); err == nil && outside > 0 {
		log.Printf("restore: recordings of the restored database are outside %s; use the same OASA_STORAGE path as before", recordings)
	}
	return nil
}

// restoreStagePrefix names the directories in which a restored database is
// prepared.
const restoreStagePrefix = ".db-restore-"

// CleanRestoreStages removes what interrupted restores left in storage. The
// caller holds the process lock.
func CleanRestoreStages(storage string) {
	entries, _ := os.ReadDir(storage)
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), restoreStagePrefix) {
			if err := os.RemoveAll(filepath.Join(storage, entry.Name())); err != nil {
				log.Printf("restore: %v", err)
			}
		}
	}
}

// RestoreDatabase restores the backup key (the newest when key is "") of the
// destination dest into storage and returns its key. RestoreFixup corrects
// the database in a staging directory and only the finished one is
// published, so an interrupted restore starts again at the next start
// instead of leaving a database that was never corrected.
func RestoreDatabase(ctx context.Context, store destination.Store, dest, key, storage, passphrase string) (string, error) {
	stage, err := os.MkdirTemp(storage, restoreStagePrefix)
	if err != nil {
		return "", err
	}
	defer CleanRestoreStages(storage)
	if key, err = backup.Restore(ctx, store, key, stage, passphrase); err != nil {
		return "", err
	}
	if err := RestoreFixup(ctx, stage, storage, dest, key); err != nil {
		return "", err
	}
	return key, publishRestored(filepath.Join(stage, "data.db"), storage)
}

// RestoreConfigOnly imports a configuration export into a new database.
func RestoreConfigOnly(ctx context.Context, storage string, raw []byte, env func(string) string,
	validate func(get func(string) string) error) (result error) {
	doc, err := ParseConfig(raw)
	if err != nil {
		return err
	}
	if missing, err := backup.DatabaseMissing(storage); err != nil {
		return err
	} else if !missing {
		return backup.ErrDatabaseExists
	}
	if err := os.MkdirAll(storage, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(storage, ".config-restore-")
	if err != nil {
		return err
	}
	var snapshot string
	defer func() {
		for _, path := range []string{snapshot, filepath.Join(stage, "data.db"), filepath.Join(stage, "data.db-wal"),
			filepath.Join(stage, "data.db-shm"), filepath.Join(stage, "data.db-journal"), stage} {
			if path == "" {
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, fmt.Errorf("clean config restore stage: %w", err))
			}
		}
	}()
	db, err := OpenDatabase(ctx, stage)
	if err != nil {
		return err
	}
	defer func() {
		if db != nil {
			result = errors.Join(result, db.Close())
		}
	}()
	diff, err := ImportConfig(ctx, db, doc, false, env, validate, time.Now())
	if err != nil {
		return err
	}
	for _, change := range diff.Settings {
		if change.Reason == "locked" {
			log.Printf("restore: %s is not imported, because it is locked to the environment on this server", change.Key)
		} else if change.Reason == "file" {
			log.Printf("restore: %s is not imported, because a program or file it needs does not exist on this server", change.Key)
		} else if change.Action == "skip" {
			log.Printf("restore: %s is not imported, because a password or key it needs is not set on this server", change.Key)
		}
	}
	snapshot, _, _, err = backup.Snapshot(ctx, db, stage)
	if err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		db = nil
		return err
	}
	db = nil
	if err := backup.ValidateDatabase(ctx, snapshot); err != nil {
		return err
	}
	return publishRestored(snapshot, storage)
}

// publishRestored moves a finished database into place as the database of
// storage. It never replaces one.
func publishRestored(staged, storage string) error {
	// A write-ahead log would hold changes that are not in the file yet.
	if _, err := os.Lstat(staged + "-wal"); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(errors.New("the restored database was not closed completely"), err)
	}
	file, err := os.Open(staged)
	if err != nil {
		return err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if missing, err := backup.DatabaseMissing(storage); err != nil {
		return err
	} else if !missing {
		return backup.ErrDatabaseExists
	}
	if err := backup.PublishRestoredDatabase(staged, filepath.Join(storage, "data.db")); err != nil {
		return err
	}
	if err := syncDirectory(storage); err != nil {
		return fmt.Errorf("restored database published but directory sync failed: %w", err)
	}
	return nil
}

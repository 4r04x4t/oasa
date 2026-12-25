package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Archive management jobs. Everything that touches files or deletes
// something is a durable job in go_manage_ops, run one at a time by
// RunManagement (or inline by the HTTP handler when the worker is idle).
// Every job records the phase it finished, and each phase checks the state
// before acting, so a job interrupted by a crash or restart is resumed and
// repeating a step is harmless.

// opProgress is the progress shown for a job.
type opProgress struct {
	Done      int   `json:"done"`
	Total     int   `json:"total"`
	Bytes     int64 `json:"bytes"`
	Protected int   `json:"protected"`
	Partial   int   `json:"partial"`
	Missing   int   `json:"missing"`
	Skipped   int   `json:"skipped,omitempty"`
	// TitleLogDay is the day a range-offload goes on with when it queues the
	// copies of the title logs.
	TitleLogDay string `json:"title_log_day,omitempty"`
	// DatabaseRetries counts the attempts that failed because the database could
	// not be used.
	DatabaseRetries int `json:"database_retries,omitempty"`
}

type manageOp struct {
	ID, Kind   string
	StationID  int64
	Target     string
	Params     json.RawMessage
	Status     string
	Phase      string
	Progress   opProgress
	Error      string
	ActorKind  string
	Actor      string
	ChatID     int64
	After      string
	ExpiresAt  string
	NotBefore  string
	CreatedAt  string
	UpdatedAt  string
	stationRaw sql.NullInt64
}

const opColumns = `id,kind,station_id,target,params,status,phase,progress,error,actor_kind,actor,chat_id,after,expires_at,not_before,created_at,updated_at`

type rowScanner interface{ Scan(...any) error }

func scanOp(row rowScanner) (manageOp, error) {
	var op manageOp
	var params, progress string
	err := row.Scan(&op.ID, &op.Kind, &op.stationRaw, &op.Target, &params, &op.Status, &op.Phase, &progress, &op.Error,
		&op.ActorKind, &op.Actor, &op.ChatID, &op.After, &op.ExpiresAt, &op.NotBefore, &op.CreatedAt, &op.UpdatedAt)
	if err != nil {
		return op, err
	}
	op.StationID = op.stationRaw.Int64
	op.Params = json.RawMessage(params)
	_ = json.Unmarshal([]byte(progress), &op.Progress)
	return op, nil
}

func loadOp(ctx context.Context, q rowQuerier, id string) (manageOp, error) {
	return scanOp(q.QueryRowContext(ctx, `SELECT `+opColumns+` FROM go_manage_ops WHERE id=?`, id))
}

// retryLater keeps a job pending and runs it again after the delay.
type retryLater struct{ after time.Duration }

func (r retryLater) Error() string { return "retry later" }

func retryIn(d time.Duration) error { return retryLater{d} }

// databaseRetries bounds the attempts of a job while the database cannot be
// used: an hour or more, one try every 10 seconds plus the busy timeout.
const databaseRetries = 360

// retryDatabase keeps a job pending after a database lock, a full disk or an
// I/O error, which a later attempt may not meet; other errors stay as they are.
func retryDatabase(op *manageOp, err error) error {
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		return err
	}
	switch sqliteErr.Code {
	case sqlite3.ErrBusy, sqlite3.ErrLocked, sqlite3.ErrFull, sqlite3.ErrIoErr:
	default:
		return err
	}
	if op.Progress.DatabaseRetries++; op.Progress.DatabaseRetries > databaseRetries {
		op.Progress.DatabaseRetries = 0
		return err
	}
	log.Printf("archive management %s (%s): %v; trying again", op.ID, op.Kind, err)
	return retryIn(10 * time.Second)
}

// opFailure is a final failure with a short operator message (no paths).
type opFailure struct{ message string }

func (f opFailure) Error() string { return f.message }

func failOp(message string) error { return opFailure{message} }

// opActions maps job kinds to audit actions and object kinds.
var opActions = map[string][2]string{
	"clip-delete": {"clip.delete", "clip"}, "day-delete": {"day.delete", "day"}, "range-delete": {"range.delete", "station"},
	"range-reassign": {"range.reassign", "station"}, "range-offload": {"range.offload", "station"},
	"station-rename": {"station.rename", "station"}, "station-delete": {"station.delete", "station"},
}

func newOpID() (string, error) {
	id, err := randomID(18)
	if err != nil {
		return "", err
	}
	return "op-" + id, nil
}

// opObject is the audit object id of a job.
func opObject(op manageOp) string {
	if op.Kind == "clip-delete" {
		return op.Target
	}
	if op.Kind == "day-delete" {
		return fmt.Sprintf("%d:%s", op.StationID, op.Target)
	}
	return fmt.Sprint(op.StationID)
}

// queueOp inserts a job and its 'requested' audit row (and 'confirmed' when
// the request itself was confirmed with the password).
func (s *Server) queueOp(ctx context.Context, tx *sql.Tx, op manageOp, details map[string]any) error {
	return insertOp(ctx, tx, s.clock(), op, details)
}

func insertOp(ctx context.Context, tx *sql.Tx, now time.Time, op manageOp, details map[string]any) error {
	if op.Params == nil {
		op.Params = json.RawMessage("{}")
	}
	if op.Status == "" {
		op.Status = "pending"
	}
	progress, _ := json.Marshal(op.Progress)
	var station any
	if op.StationID > 0 {
		station = op.StationID
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_manage_ops(id,kind,station_id,target,params,status,phase,progress,error,actor_kind,actor,
		chat_id,after,expires_at,not_before,created_at,updated_at) VALUES(?,?,?,?,?,?,'',?,'',?,?,?,?,?,'',?,?)`,
		op.ID, op.Kind, station, op.Target, string(op.Params), op.Status, string(progress), op.ActorKind, op.Actor, op.ChatID, op.After,
		op.ExpiresAt, stamp(now), stamp(now)); err != nil {
		return err
	}
	action := opActions[op.Kind]
	entry := auditEntry{ActorKind: op.ActorKind, Actor: op.Actor, Action: action[0], ObjectKind: action[1], ObjectID: opObject(op),
		OpID: op.ID, Outcome: "requested", Details: details}
	if err := writeAudit(ctx, tx, now, entry); err != nil {
		return err
	}
	if op.Status == "pending" {
		entry.Outcome, entry.Details = "confirmed", nil
		return writeAudit(ctx, tx, now, entry)
	}
	return nil
}

// RunManagement runs the management jobs. Jobs interrupted by a restart
// are resumed from their last finished phase.
func (s *Server) RunManagement(ctx context.Context) error {
	poll := s.managePoll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if err := s.managementPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("archive management: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// managementPass expires unconfirmed jobs, removes maintenance left behind
// by failed or cancelled jobs, and runs the due jobs.
func (s *Server) managementPass(ctx context.Context) error {
	if err := s.expireOps(ctx); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_station_maintenance WHERE op_id IN
		(SELECT id FROM go_manage_ops WHERE status IN ('cancelled','completed') OR (status='failed' AND phase IN ('','maintenance','stopping','wait')))
		OR op_id NOT IN (SELECT id FROM go_manage_ops)`); err != nil {
		return err
	}
	for i := 0; i < 50 && ctx.Err() == nil; i++ {
		ran, err := s.runNextOp(ctx)
		if err != nil || !ran {
			return err
		}
	}
	return nil
}

// expireOps cancels jobs not confirmed in time.
func (s *Server) expireOps(ctx context.Context) error {
	now := s.clock()
	rows, err := s.DB.QueryContext(ctx, `SELECT `+opColumns+` FROM go_manage_ops WHERE status='awaiting_confirmation' AND expires_at<=?`, stamp(now))
	if err != nil {
		return err
	}
	var expired []manageOp
	for rows.Next() {
		op, err := scanOp(rows)
		if err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, op)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, op := range expired {
		if err := s.cancelOp(ctx, op, "system", "system", "The confirmation time ran out"); err != nil {
			return err
		}
	}
	return nil
}

// cancelOp cancels a job that has not started (awaiting confirmation or
// pending), and removes the maintenance of a station job that has not
// changed anything yet. A job that went on since op was read is not cancelled.
func (s *Server) cancelOp(ctx context.Context, op manageOp, actorKind, actor, reason string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='cancelled',error=?,updated_at=? WHERE id=?
		AND status IN ('awaiting_confirmation','pending') AND phase=?`, reason, stamp(s.clock()), op.ID, op.Phase)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if err == nil {
			err = errNotCancellable
		}
		return err
	}
	if op.Kind == "clip-delete" && op.Phase == "" {
		// The clip was only marked; it gets its earlier status back.
		var p clipParams
		_ = json.Unmarshal(op.Params, &p)
		if p.Previous != "completed" && p.Previous != "failed" && p.Previous != "pending" {
			p.Previous = "completed"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE export_jobs SET status=? WHERE id=? AND status='deleting'`, p.Previous, op.Target); err != nil {
			return err
		}
	}
	if unchangedPhase(op.Phase) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM go_station_maintenance WHERE op_id=?`, op.ID); err != nil {
			return err
		}
	}
	action := opActions[op.Kind]
	if err := writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: actorKind, Actor: actor, Action: action[0], ObjectKind: action[1],
		ObjectID: opObject(op), OpID: op.ID, Outcome: "cancelled", Details: map[string]any{"reason": reason}}); err != nil {
		return err
	}
	return tx.Commit()
}

var errNotCancellable = errors.New("the operation cannot be cancelled")

// runNextOp runs the oldest due job, if there is one.
func (s *Server) runNextOp(ctx context.Context) (bool, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	// Every job runs under opMu, so a job still 'running' here was interrupted
	// by a restart, or its last status write failed; it goes on from its last
	// finished phase.
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_manage_ops SET status='pending' WHERE status='running'`); err != nil {
		return false, err
	}
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM go_manage_ops WHERE status='pending' AND not_before<=?
		ORDER BY not_before,created_at,id LIMIT 1`, stamp(s.clock())).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, s.runOpLocked(ctx, id)
}

// runInline runs a job inside the request when the worker is idle. It
// reports false when the job is left to the worker.
func (s *Server) runInline(ctx context.Context, id string) (manageOp, bool) {
	if !s.opMu.TryLock() {
		return manageOp{}, false
	}
	defer s.opMu.Unlock()
	if err := s.runOpLocked(ctx, id); err != nil {
		log.Printf("archive management %s: %v", id, err)
	}
	op, err := loadOp(context.WithoutCancel(ctx), s.DB, id)
	return op, err == nil && op.Status == "completed"
}

// runOpLocked claims and runs one step of a job; s.opMu is held.
func (s *Server) runOpLocked(ctx context.Context, id string) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE go_manage_ops SET status='running',updated_at=? WHERE id=? AND status='pending'`,
		stamp(s.clock()), id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return err
	}
	op, err := loadOp(ctx, s.DB, id)
	if err != nil {
		return err
	}
	var runErr error
	switch op.Kind {
	case "clip-delete":
		runErr = s.opClipDelete(ctx, &op)
	case "day-delete":
		runErr = s.opDayDelete(ctx, &op)
	case "range-delete":
		runErr = s.opRangeDelete(ctx, &op)
	case "range-reassign":
		runErr = s.opRangeReassign(ctx, &op)
	case "range-offload":
		runErr = s.opRangeOffload(ctx, &op)
	case "station-rename":
		runErr = s.opStationRename(ctx, &op)
	case "station-delete":
		runErr = s.opStationDelete(ctx, &op)
	default:
		runErr = failOp("Unknown operation")
	}
	if ctx.Err() == nil {
		runErr = retryDatabase(&op, runErr)
	}
	done := context.WithoutCancel(ctx)
	now := s.clock()
	progress, _ := json.Marshal(op.Progress)
	action := opActions[op.Kind]
	entry := auditEntry{ActorKind: "system", Actor: "worker", Action: action[0], ObjectKind: action[1], ObjectID: opObject(op), OpID: op.ID}
	var later retryLater
	var final opFailure
	switch {
	case runErr == nil:
		if _, err := s.DB.ExecContext(done, `UPDATE go_manage_ops SET status='completed',phase='done',progress=?,error='',updated_at=? WHERE id=?`,
			string(progress), stamp(now), op.ID); err != nil {
			return err
		}
		entry.Outcome = "completed"
		entry.Details = map[string]any{"done": op.Progress.Done, "total": op.Progress.Total, "bytes": op.Progress.Bytes,
			"protected": op.Progress.Protected, "partial": op.Progress.Partial, "missing": op.Progress.Missing}
		return writeAudit(done, s.DB, now, entry)
	case ctx.Err() != nil:
		_, err := s.DB.ExecContext(done, `UPDATE go_manage_ops SET status='pending',progress=?,updated_at=? WHERE id=? AND status='running'`,
			string(progress), stamp(now), op.ID)
		return err
	case errors.As(runErr, &later):
		_, err := s.DB.ExecContext(done, `UPDATE go_manage_ops SET status='pending',progress=?,not_before=?,updated_at=? WHERE id=?`,
			string(progress), stamp(now.Add(later.after)), stamp(now), op.ID)
		return err
	default:
		message := "The operation failed; details are in the server log"
		if errors.As(runErr, &final) {
			message = final.message
		}
		log.Printf("archive management %s (%s): %v", op.ID, op.Kind, runErr)
		if _, err := s.DB.ExecContext(done, `UPDATE go_manage_ops SET status='failed',progress=?,error=?,updated_at=? WHERE id=?`,
			string(progress), message, stamp(now), op.ID); err != nil {
			return err
		}
		entry.Outcome = "failed"
		entry.Details = map[string]any{"error": message, "phase": op.Phase}
		return writeAudit(done, s.DB, now, entry)
	}
}

// setPhase records the phase a job finished and its progress.
func (s *Server) setPhase(ctx context.Context, op *manageOp, phase string) error {
	op.Phase = phase
	progress, _ := json.Marshal(op.Progress)
	_, err := s.DB.ExecContext(ctx, `UPDATE go_manage_ops SET phase=?,progress=?,updated_at=? WHERE id=?`, phase, string(progress),
		stamp(s.clock()), op.ID)
	return err
}

func (s *Server) saveProgress(ctx context.Context, op *manageOp) error {
	return s.setPhase(ctx, op, op.Phase)
}

// stationActive is the SQL predicate that skips stations under
// maintenance; alias is the column or alias holding the station id.
func stationActive(alias string) string {
	return "NOT EXISTS (SELECT 1 FROM go_station_maintenance gsm WHERE gsm.station_id=" + alias + ")"
}

func underMaintenance(ctx context.Context, q rowQuerier, station int64) (string, bool, error) {
	var op string
	err := q.QueryRowContext(ctx, `SELECT op_id FROM go_station_maintenance WHERE station_id=?`, station).Scan(&op)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return op, err == nil, err
}

// enterMaintenance puts a station in maintenance for op.
func (s *Server) enterMaintenance(ctx context.Context, station int64, opID string) error {
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_station_maintenance(station_id,op_id,since) VALUES(?,?,?)
		ON CONFLICT(station_id) DO NOTHING`, station, opID, stamp(s.clock())); err != nil {
		return err
	}
	owner, _, err := underMaintenance(ctx, s.DB, station)
	if err != nil {
		return err
	}
	if owner != opID {
		return failOp("The station is under maintenance by another operation")
	}
	return nil
}

func leaveMaintenance(ctx context.Context, exec sqlExecer, station int64) error {
	_, err := exec.ExecContext(ctx, `DELETE FROM go_station_maintenance WHERE station_id=?`, station)
	return err
}

// stationBusy reports whether background work still uses the station's
// files: a running clip, a day or an hour being rendered, a running
// transcript, an upload in progress, or a download of a segment stored only
// remotely. A queued deletion of a private copy uses only the remote key, and
// the copy worker skips stations in maintenance, so waiting for one would
// never end.
func (s *Server) stationBusy(ctx context.Context, station int64) (bool, error) {
	var busy int
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM export_jobs WHERE station_id=?1 AND status='running') +
		(SELECT count(*) FROM go_daily_archive_days WHERE station_id=?1 AND status='rendering') +
		(SELECT count(*) FROM go_daily_archive_parts WHERE station_id=?1 AND status='rendering') +
		(SELECT count(*) FROM go_transcript_jobs WHERE station_id=?1 AND status='running') +
		(SELECT count(*) FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=?1 AND j.status='uploading') +
		(SELECT count(*) FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=?1 AND j.status='uploading') +
		(SELECT count(*) FROM go_daily_archive_files WHERE station_id=?1 AND status='uploading') +
		(SELECT count(*) FROM go_destination_uploads WHERE station_id=?1 AND status='uploading')`, station).Scan(&busy)
	if err != nil || busy > 0 {
		return busy > 0, err
	}
	return s.hydratingStation(ctx, station)
}

// unchangedPhase reports whether a rename or deletion of a station in this
// phase has not changed anything yet.
func unchangedPhase(phase string) bool {
	return phase == "" || phase == "maintenance" || phase == "stopping" || phase == "wait"
}

// stationMoving reports whether the files of a segment's station are about to
// be renamed or deleted, or were already: from the phase "stopping" on.
func (s *Server) stationMoving(ctx context.Context, segment int64) (bool, error) {
	var moving bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM segments g JOIN go_station_maintenance m ON m.station_id=g.station_id
		JOIN go_manage_ops o ON o.id=m.op_id WHERE g.id=? AND o.phase NOT IN ('','maintenance'))`, segment).Scan(&moving)
	return moving, err
}

// quiesceStation waits until nothing uses the station's files and then stops
// its recorder. The recorder stops last, because the work can take hours and
// the audio of that time cannot be recorded again; no new work starts while
// the station is in maintenance. Downloads for playback do begin until the phase
// "stopping"; one that runs then lets the recorder go on and is waited for again.
func (s *Server) quiesceStation(ctx context.Context, op *manageOp, station int64) error {
	if err := s.waitStationIdle(ctx, station); err != nil {
		return err
	}
	if err := s.setPhase(ctx, op, "stopping"); err != nil {
		return err
	}
	if s.Recorders != nil {
		state, _, _ := s.Recorders.Snapshot(station)
		if state != "stopped" && state != "failed" && state != "unavailable" && state != "" {
			if err := s.waitStationIdle(ctx, station); err != nil {
				return errors.Join(err, s.setPhase(ctx, op, "maintenance"))
			}
			stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := s.Recorders.Stop(stopCtx, station)
			cancel()
			if err != nil {
				log.Printf("archive management %s: stop station %d: %v", op.ID, station, err)
			}
			if state, _, _ = s.Recorders.Snapshot(station); state != "stopped" && state != "failed" && state != "unavailable" && state != "" {
				return retryIn(5 * time.Second)
			}
		}
	}
	// Work claimed at the moment maintenance began may show only now.
	return s.waitStationIdle(ctx, station)
}

// waitStationIdle retries the job until nothing uses the station's files. It
// fails after 6 hours of maintenance; a retried job enters maintenance again
// and has the full time again.
func (s *Server) waitStationIdle(ctx context.Context, station int64) error {
	busy, err := s.stationBusy(ctx, station)
	if err != nil {
		return err
	}
	if !busy {
		return nil
	}
	var since string
	if err := s.DB.QueryRowContext(ctx, `SELECT since FROM go_station_maintenance WHERE station_id=?`, station).Scan(&since); err != nil {
		return err
	}
	if start, ok := parseStamp(since); ok && s.clock().Sub(start) > 6*time.Hour {
		if err := leaveMaintenance(ctx, s.DB, station); err != nil {
			return err
		}
		return failOp("The station stayed busy for 6 hours; try again later")
	}
	return retryIn(10 * time.Second)
}

// linkFile is os.Link; tests replace it to force the copy fallback.
var linkFile = os.Link

// linkOrCopy makes dst a hard link of src, or a synced copy when the file
// system cannot link. An existing dst with the same content is accepted.
func linkOrCopy(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		same, err := sameContent(src, dst)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("%s already exists with other content", filepath.Base(dst))
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	err := linkFile(src, dst)
	if err == nil {
		return syncDirectory(filepath.Dir(dst))
	}
	if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EMLINK) || errors.Is(err, fs.ErrPermission) {
		return copyFileSynced(src, dst)
	}
	return err
}

// copyFileSynced copies src to dst through a synced temporary file in the
// destination directory and keeps the source modification time.
func copyFileSynced(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".oasa-copy-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, info.Mode().Perm()); err != nil {
		return err
	}
	if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dst))
}

// sameContent compares two files by size and SHA-256.
func sameContent(a, b string) (bool, error) {
	ia, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if ia.Size() != ib.Size() {
		return false, nil
	}
	if os.SameFile(ia, ib) {
		return true, nil
	}
	sum := func(path string) ([32]byte, error) {
		var out [32]byte
		f, err := os.Open(path)
		if err != nil {
			return out, err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return out, err
		}
		copy(out[:], h.Sum(nil))
		return out, nil
	}
	sa, err := sum(a)
	if err != nil {
		return false, err
	}
	sb, err := sum(b)
	return sa == sb, err
}

// requestIndexRebuild makes the next daily pass rebuild the archive
// indexes, after an operation changed what they list.
func (s *Server) requestIndexRebuild() {
	s.indexMu.Lock()
	s.indexPassAt = time.Time{}
	s.indexMu.Unlock()
}

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

// ArchiveManager deletes files on Archive.org. It is optional: the server
// finds it on s.Archive by type assertion, so ArchivePublisher and its
// fakes stay unchanged.
type ArchiveManager interface {
	DeleteFile(ctx context.Context, item, name string) error
	FileListed(ctx context.Context, item, name string) (bool, error)
}

func (s *Server) archiveManager() (ArchiveManager, bool) {
	if s.Archive == nil {
		return nil, false
	}
	m, ok := s.Archive.(ArchiveManager)
	return m, ok
}

// remoteVerifyLimit is how long a remote day delete waits for Archive.org
// to stop listing the files.
const remoteVerifyLimit = 48 * time.Hour

type dayDeleteParams struct {
	Local  bool `json:"local"`
	Remote bool `json:"remote"`
}

// dayRename serves POST /api/daily-archive/days/{station}/{day}/rename.
// The title is stored as an override; Retry and updates keep it, and an
// uploaded day gets it on Archive.org through the normal refresh.
func (s *Server) dayRename(w http.ResponseWriter, r *http.Request, station int64, day string, user User) {
	var request struct {
		Title string `json:"title"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid title")
		return
	}
	title := strings.TrimSpace(request.Title)
	if n := utf8.RuneCountInString(title); n > 200 || len(title) > 1024 || !utf8.ValidString(title) ||
		strings.ContainsFunc(title, unicode.IsControl) {
		failure(w, http.StatusBadRequest, "The title is too long or contains invalid characters")
		return
	}
	ctx := r.Context()
	var name, item, status string
	err := s.DB.QueryRowContext(ctx, `SELECT s.name,d.item_id,d.status FROM go_daily_archive_days d JOIN stations s ON s.id=d.station_id
		WHERE d.station_id=? AND d.day=?`, station, day).Scan(&name, &item, &status)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Day not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The day cannot be changed")
		return
	}
	var uploaded int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE station_id=? AND day=? AND item_id!='' AND md5!=''
		AND status IN ('verified','removed','staged','uncertain')`, station, day).Scan(&uploaded); err != nil {
		failure(w, http.StatusInternalServerError, "The day cannot be changed")
		return
	}
	if uploaded > 0 && s.Archive == nil {
		failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
		return
	}
	effective := title
	if effective == "" {
		effective = dayTitle(name, day)
	}
	now := s.clock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The day cannot be changed")
		return
	}
	defer tx.Rollback()
	queued := false
	_, err = tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET title_override=?,updated_at=? WHERE station_id=? AND day=?`,
		title, now.Format(time.RFC3339Nano), station, day)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE go_daily_archive_files SET title=? WHERE station_id=? AND day=?`, effective, station, day)
	}
	if err == nil && uploaded > 0 {
		queued, err = requestDayRefresh(ctx, tx, station, day, now)
	}
	if err == nil {
		kind, actor := actorOf(user)
		err = writeAudit(ctx, tx, now, auditEntry{ActorKind: kind, Actor: actor, Action: "day.retitle", ObjectKind: "day",
			ObjectID: stationIDText(station) + ":" + day, Outcome: "completed",
			Details: map[string]any{"title": effective, "archive_org_update": queued}})
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("day rename: %v", err)
		failure(w, http.StatusInternalServerError, "The day cannot be changed")
		return
	}
	s.requestIndexRebuild()
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved", "title": effective, "archive_org_update": queued})
}

// dayDelete serves POST /api/daily-archive/days/{station}/{day}/delete.
func (s *Server) dayDelete(w http.ResponseWriter, r *http.Request, station int64, day string, user User) {
	var request struct {
		Password      string `json:"password"`
		Local         bool   `json:"local"`
		Remote        bool   `json:"remote"`
		ConfirmRemote bool   `json:"confirm_remote"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if !request.Local && !request.Remote {
		failure(w, http.StatusBadRequest, "Choose what to delete")
		return
	}
	if request.Remote {
		if !s.ArchiveRemoteDelete {
			failure(w, http.StatusForbidden, "Deleting files on Archive.org is turned off in the settings")
			return
		}
		if _, ok := s.archiveManager(); !ok {
			failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
			return
		}
		if !request.ConfirmRemote {
			failure(w, http.StatusBadRequest, "Confirm that the public copy on Archive.org will be deleted")
			return
		}
	}
	ctx := r.Context()
	if err := s.confirmPassword(ctx, user, request.Password); err != nil {
		confirmFailure(w, err)
		return
	}
	kind, actor := actorOf(user)
	opID, status, message := s.requestDayDelete(ctx, station, day, dayDeleteParams{Local: request.Local, Remote: request.Remote},
		manageOp{ActorKind: kind, Actor: actor, Status: "pending"})
	if message != "" {
		failure(w, status, message)
		return
	}
	if !request.Remote {
		if _, done := s.runInline(ctx, opID); done {
			jsonResponse(w, http.StatusOK, map[string]string{"status": "deleted", "op_id": opID})
			return
		}
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "queued", "op_id": opID})
}

// requestDayDelete checks a day and queues its deletion; on refusal it
// returns the HTTP status and message.
func (s *Server) requestDayDelete(ctx context.Context, station int64, day string, params dayDeleteParams, op manageOp) (string, int, string) {
	var status string
	err := s.DB.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", http.StatusNotFound, "Day not found"
	}
	if err != nil {
		return "", http.StatusInternalServerError, "The day cannot be deleted"
	}
	var busy int
	if err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM go_daily_archive_files WHERE station_id=?1 AND day=?2 AND status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily' AND station_id=?1 AND day=?2 AND status IN ('pending','uploading','deleting')) +
		(SELECT count(*) FROM go_manage_ops WHERE kind='day-delete' AND station_id=?1 AND target=?2 AND status IN ('pending','running'))`,
		station, day).Scan(&busy); err != nil {
		return "", http.StatusInternalServerError, "The day cannot be deleted"
	}
	if busy > 0 || status == "rendering" || status == "uploading" || status == "hourly" || status == "updating" {
		return "", http.StatusConflict, "The day cannot be deleted while it is being archived or uploaded"
	}
	if op.ID == "" {
		id, err := newOpID()
		if err != nil {
			return "", http.StatusInternalServerError, "The day cannot be deleted"
		}
		op.ID = id
	}
	op.Kind, op.StationID, op.Target = "day-delete", station, day
	op.Params, _ = json.Marshal(params)
	var files int
	var bytes int64
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*),COALESCE(sum(size_bytes),0) FROM go_daily_archive_files WHERE station_id=? AND day=?
		AND status NOT IN ('removed','superseded','remote_deleted')`, station, day).Scan(&files, &bytes)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", http.StatusInternalServerError, "The day cannot be deleted"
	}
	defer tx.Rollback()
	err = s.queueOp(ctx, tx, op, map[string]any{"local": params.Local, "remote": params.Remote, "files": files, "bytes": bytes})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("day delete: %v", err)
		return "", http.StatusInternalServerError, "The day cannot be deleted"
	}
	return op.ID, 0, ""
}

type dayFileRow struct {
	id, path, item, filename, md5, status string
	size                                  int64
}

func (s *Server) dayFiles(ctx context.Context, station int64, day string) ([]dayFileRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,path,item_id,filename,md5,status,size_bytes FROM go_daily_archive_files
		WHERE station_id=? AND day=? ORDER BY filename,revision`, station, day)
	if err != nil {
		return nil, err
	}
	var files []dayFileRow
	for rows.Next() {
		var f dayFileRow
		if err := rows.Scan(&f.id, &f.path, &f.item, &f.filename, &f.md5, &f.status, &f.size); err != nil {
			rows.Close()
			return nil, err
		}
		files = append(files, f)
	}
	return files, errors.Join(rows.Err(), rows.Close())
}

// onArchiveOrg reports whether a day file was uploaded to Archive.org.
func (f dayFileRow) onArchiveOrg() bool {
	return f.item != "" && f.md5 != "" && (f.status == "verified" || f.status == "removed" || f.status == "remote_deleting" ||
		f.status == "remote_deleted" || f.status == "removing")
}

// opDayDelete deletes a day's local files (phase local), then its files on
// Archive.org (remote) and waits until Archive.org no longer lists them
// (remote-verify).
func (s *Server) opDayDelete(ctx context.Context, op *manageOp) error {
	var p dayDeleteParams
	if err := json.Unmarshal(op.Params, &p); err != nil {
		return failOp("Invalid operation parameters")
	}
	station, day := op.StationID, op.Target
	if op.Phase == "" {
		if p.Local {
			if err := s.deleteDayLocal(ctx, op, station, day); err != nil {
				return err
			}
		}
		if err := s.setPhase(ctx, op, "local"); err != nil {
			return err
		}
	}
	if !p.Remote {
		s.requestIndexRebuild()
		return nil
	}
	manager, ok := s.archiveManager()
	if !ok {
		return failOp("Archive.org is not configured")
	}
	if op.Phase == "local" {
		if err := s.deleteDayRemote(ctx, op, manager, station, day); err != nil {
			return err
		}
		if err := s.setPhase(ctx, op, "remote"); err != nil {
			return err
		}
	}
	if op.Phase == "remote" {
		files, err := s.dayFiles(ctx, station, day)
		if err != nil {
			return err
		}
		listed := 0
		for _, f := range files {
			if f.status != "remote_deleting" {
				continue
			}
			still, err := manager.FileListed(ctx, f.item, f.filename)
			if err != nil || still {
				listed++
				continue
			}
			if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='remote_deleted',updated_at=? WHERE id=?`,
				s.clock().Format(time.RFC3339Nano), f.id); err != nil {
				return err
			}
			op.Progress.Done++
		}
		_ = s.saveProgress(ctx, op)
		if listed > 0 {
			if created, ok := parseStamp(op.CreatedAt); ok && s.clock().Sub(created) > remoteVerifyLimit {
				return failOp("Archive.org still lists the file; retry later")
			}
			return retryIn(5 * time.Minute)
		}
		// Files that were never on Archive.org do not keep a day whose public
		// files are gone in its state.
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='deleted',updated_at=? WHERE station_id=? AND day=?
			AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files f WHERE f.station_id=? AND f.day=?
				AND f.status NOT IN ('removed','remote_deleted','superseded') AND (f.item_id!='' AND NOT (f.status='skipped' AND f.error=?) OR NOT EXISTS (
				SELECT 1 FROM go_daily_archive_files r WHERE r.station_id=f.station_id AND r.day=f.day AND r.status='remote_deleted')))`,
			s.clock().Format(time.RFC3339Nano), station, day, station, day, archiveWithdrawnMessage); err != nil {
			return err
		}
		s.requestIndexRebuild()
	}
	return nil
}

// deleteDayLocal removes a day's local files. A day with nothing on
// Archive.org or a private destination loses its file rows and becomes
// 'deleted' (Retry renders it again); otherwise the rows stay, marked
// 'removed', and the day keeps its status. A file that never got to its
// Archive.org item loses the item, so it does not count as uploaded later.
func (s *Server) deleteDayLocal(ctx context.Context, op *manageOp, station int64, day string) error {
	files, err := s.dayFiles(ctx, station, day)
	if err != nil {
		return err
	}
	var copies int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily' AND station_id=? AND day=?
		AND status='verified'`, station, day).Scan(&copies); err != nil {
		return err
	}
	uploaded := copies > 0
	for _, f := range files {
		uploaded = uploaded || f.onArchiveOrg()
	}
	now := s.clock().Format(time.RFC3339Nano)
	// Mark first, so a crash between unlink and update is finished here.
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`DELETE FROM go_daily_share_tokens WHERE daily_file_id IN (SELECT id FROM go_daily_archive_files WHERE station_id=? AND day=?)`,
		`UPDATE go_daily_archive_files SET item_id=CASE WHEN status IN ('conflict','local') OR status IN ('failed','skipped') AND staged_at=''
			THEN '' ELSE item_id END,status='removing' WHERE station_id=? AND day=?
			AND status NOT IN ('removed','superseded','remote_deleting','remote_deleted')`,
	} {
		if _, err := tx.ExecContext(ctx, statement, station, day); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	op.Progress.Total = len(files)
	root := filepath.Join(s.Exports, "daily")
	for _, f := range files {
		path, err := archive.SafePath(root, f.path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			log.Printf("archive management %s: day file %s is outside the daily folder; not removed", op.ID, f.filename)
		default:
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			op.Progress.Bytes += f.size
		}
		op.Progress.Done++
	}
	tx, err = s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if uploaded {
		if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_files SET status='removed',updated_at=? WHERE station_id=? AND day=? AND status='removing'`,
			now, station, day); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='superseded',updated_at=? WHERE source_kind='daily'
			AND station_id=? AND day=? AND status NOT IN ('verified','deleted','superseded')`, now, station, day); err != nil {
			return err
		}
		for _, statement := range []string{
			`DELETE FROM go_daily_archive_files WHERE station_id=? AND day=?`,
			`DELETE FROM go_daily_archive_parts WHERE station_id=? AND day=?`,
			`DELETE FROM go_daily_archive_metadata WHERE station_id=? AND day=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, station, day); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='deleted',error='',updated_at=? WHERE station_id=? AND day=?`,
			now, station, day); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteDayRemote deletes the latest revision of every Archive.org file of
// the day and stops automatic updates of the item. The DELETEs go through
// the upload queue's pacing: one per pass, each after check_limit, within
// the slowdown backoff, the minimum interval, the item spacing and the daily
// file cap, and each counted as a write (go_archive_puts), so uploads wait
// for them too. A file is marked remote_deleting once its DELETE was
// accepted; the job stays pending between the files.
func (s *Server) deleteDayRemote(ctx context.Context, op *manageOp, manager ArchiveManager, station int64, day string) error {
	files, err := s.dayFiles(ctx, station, day)
	if err != nil {
		return err
	}
	now := s.clock().Format(time.RFC3339Nano)
	for _, statement := range []string{
		`UPDATE go_daily_archive_metadata SET status='held',error='The files were deleted on Archive.org',refresh_requested_at='',forced=0,
			updated_at=? WHERE station_id=? AND day=?`,
		`UPDATE go_daily_archive_days SET late_until='',updated_at=? WHERE station_id=? AND day=?`,
	} {
		if _, err := s.DB.ExecContext(ctx, statement, now, station, day); err != nil {
			return err
		}
	}
	latest := map[string]dayFileRow{}
	for _, f := range files {
		if f.onArchiveOrg() {
			latest[f.item+"/"+f.filename] = f
		}
	}
	keys := make([]string, 0, len(latest))
	for key := range latest {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	op.Progress.Total, op.Progress.Done = len(latest), 0
	for _, key := range keys {
		f := latest[key]
		if f.status == "remote_deleted" || f.status == "remote_deleting" {
			continue
		}
		at := s.clock()
		if paused, _ := s.archivePaused(ctx); paused {
			return retryIn(5 * time.Minute)
		}
		until, reason, err := s.archiveWriteWait(ctx, f.item, at)
		if err != nil {
			return err
		}
		if !until.IsZero() {
			s.setQueueState(until, reason)
			return retryIn(max(until.Sub(at), time.Second))
		}
		over, limitErr := s.Archive.CheckLimit(ctx, f.item)
		if until, _, blocked := s.noteCheckLimit(at, over, limitErr); blocked {
			s.setQueueState(until, "over_limit")
			return retryIn(max(until.Sub(at), time.Second))
		}
		if err := s.recordArchiveWrite(ctx, f.item, f.filename, at, 0); err != nil {
			return err
		}
		err = manager.DeleteFile(ctx, f.item, f.filename)
		var retry *internetarchive.RetryError
		switch {
		case errors.As(err, &retry):
			wait := uploadBackoff(1, retry.After)
			s.archiveState.mu.Lock()
			s.archiveState.slowUntil = at.Add(wait)
			s.archiveState.mu.Unlock()
			s.setQueueState(at.Add(wait), "slowdown_backoff")
			log.Printf("archive management %s: delete %s/%s: %v", op.ID, f.item, f.filename, err)
			return retryIn(wait)
		case errors.Is(err, internetarchive.ErrAuth):
			log.Printf("archive management %s: delete %s/%s: %v", op.ID, f.item, f.filename, err)
			if err := s.pauseArchiveQueue(context.WithoutCancel(ctx), "auth"); err != nil {
				return err
			}
			return failOp("Archive.org did not accept the deletion; use Retry later")
		case err != nil:
			log.Printf("archive management %s: delete %s/%s: %v", op.ID, f.item, f.filename, err)
			return failOp("Archive.org did not accept the deletion; use Retry later")
		}
		if _, err := s.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE go_daily_archive_files SET status='remote_deleting',updated_at=? WHERE id=?`,
			at.Format(time.RFC3339Nano), f.id); err != nil {
			return err
		}
	}
	// Share links of files deleted remotely would redirect to Archive.org.
	_, err = s.DB.ExecContext(ctx, `DELETE FROM go_daily_share_tokens WHERE daily_file_id IN
		(SELECT id FROM go_daily_archive_files WHERE station_id=? AND day=?)`, station, day)
	return err
}

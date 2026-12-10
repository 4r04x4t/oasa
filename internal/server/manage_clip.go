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
	"strings"
	"unicode"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
)

// renameExport serves POST /api/exports/{id}/rename: the title and the
// download name of a clip. The file on disk keeps its name.
func (s *Server) renameExport(w http.ResponseWriter, r *http.Request, user User) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/rename")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid export ID")
		return
	}
	var request struct {
		Title    *string `json:"title"`
		Filename *string `json:"filename"`
	}
	if decodeJSON(w, r, &request) != nil || (request.Title == nil && request.Filename == nil) {
		failure(w, http.StatusBadRequest, "Invalid clip name")
		return
	}
	ctx := r.Context()
	var title, filename, path, status string
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(title,''),COALESCE(output_filename,''),COALESCE(output_path,''),status
		FROM export_jobs WHERE id=?`, id).Scan(&title, &filename, &path, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status == "deleted" || status == "deleting") {
		failure(w, http.StatusNotFound, "Export not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The clip cannot be changed")
		return
	}
	if request.Title != nil {
		value := strings.TrimSpace(*request.Title)
		if len(value) > 256 || !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
			failure(w, http.StatusBadRequest, "The title is too long or contains invalid characters")
			return
		}
		title = value
	}
	if request.Filename != nil {
		value, ok := cleanDownloadName(*request.Filename, exportExtension(path))
		if !ok {
			failure(w, http.StatusBadRequest, "Invalid download file name")
			return
		}
		filename = value
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The clip cannot be changed")
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE export_jobs SET title=?,output_filename=? WHERE id=? AND status NOT IN ('deleting','deleted')`,
		title, filename, id)
	if err == nil {
		if n, _ := result.RowsAffected(); n != 1 {
			failure(w, http.StatusNotFound, "Export not found")
			return
		}
		kind, actor := actorOf(user)
		err = writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: "clip.rename", ObjectKind: "clip",
			ObjectID: id, Outcome: "completed", Details: map[string]any{"title": title, "filename": filename}})
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("clip rename: %v", err)
		failure(w, http.StatusInternalServerError, "The clip cannot be changed")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved", "title": title, "output_filename": filename})
}

// cleanDownloadName checks a download name (1..200 characters, no path
// separators, control characters or leading dot) and forces ext.
func cleanDownloadName(value, ext string) (string, bool) {
	value = strings.TrimSpace(value)
	if ext != "" && strings.EqualFold(filepath.Ext(value), ext) {
		value = strings.TrimSuffix(value, filepath.Ext(value))
	}
	n := utf8.RuneCountInString(value)
	if n < 1 || n > 200 || !utf8.ValidString(value) || strings.HasPrefix(value, ".") || strings.ContainsAny(value, `/\`) ||
		strings.ContainsFunc(value, unicode.IsControl) || strings.Contains(value, "..") {
		return "", false
	}
	return value + ext, true
}

// deleteExport serves POST /api/exports/{id}/delete. The clip row stays as
// a tombstone (status 'deleted'), so the publication history is kept.
func (s *Server) deleteExport(w http.ResponseWriter, r *http.Request, user User) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/delete")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid export ID")
		return
	}
	var request struct {
		Password string `json:"password"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	ctx := r.Context()
	if err := s.confirmPassword(ctx, user, request.Password); err != nil {
		confirmFailure(w, err)
		return
	}
	var status, path, title string
	var station, size int64
	err := s.DB.QueryRowContext(ctx, `SELECT status,COALESCE(output_path,''),COALESCE(title,''),station_id,COALESCE(file_size,0)
		FROM export_jobs WHERE id=?`, id).Scan(&status, &path, &title, &station, &size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status == "deleted" || status == "deleting") {
		failure(w, http.StatusNotFound, "Export not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The clip cannot be deleted")
		return
	}
	if message := s.clipDeleteBlocked(ctx, id, status, path); message != "" {
		failure(w, http.StatusConflict, message)
		return
	}
	opID, err := newOpID()
	if err != nil {
		failure(w, http.StatusInternalServerError, "The clip cannot be deleted")
		return
	}
	kind, actor := actorOf(user)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The clip cannot be deleted")
		return
	}
	defer tx.Rollback()
	claimed, err := claimClipDelete(ctx, tx, id)
	if err == nil && !claimed {
		failure(w, http.StatusConflict, "The clip is being made; try again when it has finished")
		return
	}
	if err == nil {
		params, _ := json.Marshal(clipParams{Previous: status})
		err = s.queueOp(ctx, tx, manageOp{ID: opID, Kind: "clip-delete", StationID: station, Target: id, Params: params, ActorKind: kind, Actor: actor},
			map[string]any{"title": title, "bytes": size})
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("clip delete: %v", err)
		failure(w, http.StatusInternalServerError, "The clip cannot be deleted")
		return
	}
	if _, done := s.runInline(ctx, opID); done {
		jsonResponse(w, http.StatusOK, map[string]string{"status": "deleted", "op_id": opID})
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "queued", "op_id": opID})
}

// clipDeleteBlocked returns why a clip cannot be deleted now, or "".
func (s *Server) clipDeleteBlocked(ctx context.Context, id, status, path string) string {
	if status == "running" {
		return "The clip is being made; try again when it has finished"
	}
	var uploading int
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_jobs WHERE export_id=? AND status IN ('pending','uploading','staged','uncertain')`,
		id).Scan(&uploading)
	if uploading > 0 {
		return "The clip is being uploaded to Archive.org; try again when it has finished"
	}
	var copying int
	_ = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='export' AND source_id=?
		AND status IN ('uploading','deleting')`, id).Scan(&copying)
	if copying > 0 {
		return "A copy of the clip is being uploaded or deleted; try again later"
	}
	if path != "" {
		if _, err := archive.SafePath(s.Exports, path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "The clip file is outside the exports directory and is not deleted"
		}
	}
	return ""
}

// claimClipDelete marks a clip as being deleted, atomically with respect
// to the export worker's claim, and removes its share links in the same
// transaction. A 'deleting' clip is neither served nor made.
func claimClipDelete(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE export_jobs SET status='deleting' WHERE id=? AND status IN ('completed','failed','pending')`, id)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM share_tokens WHERE export_id=?`, id)
	return err == nil, err
}

// clipParams remembers a clip's status before deletion, so a cancelled
// deletion restores it.
type clipParams struct {
	Previous string `json:"previous"`
}

// opClipDelete removes the clip file and finishes the tombstone.
func (s *Server) opClipDelete(ctx context.Context, op *manageOp) error {
	op.Progress.Total = 1
	if err := s.deleteClipFiles(ctx, op.Target); err != nil {
		return err
	}
	op.Progress.Done = 1
	s.requestIndexRebuild()
	return nil
}

// deleteClipFiles removes a clip marked 'deleting' and marks it 'deleted'.
// Repeating it is harmless.
func (s *Server) deleteClipFiles(ctx context.Context, id string) error {
	var status, path string
	err := s.DB.QueryRowContext(ctx, `SELECT status,COALESCE(output_path,'') FROM export_jobs WHERE id=?`, id).Scan(&status, &path)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status == "deleted" {
		return nil
	}
	if err != nil {
		return err
	}
	if status != "deleting" {
		return failOp("The clip is not marked for deletion")
	}
	if path != "" {
		safe, err := archive.SafePath(s.Exports, path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return failOp("The clip file is outside the exports directory and is not deleted")
		default:
			if err := os.Remove(safe); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{`DELETE FROM share_tokens WHERE export_id=?`, `DELETE FROM go_export_artifacts WHERE job_id=?`,
		`UPDATE export_jobs SET status='deleted',file_size=0 WHERE id=? AND status='deleting'`} {
		if _, err := tx.ExecContext(ctx, statement, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

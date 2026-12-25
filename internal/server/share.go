package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

var shareTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func randomID(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

// insertShare stores a share token for an export (table share_tokens) or a
// daily archive file (table go_daily_share_tokens). The table is chosen from
// a fixed list, never from input. Only the token's hash is stored.
func insertShare(ctx context.Context, exec sqlExecer, table, target string, ttl time.Duration, now time.Time) (id, token string, expires time.Time, err error) {
	var query string
	switch table {
	case "share_tokens":
		query = `INSERT INTO share_tokens(id,token_hash,export_id,expires_at,created_at) VALUES(?,?,?,?,?)`
	case "go_daily_share_tokens":
		query = `INSERT INTO go_daily_share_tokens(id,token_hash,daily_file_id,expires_at,created_at) VALUES(?,?,?,?,?)`
	default:
		return "", "", time.Time{}, errors.New("unknown share table")
	}
	if token, err = randomID(32); err != nil {
		return "", "", time.Time{}, err
	}
	if id, err = randomID(18); err != nil {
		return "", "", time.Time{}, err
	}
	now = now.UTC()
	expires = now.Add(ttl)
	hash := sha256.Sum256([]byte(token))
	if _, err = exec.ExecContext(ctx, query, id, hex.EncodeToString(hash[:]), target,
		expires.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		return "", "", time.Time{}, err
	}
	return id, token, expires, nil
}

// shareLength is how long a share link works that nobody chose a time for.
func (s *Server) shareLength() time.Duration { return orDefault(s.ShareLinkLength, 24*time.Hour) }

// shareTTL reads a share request's validity: 60 seconds to 7 days, or 0 or
// nothing for the time in the settings.
func (s *Server) shareTTL(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	var payload struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	err := decodeJSON(w, r, &payload)
	if err == nil && payload.TTLSeconds == 0 {
		return s.shareLength(), true
	}
	if err != nil || payload.TTLSeconds < 60 || payload.TTLSeconds > 7*24*3600 {
		failure(w, http.StatusBadRequest, "Validity must be between 60 seconds and 7 days")
		return 0, false
	}
	return time.Duration(payload.TTLSeconds) * time.Second, true
}

func (s *Server) createShare(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/share")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid export ID")
		return
	}
	ttl, ok := s.shareTTL(w, r)
	if !ok {
		return
	}
	var status string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT status FROM export_jobs WHERE id=?", id).Scan(&status); errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		failure(w, http.StatusNotFound, "Export not found")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be read")
		return
	}
	// No share link may point at a clip that is stored only at a
	// destination.
	if remote, err := s.exportNeedsRestore(r.Context(), s.DB, id); err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be read")
		return
	} else if remote {
		failure(w, http.StatusConflict, storedRemoteDetail)
		return
	}
	shareID, token, expires, err := insertShare(r.Context(), s.DB, "share_tokens", id, ttl, time.Now())
	if err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]string{"id": shareID, "path": "/share/" + token, "expires_at": expires.Format(time.RFC3339Nano)})
}

// createDayFileShare creates a share link for a daily archive file that is
// still on this server.
func (s *Server) createDayFileShare(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/daily-archive/files/"), "/share")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	ttl, ok := s.shareTTL(w, r)
	if !ok {
		return
	}
	var path string
	err := s.DB.QueryRowContext(r.Context(), `SELECT path FROM go_daily_archive_files WHERE id=? AND status!='removed'`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The daily archive cannot be read")
		return
	}
	if _, err := localDayFile(s.Exports, path); err != nil {
		failure(w, http.StatusNotFound, "File not found")
		return
	}
	shareID, token, expires, err := insertShare(r.Context(), s.DB, "go_daily_share_tokens", id, ttl, time.Now())
	if err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]string{"id": shareID, "path": "/share/" + token, "expires_at": expires.Format(time.RFC3339Nano)})
}

// localDayFile resolves a daily file's path under the daily directory and
// checks that it is a regular file.
func localDayFile(exports, path string) (string, error) {
	if exports == "" {
		return "", errors.New("no exports directory")
	}
	path, err := archive.SafePath(filepath.Join(exports, "daily"), path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	return path, nil
}

func (s *Server) sharedDownload(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/share/")
	if !shareTokenPattern.MatchString(token) {
		http.NotFound(w, r)
		return
	}
	sum := sha256.Sum256([]byte(token))
	hash := hex.EncodeToString(sum[:])
	live := func(expiresText string) bool {
		expires, err := time.Parse(time.RFC3339Nano, expiresText)
		return err == nil && time.Now().Before(expires)
	}
	var id, expiresText string
	err := s.DB.QueryRowContext(r.Context(), "SELECT export_id,expires_at FROM share_tokens WHERE token_hash=?", hash).Scan(&id, &expiresText)
	if err == nil {
		if !live(expiresText) {
			http.NotFound(w, r)
			return
		}
		s.serveExport(w, r, id)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusInternalServerError, "The share cannot be read")
		return
	}
	var status, item, filename, dayStatus string
	err = s.DB.QueryRowContext(r.Context(), `SELECT t.daily_file_id,t.expires_at,f.status,f.item_id,f.filename,COALESCE(d.status,'')
		FROM go_daily_share_tokens t JOIN go_daily_archive_files f ON f.id=t.daily_file_id
		LEFT JOIN go_daily_archive_days d ON d.station_id=f.station_id AND d.day=f.day
		WHERE t.token_hash=?`, hash).Scan(&id, &expiresText, &status, &item, &filename, &dayStatus)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !live(expiresText) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be read")
		return
	}
	if status == "removed" {
		// Files are removed locally only after Archive.org verified them.
		if item == "" || dayStatus != "verified" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, archiveDownloadURL(item, filename), http.StatusFound)
		return
	}
	s.serveDayFile(w, r, id)
}

// listShares lists the share links that still work, newest first, whichever
// interface made them. The links themselves are unknown: only the hashes of
// their tokens are stored, and those are not returned either.
func (s *Server) listShares(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT t.id,'clip',e.id,COALESCE(NULLIF(e.title,''),NULLIF(e.output_filename,''),e.id),t.created_at,t.expires_at
		FROM share_tokens t JOIN export_jobs e ON e.id=t.export_id
		UNION ALL SELECT t.id,'daily',f.id,f.filename,t.created_at,t.expires_at
		FROM go_daily_share_tokens t JOIN go_daily_archive_files f ON f.id=t.daily_file_id ORDER BY 5 DESC`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be read")
		return
	}
	defer rows.Close()
	list := []map[string]string{}
	for rows.Next() {
		var id, kind, target, name, created, expiresText string
		if err := rows.Scan(&id, &kind, &target, &name, &created, &expiresText); err != nil {
			failure(w, http.StatusInternalServerError, "The share cannot be read")
			return
		}
		if expires, err := time.Parse(time.RFC3339Nano, expiresText); err != nil || !time.Now().Before(expires) {
			continue
		}
		list = append(list, map[string]string{"id": id, "kind": kind, "target": target, "name": name,
			"created_at": created, "expires_at": expiresText})
	}
	if rows.Err() != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"shares": list})
}

func (s *Server) revokeShare(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/shares/")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid share")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be revoked")
		return
	}
	defer tx.Rollback()
	var count int64
	for _, query := range []string{"DELETE FROM share_tokens WHERE id=?", "DELETE FROM go_daily_share_tokens WHERE id=?"} {
		result, err := tx.ExecContext(r.Context(), query, id)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The share cannot be revoked")
			return
		}
		n, err := result.RowsAffected()
		if err != nil {
			failure(w, http.StatusInternalServerError, "The share cannot be revoked")
			return
		}
		count += n
	}
	if count == 0 {
		http.NotFound(w, r)
		return
	}
	if err := tx.Commit(); err != nil {
		failure(w, http.StatusInternalServerError, "The share cannot be revoked")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "revoked"})
}

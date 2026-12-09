package server

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var shareTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func randomID(bytes int) (string, error) {
	value := make([]byte, bytes)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func (s *Server) createShare(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/share")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Érvénytelen exportazonosító")
		return
	}
	var payload struct {
		TTLSeconds int `json:"ttl_seconds"`
	}
	if err := decodeJSON(w, r, &payload); err != nil || payload.TTLSeconds < 60 || payload.TTLSeconds > 7*24*3600 {
		failure(w, http.StatusBadRequest, "Az érvényesség 60 másodperc és 7 nap között lehet")
		return
	}
	var status string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT status FROM export_jobs WHERE id=?", id).Scan(&status); errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		failure(w, http.StatusNotFound, "Az export nem található")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "Az export nem olvasható")
		return
	}
	token, err := randomID(32)
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem hozható létre")
		return
	}
	shareID, err := randomID(18)
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem hozható létre")
		return
	}
	now := time.Now().UTC()
	expires := now.Add(time.Duration(payload.TTLSeconds) * time.Second)
	hash := sha256.Sum256([]byte(token))
	_, err = s.DB.ExecContext(r.Context(), `INSERT INTO share_tokens (id,token_hash,export_id,expires_at,created_at)
		VALUES (?,?,?,?,?)`, shareID, hex.EncodeToString(hash[:]), id, expires.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem menthető")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]string{"id": shareID, "path": "/share/" + token, "expires_at": expires.Format(time.RFC3339Nano)})
}

func (s *Server) sharedDownload(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/share/")
	if !shareTokenPattern.MatchString(token) {
		http.NotFound(w, r)
		return
	}
	hash := sha256.Sum256([]byte(token))
	var id, expiresText string
	err := s.DB.QueryRowContext(r.Context(), "SELECT export_id,expires_at FROM share_tokens WHERE token_hash=?", hex.EncodeToString(hash[:])).Scan(&id, &expiresText)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem olvasható")
		return
	}
	expires, err := time.Parse(time.RFC3339Nano, expiresText)
	if err != nil || !time.Now().Before(expires) {
		http.NotFound(w, r)
		return
	}
	s.serveExport(w, r, id)
}

func (s *Server) revokeShare(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/shares/")
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Érvénytelen megosztás")
		return
	}
	result, err := s.DB.ExecContext(r.Context(), "DELETE FROM share_tokens WHERE id=?", id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem vonható vissza")
		return
	}
	count, err := result.RowsAffected()
	if err != nil {
		failure(w, http.StatusInternalServerError, "A megosztás nem vonható vissza")
		return
	}
	if count == 0 {
		http.NotFound(w, r)
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "revoked"})
}

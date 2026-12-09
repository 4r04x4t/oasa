package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
)

func (s *Server) changeCredentials(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		CurrentPassword string `json:"current_password"`
		NewIdentifier   string `json:"new_identifier"`
		NewPassword     string `json:"new_password"`
	}
	if decodeJSON(w, r, &request) != nil || len(request.CurrentPassword) > 1024 || len(request.NewPassword) > 1024 {
		failure(w, http.StatusBadRequest, "Érvénytelen hitelesítési adatok")
		return
	}
	request.NewIdentifier = strings.TrimSpace(request.NewIdentifier)
	if utf8.RuneCountInString(request.NewIdentifier) != 16 || strings.IndexFunc(request.NewIdentifier, unicode.IsControl) >= 0 ||
		len(request.NewPassword) < 12 || request.NewPassword == request.CurrentPassword {
		failure(w, http.StatusBadRequest, "Az új azonosító vagy jelszó érvénytelen")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	var oldHash, oldSalt string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT password_hash,salt FROM users WHERE id=?", user.ID).Scan(&oldHash, &oldSalt); err != nil {
		failure(w, http.StatusInternalServerError, "A hitelesítési adatok nem olvashatók")
		return
	}
	actual, err := passwordHash(request.CurrentPassword, oldSalt)
	if err != nil {
		failure(w, http.StatusInternalServerError, "A jelszó nem ellenőrizhető")
		return
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(oldHash)) != 1 {
		failure(w, http.StatusUnauthorized, "Hibás jelenlegi jelszó")
		return
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		failure(w, http.StatusInternalServerError, "A jelszó nem módosítható")
		return
	}
	salt := hex.EncodeToString(saltBytes)
	hash, err := passwordHash(request.NewPassword, salt)
	if err != nil {
		failure(w, http.StatusInternalServerError, "A jelszó nem módosítható")
		return
	}
	result, err := s.DB.ExecContext(r.Context(), `UPDATE users SET identifier=?,password_hash=?,salt=?
		WHERE id=? AND password_hash=? AND salt=?`, request.NewIdentifier, hash, salt, user.ID, oldHash, oldSalt)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "Az azonosító már használatban van")
		} else {
			failure(w, http.StatusInternalServerError, "A hitelesítési adatok nem módosíthatók")
		}
		return
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		failure(w, http.StatusConflict, "A hitelesítési adatok időközben megváltoztak")
		return
	}
	s.mu.Lock()
	for token, session := range s.sessions {
		if session.user.ID == user.ID {
			delete(s.sessions, token)
		}
	}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	jsonResponse(w, http.StatusOK, map[string]string{"status": "changed"})
}

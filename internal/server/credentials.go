package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log"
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
		failure(w, http.StatusBadRequest, "Invalid credentials")
		return
	}
	request.NewIdentifier = strings.TrimSpace(request.NewIdentifier)
	if utf8.RuneCountInString(request.NewIdentifier) != 16 || strings.IndexFunc(request.NewIdentifier, unicode.IsControl) >= 0 ||
		len(request.NewPassword) < 12 || request.NewPassword == request.CurrentPassword {
		failure(w, http.StatusBadRequest, "The new identifier or password is invalid")
		return
	}
	if user.Role != "admin" && request.NewIdentifier != user.Identifier {
		// oasa remove-user finds the user by the identifier given with add-user.
		failure(w, http.StatusForbidden, "Only an administrator can change an identifier; you can change your password")
		return
	}
	// The current password is checked with the same failure counting as
	// every other password confirmation: five wrong attempts in a minute
	// lock the check for that user. A wrong password stays 401 here.
	if err := s.confirmPassword(r.Context(), user, request.CurrentPassword); err != nil {
		if errors.Is(err, errConfirmWrong) {
			failure(w, http.StatusUnauthorized, errConfirmWrong.Error())
			return
		}
		confirmFailure(w, err)
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	var oldHash, oldSalt string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT password_hash,salt FROM users WHERE id=?", user.ID).Scan(&oldHash, &oldSalt); err != nil {
		failure(w, http.StatusInternalServerError, "The credentials cannot be read")
		return
	}
	// The password was confirmed outside the lock; the UPDATE below is
	// conditional on the hash and salt read here, so a change in between
	// is refused rather than overwritten.
	actual, err := passwordHash(request.CurrentPassword, oldSalt)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The password cannot be verified")
		return
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(oldHash)) != 1 {
		failure(w, http.StatusConflict, "The credentials changed in the meantime")
		return
	}
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		failure(w, http.StatusInternalServerError, "The password cannot be changed")
		return
	}
	salt := hex.EncodeToString(saltBytes)
	hash, err := passwordHash(request.NewPassword, salt)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The password cannot be changed")
		return
	}
	result, err := s.DB.ExecContext(r.Context(), `UPDATE users SET identifier=?,password_hash=?,salt=?
		WHERE id=? AND password_hash=? AND salt=?`, request.NewIdentifier, hash, salt, user.ID, oldHash, oldSalt)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "The identifier is already in use")
		} else {
			failure(w, http.StatusInternalServerError, "The credentials cannot be changed")
		}
		return
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		failure(w, http.StatusConflict, "The credentials changed in the meantime")
		return
	}
	s.mu.Lock()
	for token, session := range s.sessions {
		if session.user.ID == user.ID {
			delete(s.sessions, token)
		}
	}
	s.mu.Unlock()
	kind, actor := actorOf(user)
	if err := writeAudit(r.Context(), s.DB, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: "user.credentials", ObjectKind: "user",
		ObjectID: request.NewIdentifier, Outcome: "completed"}); err != nil {
		log.Printf("audit log: %v", err)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	jsonResponse(w, http.StatusOK, map[string]string{"status": "changed"})
}

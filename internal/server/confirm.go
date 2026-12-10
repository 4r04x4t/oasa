package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

var (
	errConfirmWrong   = errors.New("Wrong current password")
	errConfirmLimited = errors.New("Too many failed password attempts; try again later")
)

// confirmPassword checks the current password of user before a destructive
// action. It does not change last_login, and after OASA_LOGIN_RATE (default
// 5) failures in a minute it refuses further attempts for that user until the
// minute has passed. The password is never logged or stored.
func (s *Server) confirmPassword(ctx context.Context, user User, password string) error {
	key := "confirm:" + strconv.FormatInt(user.ID, 10)
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.loginFailures == nil {
		s.loginFailures = make(map[string]loginFailure)
	}
	now := time.Now()
	failed := s.loginFailures[key]
	if !now.Before(failed.until) {
		failed = loginFailure{}
		delete(s.loginFailures, key)
	}
	if failed.count >= s.loginLimit() {
		s.Limits.Login().Note()
		return confirmLimitedError{until: failed.until}
	}
	fail := func() error {
		if failed.count == 0 {
			failed.until = now.Add(time.Minute)
		}
		failed.count++
		s.loginFailures[key] = failed
		return errConfirmWrong
	}
	if len(password) < 1 || len(password) > 1024 {
		return fail()
	}
	var hash, salt string
	err := s.DB.QueryRowContext(ctx, `SELECT u.password_hash,u.salt FROM users u JOIN go_approved_users a ON a.user_id=u.id
		WHERE u.id=?`, user.ID).Scan(&hash, &salt)
	if errors.Is(err, sql.ErrNoRows) {
		// Still run the KDF so the timing does not reveal the account state.
		if _, err := passwordHash(password, "00000000000000000000000000000000"); err != nil {
			return err
		}
		return fail()
	}
	if err != nil {
		return err
	}
	actual, err := passwordHash(password, salt)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(hash)) != 1 {
		return fail()
	}
	delete(s.loginFailures, key)
	return nil
}

// confirmFailure answers a failed confirmPassword.
func confirmFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errConfirmLimited):
		var limited confirmLimitedError
		if errors.As(err, &limited) {
			w.Header().Set("Retry-After", strconv.Itoa(limits.RetryAfterSeconds(time.Until(limited.until))))
		} else {
			w.Header().Set("Retry-After", "60")
		}
		failure(w, http.StatusTooManyRequests, errConfirmLimited.Error())
	case errors.Is(err, errConfirmWrong):
		failure(w, http.StatusForbidden, errConfirmWrong.Error())
	default:
		failure(w, http.StatusInternalServerError, "The password cannot be verified")
	}
}

// confirmLimitedError is errConfirmLimited with the time the attempts are
// allowed again, for the Retry-After header.
type confirmLimitedError struct{ until time.Time }

func (confirmLimitedError) Error() string { return errConfirmLimited.Error() }

func (confirmLimitedError) Unwrap() error { return errConfirmLimited }

// requireConfirmation checks password for user before a protected change
// and answers the request when it fails: an empty password gets message
// with 403, a wrong or rate-limited one the confirmFailure answer. It
// reports whether the handler may continue.
func (s *Server) requireConfirmation(w http.ResponseWriter, r *http.Request, user User, password, message string) bool {
	if password == "" {
		failure(w, http.StatusForbidden, message)
		return false
	}
	if err := s.confirmPassword(r.Context(), user, password); err != nil {
		confirmFailure(w, err)
		return false
	}
	return true
}

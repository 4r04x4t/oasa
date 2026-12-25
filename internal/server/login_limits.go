package server

import (
	"strings"
	"time"
)

// maxLoginFailureKeys bounds the failed-login map (IP addresses, login
// identifiers and password confirmations together). Once it is full, logins
// from addresses it does not hold are refused until entries expire, a
// minute after their first failure; this keeps memory bounded under a
// distributed attack and is deliberately fixed.
const maxLoginFailureKeys = 2048

// maxSessionsPerUser is how many logins one account holds at a time.
const maxSessionsPerUser = 20

// loginKeys are the failed-login counters a login attempt is checked
// against: the client's IP address and, when given, the login identifier,
// so guesses for one account spread over many addresses are limited too.
func loginKeys(host, identifier string) []string {
	keys := []string{host}
	if id := strings.ToLower(strings.TrimSpace(identifier)); id != "" {
		keys = append(keys, "id:"+id)
	}
	return keys
}

// loginLimited reports whether any of keys has reached OASA_LOGIN_RATE, and
// until when. s.authMu must be held.
func (s *Server) loginLimited(keys []string) (time.Time, bool) {
	var until time.Time
	limited := false
	for _, key := range keys {
		if f := s.loginFailures[key]; f.count >= s.loginLimit() {
			limited = true
			if f.until.After(until) {
				until = f.until
			}
		}
	}
	return until, limited
}

// noteLoginFailure counts a failed login for each key. s.authMu must be
// held.
func (s *Server) noteLoginFailure(keys []string, now time.Time) {
	for _, key := range keys {
		failures, ok := s.loginFailures[key]
		if !ok && len(s.loginFailures) >= maxLoginFailureKeys {
			continue
		}
		if failures.count == 0 {
			failures.until = now.Add(time.Minute)
		}
		failures.count++
		s.loginFailures[key] = failures
	}
}

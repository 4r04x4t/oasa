package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/limits"
)

// Guesses for one account spread over many addresses are limited too, and
// the refusal carries Retry-After.
func TestLoginLimitedPerIdentifierAcrossAddresses(t *testing.T) {
	ctx := context.Background()
	s := limitedServer(t, func(c *limits.Config) { c.LoginRate = 3 })
	if err := Bootstrap(ctx, s.DB, "TEST-IDENTITY-03", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	login := func(identifier, password, addr string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/auth/login",
			strings.NewReader(`{"identifier":"`+identifier+`","password":"`+password+`"}`))
		r.RemoteAddr = addr
		r.Header.Set("Origin", "http://example.test")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	for i, addr := range []string{"198.51.100.1:1", "198.51.100.2:1", "198.51.100.3:1"} {
		if w := login("test-identity-03", "wrong", addr); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if seconds := retryAfter(t, login(" TEST-IDENTITY-03 ", "test-passphrase-long", "198.51.100.4:1")); seconds > 60 {
		t.Fatalf("Retry-After %d", seconds)
	}
	// Another identifier from a fresh address is not affected.
	if w := login("someone-else", "wrong", "198.51.100.5:1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("other identifier: %d", w.Code)
	}
}

// A refused password confirmation answers 429 with Retry-After.
func TestConfirmLimitedHasRetryAfter(t *testing.T) {
	s, _ := epgServer(t)
	admin := s.sessions["admin"].user
	ctx := context.Background()
	var err error
	for i := 0; i < 6; i++ {
		err = s.confirmPassword(ctx, admin, "wrong")
	}
	w := httptest.NewRecorder()
	confirmFailure(w, err)
	if seconds := retryAfter(t, w); seconds > 60 {
		t.Fatalf("Retry-After %d", seconds)
	}
}

// Behind the hybrid frontend the worker sees each visitor's own address,
// and a client cannot set that address itself.
func TestFrontendForwardsClientAddress(t *testing.T) {
	const secret = "test-backend-secret-123456789012345"
	seen := make(chan string, 2)
	worker, err := BackendHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(clientAddressHeader) != "" {
			t.Error("client address header reached the application")
		}
		seen <- clientIP(r)
	}), secret)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewTLSServer(worker)
	defer backend.Close()
	proxy, err := NewFrontendProxy(backend.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	proxy.Transport = backend.Client().Transport
	r := httptest.NewRequest(http.MethodGet, "http://example.test/share/abc", nil)
	r.RemoteAddr = "203.0.113.7:5555"
	r.Header.Set(clientAddressHeader, "192.0.2.99")
	proxy.ServeHTTP(httptest.NewRecorder(), r)
	if got := <-seen; got != "203.0.113.7" {
		t.Fatalf("worker saw %q", got)
	}
	// Without the backend secret the header is never trusted.
	direct := httptest.NewRequest(http.MethodGet, "http://example.test/share/abc", nil)
	direct.RemoteAddr = "203.0.113.8:1"
	direct.Header.Set(clientAddressHeader, "192.0.2.99")
	w := httptest.NewRecorder()
	worker.ServeHTTP(w, direct)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated request: %d", w.Code)
	}
}

// The shared-link limit and the bot command limit are off by default, as
// before they existed.
func TestNewPublicLimitsOffByDefault(t *testing.T) {
	s := limitedServer(t, func(*limits.Config) {})
	for i := 0; i < 40; i++ {
		if w := limitCall(s, http.MethodGet, "/share/abc", "192.0.2.1:1000"); w.Code == http.StatusTooManyRequests {
			t.Fatalf("share request %d limited by default", i)
		}
	}
	if s.Limits.Telegram().Enabled() {
		t.Fatal("bot command limit on by default")
	}
}

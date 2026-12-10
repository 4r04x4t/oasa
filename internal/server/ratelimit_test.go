package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoginThrottlesFailedAttempts(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	call := func(password, addr string) int {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/auth/login",
			strings.NewReader(`{"identifier":"TEST-IDENTITY-01","password":"`+password+`"}`))
		r.RemoteAddr = addr
		r.Header.Set("Origin", "http://example.test")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 5; i++ {
		if got := call("wrong", "127.0.0.1:1234"); got != http.StatusUnauthorized {
			t.Fatalf("failed attempt %d=%d", i, got)
		}
	}
	if got := call("test-passphrase-long", "127.0.0.1:1234"); got != http.StatusTooManyRequests {
		t.Fatalf("unthrottled login=%d", got)
	}
	// The account itself is limited too (OASA_LOGIN_RATE counts per IP
	// address and per identifier), so another address waits as well.
	if got := call("test-passphrase-long", "127.0.0.2:1234"); got != http.StatusTooManyRequests {
		t.Fatalf("identifier not limited from another address=%d", got)
	}
	s.loginFailures["id:test-identity-01"] = loginFailure{count: 5, until: time.Now().Add(-time.Second)}
	if got := call("test-passphrase-long", "127.0.0.2:1234"); got != http.StatusOK {
		t.Fatalf("other client blocked=%d", got)
	}
	s.loginFailures["127.0.0.1"] = loginFailure{count: 5, until: time.Now().Add(-time.Second)}
	if got := call("test-passphrase-long", "127.0.0.1:1234"); got != http.StatusOK {
		t.Fatalf("expired throttle=%d", got)
	}
}

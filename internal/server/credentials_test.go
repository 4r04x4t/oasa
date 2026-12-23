package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCredentialChangeRevokesOtherSessions(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	call := func(path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://example.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://example.test")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	oldLogin := `{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`
	first := call("/api/auth/login", oldLogin, nil)
	second := call("/api/auth/login", oldLogin, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatal("login failed")
	}
	firstCookie, secondCookie := first.Result().Cookies()[0], second.Result().Cookies()[0]
	bad := `{"current_password":"wrong","new_identifier":"NEW-IDENTITY--01","new_password":"new-passphrase-long"}`
	if w := call("/api/auth/credentials", bad, firstCookie); w.Code != http.StatusUnauthorized {
		t.Fatalf("incorrect old password=%d", w.Code)
	}
	change := strings.Replace(bad, `"wrong"`, `"test-passphrase-long"`, 1)
	if w := call("/api/auth/credentials", change, firstCookie); w.Code != http.StatusOK {
		t.Fatalf("credential change=%d %s", w.Code, w.Body)
	}
	for _, cookie := range []*http.Cookie{firstCookie, secondCookie} {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/auth/me", nil)
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("stale session=%d", w.Code)
		}
	}
	if w := call("/api/auth/login", oldLogin, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("old credentials=%d", w.Code)
	}
	newLogin := `{"identifier":"NEW-IDENTITY--01","password":"new-passphrase-long"}`
	if w := call("/api/auth/login", newLogin, nil); w.Code != http.StatusOK {
		t.Fatalf("new credentials=%d", w.Code)
	}
}

// A user added with oasa add-user changes the password in the interface. The
// administrator can still take the login back with the identifier given then,
// and the audit log shows the change.
func TestRemoveUserAfterAChangeOfTheLoginDetails(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(ctx, db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if err := AddViewer(ctx, db, "TEST-LISTENER-01", "listener-passphrase"); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	login := func(password string) *httptest.ResponseRecorder {
		return rawCall(s, http.MethodPost, "/api/auth/login", `{"identifier":"TEST-LISTENER-01","password":"`+password+`"}`, "")
	}
	token := login("listener-passphrase").Result().Cookies()[0].Value
	change := `{"current_password":"listener-passphrase","new_identifier":"LISTENER-CHOSEN1","new_password":"another-passphrase"}`
	if w := rawCall(s, http.MethodPost, "/api/auth/credentials", change, token); w.Code != http.StatusForbidden {
		t.Errorf("another identifier: %d %s", w.Code, w.Body)
	}
	change = strings.Replace(change, "LISTENER-CHOSEN1", "TEST-LISTENER-01", 1)
	if w := rawCall(s, http.MethodPost, "/api/auth/credentials", change, token); w.Code != http.StatusOK {
		t.Fatalf("another password: %d %s", w.Code, w.Body)
	}
	if n := count(t, s, `SELECT count(*) FROM go_audit_log WHERE action='user.credentials' AND actor='TEST-LISTENER-01' AND object_id='TEST-LISTENER-01'`); n != 1 {
		t.Errorf("%d audit entries of the change", n)
	}
	if w := login("another-passphrase"); w.Code != http.StatusOK {
		t.Fatalf("login with the new password: %d", w.Code)
	}
	if err := RemoveUser(ctx, db, "TEST-LISTENER-01"); err != nil {
		t.Fatal(err)
	}
	if w := login("another-passphrase"); w.Code != http.StatusUnauthorized {
		t.Errorf("login after the removal: %d", w.Code)
	}
}

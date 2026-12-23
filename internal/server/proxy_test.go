package server

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFrontendProxyKeepsWorkerAuthenticationAndSessions(t *testing.T) {
	const secret = "test-backend-secret-123456789012345"
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	app := New(db, "", "", true)
	worker, err := BackendHandler(app, secret)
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
	frontend := httptest.NewTLSServer(proxy)
	defer frontend.Close()
	client := frontend.Client()
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Get(frontend.URL + "/api/stations")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous station access=%d", response.StatusCode)
	}
	login, err := http.NewRequest(http.MethodPost, frontend.URL+"/api/auth/login",
		strings.NewReader(`{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`))
	if err != nil {
		t.Fatal(err)
	}
	login.Header.Set("Origin", frontend.URL)
	login.Header.Set(backendSecretHeader, "spoofed")
	response, err = client.Do(login)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("login=%d", response.StatusCode)
	}
	response, err = client.Get(frontend.URL + "/api/stations")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authenticated station access=%d", response.StatusCode)
	}
	response, err = backend.Client().Get(backend.URL + "/api/stations")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("untrusted direct worker access=%d", response.StatusCode)
	}
	if _, err := NewFrontendProxy("http://example.test/", secret); err == nil {
		t.Fatal("plaintext backend accepted")
	}
}

func TestFrontendAcceptsPlainHTTPOnlyOnLoopback(t *testing.T) {
	secret := strings.Repeat("s", 40)
	for endpoint, ok := range map[string]bool{
		"https://worker.example": true, "http://127.0.0.1:8000": true, "http://localhost:8000": true, "http://[::1]:8000": true,
		"http://worker.example": false, "http://10.0.0.5:8000": false, "ftp://127.0.0.1": false,
	} {
		if _, err := NewFrontendProxy(endpoint, secret); (err == nil) != ok {
			t.Errorf("%s: accepted=%v", endpoint, err == nil)
		}
	}
}

// A handler beside BackendHandler also serves direct requests: only the
// frontend gets the mark that makes it pass the answer on, and the handler
// never sees the backend secret.
func TestConfirmBackendMarksOnlyTheFrontend(t *testing.T) {
	secret := strings.Repeat("s", 40)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(backendSecretHeader) != "" {
			t.Error("the backend secret reached the handler")
		}
		w.WriteHeader(http.StatusAccepted)
	})
	for name, test := range map[string]struct{ configured, sent, mark string }{
		"frontend": {secret, secret, "1"}, "direct": {secret, "", ""}, "wrong secret": {secret, strings.Repeat("x", 40), ""},
		"no backend secret configured": {"", "", ""},
	} {
		r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", nil)
		if test.sent != "" {
			r.Header.Set(backendSecretHeader, test.sent)
		}
		w := httptest.NewRecorder()
		ConfirmBackend(next, test.configured).ServeHTTP(w, r)
		if mark := w.Header().Get("X-Oasa-Backend-Authenticated"); w.Code != http.StatusAccepted || mark != test.mark {
			t.Errorf("%s: %d, mark %q", name, w.Code, mark)
		}
	}
}

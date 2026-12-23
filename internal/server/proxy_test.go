package server

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

// The frontend must wait at least as long as the slowest handler that
// answers only when it is done: a programme source test (epgXMLTVTimeout)
// and a stream finder search (up to finderWait for a slot, then 60 s).
func TestFrontendProxyOutlastsTheSlowestHandlers(t *testing.T) {
	proxy, err := NewFrontendProxy("https://worker.example", strings.Repeat("s", 40))
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := proxy.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport %T", proxy.Transport)
	}
	limit := transport.ResponseHeaderTimeout
	for name, handler := range map[string]time.Duration{
		"programme source test": epgXMLTVTimeout,
		"stream finder":         finderWait + 60*time.Second,
		"destination test":      60 * time.Second,
	} {
		if limit != 0 && limit <= handler {
			t.Errorf("the frontend gives up after %s, but the %s may take %s", limit, name, handler)
		}
	}
}

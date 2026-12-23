package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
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

// oasa-frontend speaks plain HTTP, so a TLS terminator (Caddy, Cloud Run,
// App Platform) always sits in front of it. With that terminator named in
// OASA_FRONTEND_TRUSTED_PROXIES, the worker must count each visitor's own
// address, so a stranger's failed logins do not lock the administrator out.
func TestFrontendCountsVisitorsBehindTrustedTLSTerminator(t *testing.T) {
	const secret = "test-backend-secret-123456789012345"
	t.Setenv("OASA_FRONTEND_TRUSTED_PROXIES", "127.0.0.0/8,::1/128")
	s, _ := settingsServer(t)
	s.Secure = true
	var seen string
	worker, err := BackendHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = clientIP(r)
		s.ServeHTTP(w, r)
	}), secret)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(worker)
	defer backend.Close()
	proxy, err := NewFrontendProxy(backend.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	frontend := httptest.NewServer(proxy)
	defer frontend.Close()
	target, err := url.Parse(frontend.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The terminator appends the visitor's address to X-Forwarded-For, as
	// cloud load balancers do, and keeps what the visitor sent before it.
	terminator := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) {
		r.SetURL(target)
		r.Out.Host = r.In.Host
		r.Out.Header["X-Forwarded-For"] = r.In.Header["X-Forwarded-For"]
		r.SetXForwarded()
	}}
	login := func(ip, forged, id, password string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://oasa.example/api/auth/login",
			strings.NewReader(fmt.Sprintf(`{"identifier":%q,"password":%q}`, id, password)))
		r.RemoteAddr = ip + ":4000"
		r.Header.Set("Origin", "https://oasa.example")
		if forged != "" {
			r.Header.Set("X-Forwarded-For", forged)
		}
		w := httptest.NewRecorder()
		terminator.ServeHTTP(w, r)
		return w
	}
	for i := 0; i < 5; i++ {
		// A forged address in front of the real one must not be believed.
		if w := login("198.51.100.7", fmt.Sprintf("192.0.2.%d", i+1), fmt.Sprintf("nobody-%d", i), "x"); w.Code != http.StatusUnauthorized {
			t.Fatalf("stranger %d: %d %s", i, w.Code, w.Body)
		}
		if seen != "198.51.100.7" {
			t.Errorf("stranger's request counted for %q, want 198.51.100.7", seen)
		}
	}
	if w := login("203.0.113.5", "", "settingsadmin001", "correct-horse-battery"); w.Code != http.StatusOK {
		t.Errorf("the administrator, on another address (counted as %q), was refused: %d %s", seen, w.Code, w.Body)
	}
	if w := login("198.51.100.7", "", "nobody-6", "x"); w.Code != http.StatusTooManyRequests {
		t.Errorf("the stranger is no longer limited: %d", w.Code)
	}
}

// Only the proxies named in OASA_FRONTEND_TRUSTED_PROXIES are believed, hop by
// hop from the right; the rest of X-Forwarded-For may come from the visitor.
func TestFrontendBelievesForwardedAddressOnlyFromTrustedProxies(t *testing.T) {
	const secret = "test-backend-secret-123456789012345"
	seen := ""
	worker, err := BackendHandler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = clientIP(r) }), secret)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(worker)
	defer backend.Close()
	for _, test := range []struct {
		name, trusted, peer string
		forwarded           []string
		want                string
	}{
		{"not configured", "", "10.0.0.1", []string{"198.51.100.7"}, "10.0.0.1"},
		{"another peer", "10.0.0.1", "203.0.113.7", []string{"198.51.100.7"}, "203.0.113.7"},
		{"single address", "10.0.0.1", "10.0.0.1", []string{"192.0.2.1, 198.51.100.7"}, "198.51.100.7"},
		{"two proxies, two headers", "10.0.0.0/8, 2001:db8::/32", "10.0.0.1", []string{"192.0.2.1, 198.51.100.7", "2001:db8::5"}, "198.51.100.7"},
		{"IPv4 as IPv6", "10.0.0.1", "::ffff:10.0.0.1", []string{"198.51.100.7"}, "198.51.100.7"},
		{"no header", "10.0.0.1", "10.0.0.1", nil, "10.0.0.1"},
		{"not an address", "10.0.0.1", "10.0.0.1", []string{"192.0.2.1, unknown"}, "10.0.0.1"},
	} {
		t.Setenv("OASA_FRONTEND_TRUSTED_PROXIES", test.trusted)
		proxy, err := NewFrontendProxy(backend.URL, secret)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		r := httptest.NewRequest(http.MethodGet, "https://oasa.example/share/abc", nil)
		r.RemoteAddr = net.JoinHostPort(test.peer, "4000")
		r.Header["X-Forwarded-For"] = test.forwarded
		proxy.ServeHTTP(httptest.NewRecorder(), r)
		if seen != test.want {
			t.Errorf("%s: the worker counts %q, want %s", test.name, seen, test.want)
		}
	}
	for _, invalid := range []string{"proxy.example", "10.0.0.0/33", "10.0.0.1;10.0.0.2"} {
		t.Setenv("OASA_FRONTEND_TRUSTED_PROXIES", invalid)
		if _, err := NewFrontendProxy(backend.URL, secret); err == nil {
			t.Errorf("accepted the trusted proxies %q", invalid)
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

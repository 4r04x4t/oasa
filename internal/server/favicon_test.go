package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The favicon is public like the page: the browser asks for /favicon.ico
// before login, which must not answer 401. The page also links the icon.
func TestFaviconIsServedWithoutLogin(t *testing.T) {
	s := New(nil, "", "", false)
	for _, path := range []string{"/favicon.ico", "/assets/favicon.svg"} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(w.Body.String(), "<svg") {
			t.Fatalf("%s: %d %q", path, w.Code, w.Header().Get("Content-Type"))
		}
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.test/", nil))
	if !strings.Contains(w.Body.String(), `<link rel="icon" href="/assets/favicon.svg" type="image/svg+xml">`) {
		t.Fatal("the page does not link the icon")
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://example.test/favicon.ico", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("POST /favicon.ico: %d, only GET and HEAD are public", w.Code)
	}
}

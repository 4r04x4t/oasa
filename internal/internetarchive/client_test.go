package internetarchive

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUploadReplayAndRetry(t *testing.T) {
	var calls atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "local fixture" || r.Header.Get("Authorization") != "LOW test-access:test-secret" ||
			r.Header.Get("x-archive-meta-mediatype") != "audio" || r.Header.Get("x-archive-auto-make-bucket") != "1" ||
			r.Header.Get("x-archive-meta-title") != "uri(T%C3%ADtle)" {
			t.Errorf("unexpected upload request")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()
	sender := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", receiver.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer sender.Close()
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(path, []byte("local fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint = sender.URL
	c.http = sender.Client()
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.delay = time.Millisecond
	c.trusted = func(u *url.URL) bool {
		return u.Scheme == "https" && (u.Host == strings.TrimPrefix(sender.URL, "https://") || u.Host == strings.TrimPrefix(receiver.URL, "https://"))
	}
	if err := c.Upload(context.Background(), "item", "clip.mp3", path, Metadata{Title: "Títle"}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("receiver calls: %d", calls.Load())
	}
}

func TestRejectRedirectAndRedactErrors(t *testing.T) {
	var reached atomic.Bool
	attacker := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer attacker.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", attacker.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "clip.mp3")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint, c.http = server.URL, server.Client()
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.trusted = func(u *url.URL) bool {
		return u.Scheme == "https" && u.Host == strings.TrimPrefix(server.URL, "https://")
	}
	err = c.Upload(context.Background(), "item", "clip.mp3", path, Metadata{Title: "test"})
	if err == nil || strings.Contains(err.Error(), "test-secret") || reached.Load() {
		t.Fatalf("unsafe redirect: error=%v reached=%v", err, reached.Load())
	}
}

func TestTrustedArchiveURL(t *testing.T) {
	for _, test := range []struct {
		url  string
		want bool
	}{
		{"https://s3.us.archive.org/item/file.mp3", true},
		{"https://archive.org/item/file.mp3", true},
		{"http://archive.org/item/file.mp3", false},
		{"https://archive.org.evil.test/item/file.mp3", false},
		{"https://archive.org:444/item/file.mp3", false},
		{"https://user@archive.org/item/file.mp3", false},
	} {
		u, err := url.Parse(test.url)
		if err != nil || trustedArchiveURL(u) != test.want {
			t.Fatalf("trusted %s: %v", test.url, err)
		}
	}
}

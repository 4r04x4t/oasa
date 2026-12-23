package internetarchive

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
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
	c.trusted = func(u *url.URL) bool {
		return u.Scheme == "https" && (u.Host == strings.TrimPrefix(sender.URL, "https://") || u.Host == strings.TrimPrefix(receiver.URL, "https://"))
	}
	// A 503 is reported to the queue at once; the client never re-sends the
	// body within seconds.
	var retry *RetryError
	if err := c.Upload(context.Background(), "item", "clip.mp3", path, Metadata{Title: "Títle"}); !errors.As(err, &retry) {
		t.Fatalf("503: %v", err)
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

func TestUploadSendsExtraMetadata(t *testing.T) {
	headers := make(chan http.Header, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "day.mp3")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint, c.http = server.URL, server.Client()
	c.trusted = func(u *url.URL) bool { return u.Host == strings.TrimPrefix(server.URL, "https://") }
	for _, bad := range []map[string]string{{"title": "x"}, {"Coverage": "x"}, {"coverage": " "}, {"station--x": "x"},
		{"coverage": strings.Repeat("a", 1025)}} {
		if err := c.Upload(context.Background(), "item", "day.mp3", path, Metadata{Title: "t", Extra: bad}); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	extra := map[string]string{"coverage": "Budapest, HU", "station-location": "Budapest", "station-latitude": "47.5"}
	if err := c.Upload(context.Background(), "item", "day.mp3", path, Metadata{Title: "t", Extra: extra}); err != nil {
		t.Fatal(err)
	}
	h := <-headers
	if h.Get("x-archive-meta-coverage") != "uri(Budapest%2C%20HU)" || h.Get("x-archive-meta-station-location") != "uri(Budapest)" ||
		h.Get("x-archive-meta-station-latitude") != "uri(47.5)" {
		t.Fatalf("headers: %v", h)
	}
}

func TestValidIdentifierFollowsArchiveOrgRules(t *testing.T) {
	for _, ok := range []string{"a", "testradio-20260301", "a.b_c-d", "0abc", strings.Repeat("x", 100)} {
		if !ValidIdentifier(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "TestRadio", "-abc", ".abc", "_abc", "a b", "a/b", "é", ".", "..", strings.Repeat("x", 101)} {
		if ValidIdentifier(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	// File names keep their own rule: uppercase stays allowed there.
	if !safeName.MatchString("Day.MP3") || safeName.MatchString("a/b") {
		t.Fatal("file name rule")
	}
}

func TestUploadReportsProgress(t *testing.T) {
	const size = 3 << 20
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n, err := io.Copy(io.Discard, r.Body); err != nil || n != size {
			t.Errorf("received %d bytes: %v", n, err)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "audio.opus")
	if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint, c.http = server.URL, server.Client()
	c.trusted = func(*url.URL) bool { return true }
	var steps, last atomic.Int64
	err = c.UploadWith(context.Background(), "item", "a.opus", path, Metadata{Title: "T"}, UploadOptions{Progress: func(sent int64) {
		if sent < last.Load() {
			t.Errorf("went back from %d to %d", last.Load(), sent)
		}
		steps.Add(1)
		last.Store(sent)
	}})
	if err != nil || last.Load() != size || steps.Load() < 3 {
		t.Errorf("err %v, %d of %d bytes in %d steps", err, last.Load(), size, steps.Load())
	}
}

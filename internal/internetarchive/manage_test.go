package internetarchive

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func manageClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.endpoint, c.metadataEndpoint, c.http = server.URL, server.URL+"/metadata", client
	c.trusted = func(u *url.URL) bool { return u.Host == strings.TrimPrefix(server.URL, "https://") }
	return c, server
}

func TestDeleteFileSendsCascadeAndFollowsTrustedRedirect(t *testing.T) {
	var calls atomic.Int32
	c, server := manageClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.Header.Get("Authorization") != "LOW test-access:test-secret" ||
			r.Header.Get("x-archive-cascade-delete") != "1" || r.URL.Path != "/item/day.mp3" {
			t.Errorf("request: %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Location", "/item/day.mp3?node=2")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	_ = server
	if err := c.DeleteFile(context.Background(), "item", "day.mp3"); err != nil || calls.Load() != 2 {
		t.Fatalf("delete: %v after %d calls", err, calls.Load())
	}
}

func TestDeleteFileResponses(t *testing.T) {
	for _, test := range []struct {
		status   int
		location string
		check    func(error) bool
	}{
		{http.StatusNotFound, "", func(err error) bool { return err == nil }},
		{http.StatusServiceUnavailable, "", func(err error) bool { var r *RetryError; return errors.As(err, &r) }},
		{http.StatusForbidden, "", func(err error) bool { return errors.Is(err, ErrForbidden) }},
		{http.StatusUnauthorized, "", func(err error) bool { return errors.Is(err, ErrAuth) }},
		{http.StatusTemporaryRedirect, "https://evil.example/item/day.mp3", func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "untrusted")
		}},
	} {
		c, _ := manageClient(t, func(w http.ResponseWriter, r *http.Request) {
			if test.location != "" {
				w.Header().Set("Location", test.location)
			}
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(test.status)
		})
		if err := c.DeleteFile(context.Background(), "item", "day.mp3"); !test.check(err) {
			t.Errorf("status %d: %v", test.status, err)
		}
	}
	c, _ := manageClient(t, func(http.ResponseWriter, *http.Request) {})
	if err := c.DeleteFile(context.Background(), "item", "../x"); err == nil {
		t.Fatal("an unsafe name was accepted")
	}
}

func TestFileListed(t *testing.T) {
	c, _ := manageClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metadata/item":
			w.Write([]byte(`{"metadata":{"title":"x"},"files":[{"name":"day.mp3","md5":"","size":"1"}]}`))
		default:
			w.Write([]byte(`{}`))
		}
	})
	ctx := context.Background()
	if listed, err := c.FileListed(ctx, "item", "day.mp3"); err != nil || !listed {
		t.Fatalf("listed: %v %v", listed, err)
	}
	if listed, err := c.FileListed(ctx, "item", "other.mp3"); err != nil || listed {
		t.Fatalf("other: %v %v", listed, err)
	}
	if listed, err := c.FileListed(ctx, "missing", "day.mp3"); err != nil || listed {
		t.Fatalf("missing item: %v %v", listed, err)
	}
}

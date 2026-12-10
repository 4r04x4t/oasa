package streamfind

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchConditionalRangeAndLimits(t *testing.T) {
	var lastRange, lastAgent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastRange, lastAgent = r.Header.Get("Range"), r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/guide":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Wed, 09 Dec 2026 10:00:00 GMT")
			w.Write([]byte("<tv></tv>"))
		case "/big":
			w.Write([]byte(strings.Repeat("x", 5000)))
		case "/segment":
			if r.Header.Get("Range") == "bytes=0-9" {
				w.Header().Set("Content-Range", "bytes 0-9/5000")
				w.WriteHeader(http.StatusPartialContent)
				w.Write([]byte("0123456789"))
				return
			}
			w.Write([]byte(strings.Repeat("y", 5000)))
		case "/norange":
			w.Write([]byte(strings.Repeat("z", 5000)))
		}
	}))
	defer srv.Close()
	f := NewFetcher(true)
	f.UserAgent = "oasa-epg/1.0"
	ctx := context.Background()
	doc, err := f.Fetch(ctx, srv.URL+"/guide", FetchOptions{})
	if err != nil || string(doc.Body) != "<tv></tv>" || doc.ETag != `"v1"` || doc.LastModified == "" || lastAgent != "oasa-epg/1.0" {
		t.Fatalf("first fetch: %+v %v %q", doc, err, lastAgent)
	}
	doc, err = f.Fetch(ctx, srv.URL+"/guide", FetchOptions{ETag: doc.ETag, UserAgent: "Custom/2.0"})
	if err != nil || !doc.NotModified || doc.Body != nil || lastAgent != "Custom/2.0" {
		t.Fatalf("conditional fetch: %+v %v %q", doc, err, lastAgent)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/big", FetchOptions{Limit: 1000}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	doc, err = f.Fetch(ctx, srv.URL+"/segment", FetchOptions{RangeEnd: 9})
	if err != nil || string(doc.Body) != "0123456789" || !doc.PartialRange || lastRange != "bytes=0-9" {
		t.Fatalf("range: %+v %v %q", doc, err, lastRange)
	}
	// A server that ignores Range is read only up to the range.
	doc, err = f.Fetch(ctx, srv.URL+"/norange", FetchOptions{RangeEnd: 99})
	if err != nil || len(doc.Body) != 100 || doc.PartialRange {
		t.Fatalf("ignored range: %d %v", len(doc.Body), err)
	}
	// Open fails part way through when the limit is exceeded.
	_, body, err := f.Open(ctx, srv.URL+"/big", FetchOptions{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	body.Close()
	if !errors.Is(err, ErrTooLarge) || len(data) != 1000 {
		t.Fatalf("open: %d %v", len(data), err)
	}
}

func TestFetchRefusesPrivateAddresses(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	if _, err := NewFetcher(false).Fetch(context.Background(), srv.URL+"/guide.xml", FetchOptions{}); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("loopback: %v", err)
	}
	if _, _, err := NewFetcher(false).Open(context.Background(), strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), FetchOptions{}); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("localhost: %v", err)
	}
	if hits != 0 {
		t.Fatalf("blocked server contacted %d times", hits)
	}
}

// The global scraping User-Agent (the fetcher's field) reaches page scans and
// directory APIs; a per-request one from the station form wins for pages.
func TestScraperUserAgentPrecedence(t *testing.T) {
	agents := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agents[r.URL.Path] = r.Header.Get("User-Agent")
		if r.URL.Path == "/json/stations/search" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("[]"))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html>no streams</html>"))
	}))
	defer srv.Close()
	fetcher := NewFetcher(true)
	fetcher.UserAgent = "MyArchive/1.0 (+https://example.org)"
	finder := NewFinder(fetcher, "ffprobe", []string{"radio-browser"})
	finder.RadioBrowserURL = srv.URL
	_, _ = finder.FromPage(context.Background(), srv.URL+"/page", Options{})
	_, _ = finder.FromPage(context.Background(), srv.URL+"/station", Options{UserAgent: "Station/1.0"})
	_, _ = finder.Search(context.Background(), "radio", Options{UserAgent: "Station/1.0"})
	if agents["/page"] != fetcher.UserAgent || agents["/station"] != "Station/1.0" || agents["/json/stations/search"] != fetcher.UserAgent {
		t.Fatalf("agents: %v", agents)
	}
}

package streamfind

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamServerKind(t *testing.T) {
	for want, header := range map[string]http.Header{
		"icecast":   {"Server": {"Icecast 2.4.4"}},
		"shoutcast": {"Icy-Notice2": {"SHOUTcast Distributed Network Audio Server/Linux v1.9.8"}},
		"":          {"Server": {"nginx"}},
	} {
		if got := StreamServerKind(header); got != want {
			t.Errorf("%v: %q", header, got)
		}
	}
}

func TestGetStatusLimitsAndValidators(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", 3<<20)))
		case "/cond":
			if r.Header.Get("If-Modified-Since") == "Mon, 01 Jan 2026 00:00:00 GMT" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Last-Modified", "Mon, 01 Jan 2026 00:00:00 GMT")
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer ts.Close()
	f := NewFetcher(true)
	if _, err := f.GetStatus(context.Background(), StatusRequest{URL: ts.URL + "/big"}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size cap: %v", err)
	}
	first, err := f.GetStatus(context.Background(), StatusRequest{URL: ts.URL + "/cond"})
	if err != nil || first.LastModified == "" || string(first.Body) != "{}" {
		t.Fatalf("%+v %v", first, err)
	}
	second, err := f.GetStatus(context.Background(), StatusRequest{URL: ts.URL + "/cond", LastModified: first.LastModified})
	if err != nil || !second.NotModified {
		t.Fatalf("%+v %v", second, err)
	}
}

package streamfind

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

// The stream finder and the programme guide use separate fetchers but one
// per-host bucket, so together they never exceed OASA_SCRAPE_RATE.
func TestHostLimitIsSharedByFinderAndEPG(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><title>Radio</title></html>"))
	}))
	defer server.Close()
	hosts := limits.NewHosts(6) // burst 2, then one request every 10 s
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	finder.Fetcher.Hosts = hosts
	epg := NewFetcher(true)
	epg.Hosts = hosts
	ctx := context.Background()
	if _, err := finder.Fetcher.Fetch(ctx, server.URL+"/station", FetchOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := epg.Fetch(ctx, server.URL+"/guide", FetchOptions{}); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := epg.Fetch(short, server.URL+"/guide", FetchOptions{})
	// The wait (10 s) is longer than the deadline, so the request fails at
	// once and its reservation is given back.
	if err == nil || time.Since(start) > 150*time.Millisecond {
		t.Fatalf("third request to the host was not refused at once: %v", err)
	}
	if requests.Load() != 2 || hosts.Limiter().LimitedLastHour() != 1 {
		t.Fatalf("requests %d, delayed %d", requests.Load(), hosts.Limiter().LimitedLastHour())
	}
	// Following a stream (HLS for ID3 titles) is not scraping.
	if _, err := epg.Fetch(WithoutHostLimit(ctx), server.URL+"/live.m3u8", FetchOptions{}); err != nil || requests.Load() != 3 {
		t.Fatalf("exempt request: %v", err)
	}
	if finder.parallel() != 4 {
		t.Fatal("default probe parallelism must stay 4")
	}
	finder.Parallel = 9
	if finder.parallel() != 9 {
		t.Fatal("OASA_FINDER_PARALLEL not used")
	}
}

type countingWaiter struct{ calls atomic.Int32 }

func (w *countingWaiter) Wait(ctx context.Context, _ string) error {
	w.calls.Add(1)
	return ctx.Err()
}

// Candidate probes read streams, not pages: they are not counted against
// the per-host rate, so a page listing many candidates on one host does
// not run into the search deadline.
func TestCandidateProbesAreNotHostLimited(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(make([]byte, 1024))
	}))
	defer server.Close()
	waiter := &countingWaiter{}
	finder := NewFinder(NewFetcher(true), "ffprobe", nil)
	finder.Fetcher.Hosts = waiter
	var list []found
	for i := 0; i < 6; i++ {
		list = append(list, found{URL: server.URL + "/stream" + string(rune('a'+i)), Score: 10 - i})
	}
	finder.verifyAll(context.Background(), list, "Radio", "")
	finder.verifyHits(context.Background(), []Candidate{{URL: server.URL + "/hit"}}, "")
	if requests.Load() < 7 {
		t.Fatalf("only %d probes reached the server", requests.Load())
	}
	if n := waiter.calls.Load(); n != 0 {
		t.Fatalf("%d probes went through the per-host limit", n)
	}
}

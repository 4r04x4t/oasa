package metadata

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A panic while reading a stream (titles are untrusted data) costs that
// connection, not the process: the tracker connects again.
func TestTrackerSurvivesAPanic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write([]byte("abcd\x01StreamTitle='A';"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	tracker, err := NewTracker(metadataDB(t), 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var connected atomic.Int32
	tracker.OnStatus = func(state string, _ *Track, _ error) {
		if state != "connected" {
			return
		}
		switch connected.Add(1) {
		case 1:
			panic("test")
		case 2:
			cancel()
		}
	}
	tracker.Run(ctx)
	if n := connected.Load(); n < 2 {
		t.Fatalf("connected %d times", n)
	}
}

func TestHLSTrackerSurvivesAPanic(t *testing.T) {
	var fetches atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tracker := &HLSTracker{DB: metadataDB(t), Station: 1, URL: "https://radio.example/live.m3u8",
		Fetch: func(context.Context, string, int64) ([]byte, string, error) {
			if fetches.Add(1) == 1 {
				panic("test")
			}
			cancel()
			return nil, "", context.Canceled
		}}
	tracker.Run(ctx)
	if n := fetches.Load(); n != 2 {
		t.Fatalf("fetched %d times", n)
	}
}

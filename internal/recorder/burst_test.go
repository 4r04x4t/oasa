package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAbsorbBurst(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	anchor, err := advanceCheckpoint(runAnchor{}, start.Add(500*time.Millisecond), 2_000_000)
	if err != nil {
		t.Fatal(err)
	}
	// The burst continues: 0.5 s later the media clock is at 20 s. The
	// anchor moves 17.5 s earlier instead of failing.
	anchor, drift, err := absorbBurst(anchor, start.Add(time.Second), 20_000_000)
	if err != nil || drift != 0 || !anchor.UTC.Equal(start.Add(-19*time.Second)) || anchor.TrustedUS != 20_000_000 {
		t.Fatalf("burst: %+v drift=%s err=%v", anchor, drift, err)
	}
	// Real-time pacing afterwards is calm.
	if _, drift, err := absorbBurst(anchor, start.Add(2*time.Second+100*time.Millisecond), 21_000_000); err != nil || drift != 100*time.Millisecond {
		t.Fatalf("paced: drift=%s err=%v", drift, err)
	}
	// Media falling behind real time is still an error, as is going backwards.
	if _, _, err := absorbBurst(anchor, start.Add(5*time.Second), 21_000_000); err == nil {
		t.Fatal("stalled media accepted while settling")
	}
	if _, _, err := absorbBurst(anchor, start.Add(2*time.Second), 19_000_000); err == nil {
		t.Fatal("backwards media accepted")
	}
	// After settling, the strict check rejects media running ahead.
	if _, err := advanceCheckpoint(anchor, start.Add(2*time.Second), 30_000_000); err == nil {
		t.Fatal("settled anchor accepted media 9 s ahead")
	}
}

// A server that sends 20 seconds of buffered audio on connect, like most
// Icecast servers, spread over about two seconds, followed by real-time
// audio. FFmpeg's first progress reports arrive mid-burst.
func TestBurstOnConnectWhileTranscoding(t *testing.T) {
	db, root, _ := salvageFixture(t)
	source := filepath.Join(t.TempDir(), "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=60",
		"-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	const bytesPerSecond = 16000
	var connected time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		burst := 20 * bytesPerSecond
		if connected.IsZero() || r.Header.Get("Icy-MetaData") == "" {
			connected = time.Now()
		}
		// Like SomaFM's servers: the burst arrives over about two seconds.
		for offset := 0; offset < burst; offset += burst / 10 {
			if _, err := w.Write(data[offset:min(offset+burst/10, burst)]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		for offset := burst; offset < len(data); offset += bytesPerSecond / 10 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := w.Write(data[offset:min(offset+bytesPerSecond/10, len(data))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	recordings := filepath.Join(root, "recordings")
	events := make(chan error, 16)
	w := Worker{DB: db, Root: recordings, StallAfter: 10 * time.Second,
		OnEvent: func(state string, err error) {
			if err != nil {
				events <- err
			}
		}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx, Station{ID: 1, Slug: "burst", URL: server.URL, Profile: Efficient, SegmentSeconds: 4})
	}()
	deadline := time.Now().Add(40 * time.Second)
	var segments int
	for time.Now().Before(deadline) && segments < 6 {
		select {
		case err := <-events:
			cancel()
			<-done
			t.Fatalf("capture failed: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		_ = db.QueryRow("SELECT count(*) FROM segments").Scan(&segments)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if segments < 6 {
		t.Fatalf("only %d segments indexed", segments)
	}
	// The burst is past audio: the first segment starts about 20 s before
	// the connection, not at it.
	var first string
	if err := db.QueryRow("SELECT start_time FROM segments ORDER BY start_time LIMIT 1").Scan(&first); err != nil {
		t.Fatal(err)
	}
	start, err := time.Parse(time.RFC3339Nano, first)
	if err != nil {
		t.Fatal(err)
	}
	if offset := connected.Sub(start); offset < 16*time.Second || offset > 22*time.Second {
		t.Fatalf("first segment starts %s before the connection, want about 20 s", offset)
	}
	var overlaps int
	if err := db.QueryRow(`SELECT count(*) FROM segments a JOIN segments b ON a.id<b.id
		AND a.start_time<b.end_time AND b.start_time<a.end_time`).Scan(&overlaps); err != nil || overlaps != 0 {
		t.Fatalf("overlapping segments: %d %v", overlaps, err)
	}
	_ = sql.ErrNoRows
}

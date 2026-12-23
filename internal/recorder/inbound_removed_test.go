package recorder_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
)

// Offload, retention and daily source cleanup remove closed segments from
// the directory of a run that is still recording. That is not a new capture:
// the audio left there must not be counted as received a second time.
func TestInboundBytesIgnoreRemovedLocalCopies(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	fixture := filepath.Join(t.TempDir(), "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=300",
		"-c:a", "libmp3lame", "-b:a", "64k", fixture).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	const rate = 8000 // bytes a second
	var sent atomic.Int64
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.UserAgent(), "Lavf") {
			http.NotFound(w, r) // the separate title connection
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		// A connect burst that closes two one-minute segments at once, then
		// real time.
		begin := time.Now()
		for from, to := 0, 130*rate; from < len(data); from, to = to, min(to+rate/5, len(data)) {
			n, err := w.Write(data[from:to])
			if r.Header.Get("Icy-MetaData") == "" { // the capture, not the source probe
				sent.Add(int64(n))
			}
			if err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Until(begin.Add(time.Duration(to-130*rate) * time.Second / rate))):
			}
		}
	}))
	defer source.Close()
	dir := t.TempDir()
	db, err := server.OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,is_recording,created_at)
		VALUES(1,'x','x',?,'bypass','mp3','64k',1,0,30,0,'2026-01-01T00:00:00Z')`, source.URL); err != nil {
		t.Fatal(err)
	}
	m := recorder.NewManager(context.Background(), db, filepath.Join(dir, "recordings"), "ffmpeg", "ffprobe")
	m.AllowPrivate = true // the test stream is on loopback
	if err := m.Start(1); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if err := m.Stop(ctx, 1); err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(90 * time.Second)
	indexed := func() (n int) {
		_ = db.QueryRow(`SELECT count(*) FROM segments`).Scan(&n)
		return n
	}
	for m.InboundBytes()[1] < 129*rate || indexed() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("only %d bytes counted: %+v", m.InboundBytes()[1], m.Status(1))
		}
		time.Sleep(200 * time.Millisecond)
	}
	closed, err := filepath.Glob(filepath.Join(dir, "recordings", "x", "run-*", "segment-000000000.mp3"))
	if err != nil || len(closed) != 1 {
		t.Fatalf("first segment: %v %v", closed, err)
	}
	if err := os.Remove(closed[0]); err != nil { // its verified local copy is removed
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second)
	counted, received := m.InboundBytes()[1], sent.Load()
	if state := m.Status(1).State; state != "recording" {
		t.Fatalf("recorder %s", state)
	}
	t.Logf("%d bytes counted as received, %d bytes sent", counted, received)
	if counted > received+received/20 {
		t.Fatalf("%d bytes counted as received, the source sent only %d", counted, received)
	}
}

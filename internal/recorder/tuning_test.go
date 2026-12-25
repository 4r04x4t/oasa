package recorder_test

import (
	"context"
	"database/sql"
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

// tuningSource is a stream at 64 kbit/s, 5 seconds of it at once. After
// seconds of audio it stays connected and sends one byte now and then, which
// keeps FFmpeg waiting but never fills an audio frame. titles counts the title
// connections of each path.
func tuningSource(t *testing.T, seconds int) (*httptest.Server, map[string]*atomic.Int32) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	fixture := filepath.Join(t.TempDir(), "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=120",
		"-c:a", "libmp3lame", "-b:a", "64k", fixture).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	const rate, burst = 8000, 5 * 8000
	titles := map[string]*atomic.Int32{"/1": {}, "/2": {}}
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.UserAgent(), "Lavf") {
			titles[r.URL.Path].Add(1)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		pause := func(d time.Duration) bool {
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return false
			case <-time.After(d):
				return true
			}
		}
		for from, to := 0, burst; from < seconds*rate; from, to = to, to+rate/5 {
			if _, err := w.Write(data[from:to]); err != nil || !pause(200*time.Millisecond) {
				return
			}
		}
		for {
			if _, err := w.Write([]byte{0}); err != nil || !pause(500*time.Millisecond) {
				return
			}
		}
	}))
	t.Cleanup(source.Close)
	return source, titles
}

// tuningManager records station id from source.
func tuningManager(t *testing.T, db *sql.DB, source string, id int64, set func(*recorder.Manager)) *recorder.Manager {
	t.Helper()
	slug := string(rune('a' + id))
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,is_recording,created_at)
		VALUES(?,?,?,?,'bypass','mp3','64k',1,0,30,0,'2026-01-01T00:00:00Z')`, id, slug, slug, source); err != nil {
		t.Fatal(err)
	}
	m := recorder.NewManager(context.Background(), db, filepath.Join(t.TempDir(), "recordings"), "ffmpeg", "ffprobe")
	m.AllowPrivate = true // the test stream is on loopback
	set(m)
	if err := m.Start(id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if err := m.Stop(ctx, id); err != nil {
			t.Error(err)
		}
	})
	return m
}

func tuningDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, err := server.OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// waitUntil waits up to limit for ok.
func waitUntil(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within %s: %s", limit, what)
		}
	}
}

// StallAfter decides about a source that stays connected while the files do
// not grow. FFmpeg does not give up on it: with the default the recorder still
// waits when the 15 seconds of FFmpeg's own network timeout are long over.
func TestStallTimeoutOfTheManager(t *testing.T) {
	source, _ := tuningSource(t, 7)
	db := tuningDatabase(t)
	short := tuningManager(t, db, source.URL+"/1", 1, func(m *recorder.Manager) { m.StallAfter = 4 * time.Second })
	standard := tuningManager(t, db, source.URL+"/2", 2, func(*recorder.Manager) {})
	waitUntil(t, 60*time.Second, "both record", func() bool {
		return short.Status(1).State == "recording" && standard.Status(2).State == "recording"
	})
	begin := time.Now()
	waitUntil(t, 25*time.Second, "the short time ends the capture", func() bool { return short.Status(1).Error == "recording stalled" })
	if status := standard.Status(2); status.State != "recording" || status.Error != "" {
		t.Errorf("the default time ended the capture too: %+v", status)
	}
	time.Sleep(time.Until(begin.Add(25 * time.Second)))
	if status := standard.Status(2); status.State != "recording" || status.Error != "" {
		t.Errorf("with the default, after 25 s: %+v", status)
	}
}

func TestTitlesOffOpensNoSecondConnection(t *testing.T) {
	source, titles := tuningSource(t, 100)
	db := tuningDatabase(t)
	off := tuningManager(t, db, source.URL+"/1", 1, func(m *recorder.Manager) { m.TitlesOff = true })
	standard := tuningManager(t, db, source.URL+"/2", 2, func(*recorder.Manager) {})
	waitUntil(t, 60*time.Second, "both record, one with titles", func() bool {
		return off.Status(1).State == "recording" && standard.Status(2).State == "recording" && titles["/2"].Load() > 0
	})
	time.Sleep(2 * time.Second)
	if n := titles["/1"].Load(); n != 0 {
		t.Errorf("%d title connections although titles are off", n)
	}
	if state, track, message := off.CurrentTrack(1); state != "off" || track != nil || message != "" {
		t.Errorf("titles: %s %v %s", state, track, message)
	}
	if state := off.Status(1).State; state != "recording" {
		t.Errorf("recorder: %s", state)
	}
}

// A titles-only station collects titles whatever TitlesOff says.
func TestTitlesOffLeavesTitlesOnlyStationsAlone(t *testing.T) {
	source, titles := tuningSource(t, 100)
	db := tuningDatabase(t)
	tuningManager(t, db, source.URL+"/1", 1, func(m *recorder.Manager) {
		m.TitlesOff = true
		if _, err := db.Exec(`INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(1,'metadata','x')`); err != nil {
			t.Fatal(err)
		}
	})
	waitUntil(t, 20*time.Second, "a title connection", func() bool { return titles["/1"].Load() > 0 })
}

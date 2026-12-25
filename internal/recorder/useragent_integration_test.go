package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

// agentLog records the path and User-Agent of every request.
type agentLog struct {
	mu       sync.Mutex
	requests [][2]string
}

func (l *agentLog) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.requests = append(l.requests, [2]string{r.URL.Path, r.UserAgent()})
		l.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (l *agentLog) take() [][2]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.requests
	l.requests = nil
	return out
}

func mp3Fixture(t *testing.T, seconds string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration="+seconds,
		"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func segmentDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "index.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
			start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return db
}

// captureOnce records url until the stream ends, as the worker would.
func captureOnce(t *testing.T, url, ua, codec string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "recordings")
	if err := os.MkdirAll(filepath.Join(root, "station"), 0700); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: segmentDB(t), Root: root}
	encoding, ext, err := Copy.Encoding(codec)
	if err != nil {
		t.Fatal(err)
	}
	station := Station{ID: 1, Slug: "station", URL: url, SegmentSeconds: 1, UserAgent: ua}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := w.capture(ctx, root, station, "ffmpeg", encoding, ext); err == nil || err.Error() != "stream ended" {
		t.Fatalf("capture: %v", err)
	}
}

func TestCaptureAndProbeSendStationUserAgent(t *testing.T) {
	needFFmpeg(t)
	data := mp3Fixture(t, "2")
	log := &agentLog{}
	server := httptest.NewServer(log.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(data)
	})))
	defer server.Close()
	for _, tc := range []struct {
		name, ua string
		ok       func(string) bool
	}{
		{"custom", "VLC/3.0.20 LibVLC/3.0.20", func(got string) bool { return got == "VLC/3.0.20 LibVLC/3.0.20" }},
		{"default", "", func(got string) bool { return strings.HasPrefix(got, "Lavf/") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := Worker{}
			info, err := w.probeSource(context.Background(), server.URL, tc.ua)
			if err != nil || info.Codec != "mp3" {
				t.Fatalf("probe: %+v %v", info, err)
			}
			captureOnce(t, server.URL, tc.ua, "mp3")
			requests := log.take()
			if len(requests) < 2 {
				t.Fatalf("requests: %q", requests)
			}
			for _, request := range requests {
				if !tc.ok(request[1]) {
					t.Errorf("%s sent User-Agent %q", request[0], request[1])
				}
			}
		})
	}
}

func TestCaptureUserAgentFollowsRedirectAndHLS(t *testing.T) {
	needFFmpeg(t)
	const ua = "Winamp/5.9 (test)"
	data := mp3Fixture(t, "2")
	t.Run("redirect", func(t *testing.T) {
		log := &agentLog{}
		mux := http.NewServeMux()
		mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/stream", http.StatusFound)
		})
		mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write(data)
		})
		server := httptest.NewServer(log.wrap(mux))
		defer server.Close()
		captureOnce(t, server.URL+"/redirect", ua, "mp3")
		paths := map[string]bool{}
		for _, request := range log.take() {
			paths[request[0]] = true
			if request[1] != ua {
				t.Errorf("%s sent User-Agent %q", request[0], request[1])
			}
		}
		if !paths["/redirect"] || !paths["/stream"] {
			t.Fatalf("redirect not followed: %v", paths)
		}
	})
	t.Run("hls", func(t *testing.T) {
		if out, err := exec.Command("ffmpeg", "-hide_banner", "-muxers").Output(); err != nil || !strings.Contains(string(out), " hls ") {
			t.Skip("this FFmpeg has no hls muxer")
		}
		dir := t.TempDir()
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=4",
			"-c:a", "aac", "-b:a", "64k", "-f", "hls", "-hls_time", "2", "-hls_list_size", "0", "-hls_segment_type", "mpegts",
			"-hls_segment_filename", filepath.Join(dir, "seg%d.ts"), filepath.Join(dir, "index.m3u8")).CombinedOutput(); err != nil {
			t.Fatalf("hls fixture: %v: %s", err, out)
		}
		log := &agentLog{}
		server := httptest.NewServer(log.wrap(http.FileServer(http.Dir(dir))))
		defer server.Close()
		captureOnce(t, server.URL+"/index.m3u8", ua, "aac")
		var playlist, segments int
		for _, request := range log.take() {
			switch {
			case strings.HasSuffix(request[0], ".m3u8"):
				playlist++
			case strings.HasSuffix(request[0], ".ts"):
				segments++
			}
			if request[1] != ua {
				t.Errorf("%s sent User-Agent %q", request[0], request[1])
			}
		}
		if playlist == 0 || segments < 2 {
			t.Fatalf("playlist requests %d, segment requests %d", playlist, segments)
		}
	})
}

func TestUserAgentLeadingDashIsAValue(t *testing.T) {
	needFFmpeg(t)
	data := mp3Fixture(t, "2")
	log := &agentLog{}
	server := httptest.NewServer(log.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(data)
	})))
	defer server.Close()
	// If FFmpeg parsed "-vn test" as options, it would fail or drop the
	// header; the server must receive the value verbatim.
	captureOnce(t, server.URL, "-vn test", "mp3")
	requests := log.take()
	if len(requests) == 0 {
		t.Fatal("no request")
	}
	for _, request := range requests {
		if request[1] != "-vn test" {
			t.Errorf("User-Agent %q", request[1])
		}
	}
}

func TestManagerStartSendsStoredUserAgent(t *testing.T) {
	needFFmpeg(t)
	data := mp3Fixture(t, "5")
	log := &agentLog{}
	server := httptest.NewServer(log.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 800 {
			if _, err := w.Write(data[offset:min(offset+800, len(data))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	})))
	defer server.Close()
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "index.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY,name TEXT,slug TEXT,stream_url TEXT,mode TEXT,transcode_codec TEXT,bitrate TEXT,segment_minutes INTEGER,is_recording INTEGER);
		CREATE TABLE station_profiles (station_id INTEGER PRIMARY KEY,profile TEXT);
		CREATE TABLE go_station_options (station_id INTEGER PRIMARY KEY,user_agent TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL,capture TEXT NOT NULL DEFAULT 'audio',rate_mode TEXT NOT NULL DEFAULT '',channels TEXT NOT NULL DEFAULT '',sample_rate INTEGER NOT NULL DEFAULT 0,effort TEXT NOT NULL DEFAULT '',metadata_log TEXT NOT NULL DEFAULT 'timestamps',title_order TEXT NOT NULL DEFAULT 'artist-title',title_ignore TEXT NOT NULL DEFAULT '[]');
		CREATE TABLE go_station_sources (station_id INTEGER PRIMARY KEY,codec TEXT,profile TEXT,bit_rate INTEGER,channels INTEGER,sample_rate INTEGER,decision TEXT,probed_at TEXT);
		CREATE TABLE segments (id INTEGER PRIMARY KEY,station_id INTEGER,filename TEXT,filepath TEXT,start_time TEXT,end_time TEXT,
			duration_sec REAL,size_bytes INTEGER,codec TEXT,status TEXT,created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER);
		CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER);
		INSERT INTO station_profiles VALUES(1,'copy');
		INSERT INTO go_station_options(station_id,user_agent,updated_at) VALUES(1,'Custom/1.0 (stored)','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO stations(id,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,is_recording) VALUES(1,'local',?,'bypass','opus','96k',1,0)", server.URL); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(context.Background(), db, filepath.Join(dir, "recordings"), "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for manager.Status(1).State != "recording" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	// Give the metadata tracker a moment to connect as well.
	for manager.Status(1).MetadataState == "connecting" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Stop(ctx, 1); err != nil {
		t.Fatal(err)
	}
	requests := log.take()
	if len(requests) < 2 {
		t.Fatalf("expected probe and capture requests: %q", requests)
	}
	for _, request := range requests {
		if request[1] != "Custom/1.0 (stored)" {
			t.Errorf("request with User-Agent %q", request[1])
		}
	}
}

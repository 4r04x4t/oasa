package recorder

import (
	"context"
	"database/sql"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func titlesOnlyDB(t *testing.T, url, logFormat string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY,name TEXT,slug TEXT,stream_url TEXT,mode TEXT,transcode_codec TEXT,bitrate TEXT,segment_minutes INTEGER,is_recording INTEGER);
		CREATE TABLE station_profiles (station_id INTEGER PRIMARY KEY,profile TEXT);
		CREATE TABLE go_station_options (station_id INTEGER PRIMARY KEY,user_agent TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL,capture TEXT NOT NULL DEFAULT 'audio',rate_mode TEXT NOT NULL DEFAULT '',channels TEXT NOT NULL DEFAULT '',sample_rate INTEGER NOT NULL DEFAULT 0,effort TEXT NOT NULL DEFAULT '',metadata_log TEXT NOT NULL DEFAULT 'timestamps',title_order TEXT NOT NULL DEFAULT 'artist-title',title_ignore TEXT NOT NULL DEFAULT '[]');
		CREATE TABLE segments (id INTEGER PRIMARY KEY,station_id INTEGER,filepath TEXT);
		CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,is_recording)
		VALUES(1,'Titles Radio','titles',?,'bypass','opus','96k',1,0)`, url); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_station_options(station_id,updated_at,capture,metadata_log,title_ignore) VALUES(1,'x','metadata',?,'["^Jingle"]')`, logFormat); err != nil {
		t.Fatal(err)
	}
	return db
}

// runTitlesOnly starts a metadata-only station with an FFmpeg that does not
// exist (so a capture could not even start), waits for want titles and
// stops it.
func runTitlesOnly(t *testing.T, db *sql.DB, root string, want int) {
	t.Helper()
	manager := NewManager(context.Background(), db, root, "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := manager.Snapshot(1); state != StateTracking {
		t.Fatalf("state %q", state)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM metadata_logs`).Scan(&n)
		if n >= want {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d titles stored", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if capture, _ := manager.MetadataSource(1); capture != "metadata" {
		t.Fatalf("capture %q", capture)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := manager.Stop(ctx, 1); err != nil {
		t.Fatal(err)
	}
}

// checkNoAudio asserts that only the title log exists under the station's
// directory and that no segment rows were created.
func checkNoAudio(t *testing.T, db *sql.DB, root string) string {
	t.Helper()
	var files []string
	_ = filepath.WalkDir(filepath.Join(root, "titles"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	day := time.Now().UTC().Format("2006-01-02")
	if len(files) != 1 || files[0] != filepath.Join(root, "titles", "metadata", day+".txt") {
		t.Fatalf("files under the station directory: %v", files)
	}
	var segments int
	if err := db.QueryRow(`SELECT count(*) FROM segments`).Scan(&segments); err != nil || segments != 0 {
		t.Fatalf("segments %d %v", segments, err)
	}
	content, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestTitlesOnlyStationOnICY(t *testing.T) {
	block := func(text string) string {
		size := (len(text) + 15) / 16
		return string([]byte{byte(size)}) + text + strings.Repeat("\x00", size*16-len(text))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "8")
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio..." + block("StreamTitle='Artist - Song';") + "audio..." + block("StreamTitle='Jingle 1';") +
			"audio..." + block("StreamTitle='';") + "audio..." + block("StreamTitle='Other - Track';")))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	root := t.TempDir()
	runTitlesOnly(t, db, root, 4)
	text := checkNoAudio(t, db, root)
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if !strings.HasPrefix(lines[0], "# OASA title log: Titles Radio") || len(lines) != 6 ||
		!strings.HasSuffix(lines[3], "\tArtist - Song") || !strings.HasSuffix(lines[4], "\t-") || !strings.HasSuffix(lines[5], "\tOther - Track") {
		t.Fatalf("title log:\n%s", text)
	}
}

func TestTitlesOnlyStationOnInBandID3(t *testing.T) {
	tag := func(artist, title string) []byte {
		var body []byte
		for _, f := range [][2]string{{"TPE1", artist}, {"TIT2", title}} {
			data := append([]byte{3}, f[1]...)
			body = append(body, f[0]...)
			body = append(body, 0, 0, 0, byte(len(data)), 0, 0)
			body = append(body, data...)
		}
		return append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, byte(len(body) >> 7), byte(len(body) & 0x7f)}, body...)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		audio := make([]byte, 4096)
		audio[0], audio[1] = 0xff, 0xfb
		stream := append(append(append([]byte{}, audio...), tag("Triton", "First")...), audio...)
		stream = append(append(stream, tag("Triton", "Second")...), audio...)
		_, _ = w.Write(stream)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "tracklist")
	root := t.TempDir()
	runTitlesOnly(t, db, root, 2)
	text := checkNoAudio(t, db, root)
	if !strings.HasSuffix(text, "\nTriton - First\nTriton - Second\n") || !strings.Contains(text, "Format: track list") {
		t.Fatalf("title log:\n%s", text)
	}
}

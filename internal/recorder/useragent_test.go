package recorder

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUserAgentArgs(t *testing.T) {
	if got := userAgentArgs(""); got != nil {
		t.Errorf("default: %q", got)
	}
	if got := userAgentArgs("x"); !slices.Equal(got, []string{"-user_agent", "x"}) {
		t.Errorf("custom: %q", got)
	}
}

func TestCaptureArgsPlaceUserAgentBeforeInput(t *testing.T) {
	encoding, ext, err := Copy.Encoding("mp3")
	if err != nil {
		t.Fatal(err)
	}
	station := Station{ID: 1, Slug: "s", URL: "http://stream.example/live", SegmentSeconds: 60, UserAgent: "-vn test"}
	args := captureArgs(station, encoding, ext, t.TempDir())
	ua, input := slices.Index(args, "-user_agent"), slices.Index(args, "-i")
	if ua < 0 || input < 0 || ua > input || args[ua+1] != "-vn test" || args[input+1] != station.URL {
		t.Fatalf("User-Agent must be an input option before -i: %q", args)
	}
	station.UserAgent = ""
	if args := captureArgs(station, encoding, ext, t.TempDir()); slices.Contains(args, "-user_agent") {
		t.Fatalf("default capture got a User-Agent: %q", args)
	}
}

func TestRunRejectsInvalidUserAgent(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// A missing FFmpeg would give a different error: the User-Agent is
	// checked before any binary lookup or network access.
	w := Worker{DB: db, Root: t.TempDir(), FFmpeg: filepath.Join(t.TempDir(), "missing-ffmpeg"), FFprobe: "missing-ffprobe"}
	err = w.Run(context.Background(), Station{ID: 1, Slug: "s", URL: "http://127.0.0.1:9/", Profile: Copy, SegmentSeconds: 60,
		UserAgent: "a\nb"})
	if err == nil || err.Error() != "station User-Agent is invalid" || strings.Contains(err.Error(), "a\nb") {
		t.Fatalf("invalid User-Agent: %v", err)
	}
}

func TestManagerRejectsCorruptStoredUserAgent(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The stored value bypasses the API checks (and fits the SQL length
	// check); Start must refuse it rather than pass it to FFmpeg.
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY,name TEXT,slug TEXT,stream_url TEXT,mode TEXT,transcode_codec TEXT,bitrate TEXT,segment_minutes INTEGER,is_recording INTEGER);
		CREATE TABLE station_profiles (station_id INTEGER PRIMARY KEY,profile TEXT);
		CREATE TABLE go_station_options (station_id INTEGER PRIMARY KEY,user_agent TEXT NOT NULL DEFAULT '' CHECK(length(user_agent)<=256),updated_at TEXT NOT NULL,capture TEXT NOT NULL DEFAULT 'audio',rate_mode TEXT NOT NULL DEFAULT '',channels TEXT NOT NULL DEFAULT '',sample_rate INTEGER NOT NULL DEFAULT 0,effort TEXT NOT NULL DEFAULT '',metadata_log TEXT NOT NULL DEFAULT 'timestamps',title_order TEXT NOT NULL DEFAULT 'artist-title',title_ignore TEXT NOT NULL DEFAULT '[]');
		INSERT INTO stations(id,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,is_recording) VALUES(1,'local','http://127.0.0.1:9/','bypass','opus','96k',1,0);
		INSERT INTO go_station_options(station_id,user_agent,updated_at) VALUES(1,'a'||char(13),'x')`); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(context.Background(), db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	if err := manager.Start(1); err == nil || err.Error() != "invalid stored station configuration" {
		t.Fatalf("corrupt User-Agent: %v", err)
	}
	if len(manager.runs) != 0 {
		t.Fatal("a worker was started")
	}
}

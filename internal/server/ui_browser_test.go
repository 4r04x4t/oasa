package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

func TestBrowserArchivePlaybackAndSharing(t *testing.T) {
	if os.Getenv("OASA_BROWSER_TEST") != "1" {
		t.Skip("set OASA_BROWSER_TEST=1 to run the browser smoke check")
	}
	for _, binary := range []string{"node", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Fatalf("%s is required: %v", binary, err)
		}
	}
	for _, language := range []string{"en", "hu"} {
		t.Run(language, func(t *testing.T) { browserArchivePlaybackAndSharing(t, language) })
	}
}

func browserArchivePlaybackAndSharing(t *testing.T, language string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	recordings, exports := filepath.Join(dir, "recordings"), filepath.Join(dir, "exports")
	if err := os.MkdirAll(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	password := rand.Text()
	if err := Bootstrap(ctx, db, "TEST-IDENTITY-01", password); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'Local test','test','https://invalid.example',0,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		path := filepath.Join(recordings, strconv.Itoa(i)+".wav")
		out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("sine=frequency=%d:duration=2", 440+i*220), "-c:a", "pcm_s16le", path).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture: %v: %s", err, out)
		}
		start := fmt.Sprintf("2026-01-01T00:00:0%dZ", i*2)
		end := fmt.Sprintf("2026-01-01T00:00:0%dZ", (i+1)*2)
		if _, err := db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
			VALUES(1,?,?,?,?,2,'completed',?)`, filepath.Base(path), path, start, end, start); err != nil {
			t.Fatal(err)
		}
	}
	// A third, salvaged segment after a 2-second gap, for the visual timeline.
	salvagedPath := filepath.Join(recordings, "2.wav")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=1100:duration=2",
		"-c:a", "pcm_s16le", salvagedPath).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
		VALUES(3,1,'2.wav',?,'2026-01-01T00:00:06Z','2026-01-01T00:00:08Z',2,'completed','2026-01-01T00:00:06Z');
		INSERT INTO go_salvaged_segments VALUES(3,'partial segment of an interrupted run','2026-01-01')`, salvagedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES(1,'','First','First','2026-01-01T00:00:00.1Z',1767225600.1,0,'2026-01-01'),
		      (1,'','Second','Second','2026-01-01T00:00:02.1Z',1767225602.1,0,'2026-01-01');
		INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,1767225600,1767225604)`); err != nil {
		t.Fatal(err)
	}
	app := New(db, recordings, exports, false)
	app.Settings = &SettingsHooks{
		Env: func(string) string { return "" },
		Validate: func(get func(string) string) error {
			value, err := strconv.Atoi(get("OASA_MAX_RECORDERS"))
			if err != nil || value < 0 {
				return fmt.Errorf("invalid recorder limit")
			}
			return nil
		},
	}
	queueDone := make(chan error, 1)
	go func() { queueDone <- app.RunExports(ctx) }()
	defer func() {
		cancel()
		if err := <-queueDone; err != nil {
			t.Errorf("export worker: %v", err)
		}
	}()
	web := httptest.NewServer(app)
	defer web.Close()
	cmd := exec.CommandContext(ctx, "node", "testdata/ui.js", web.URL, language)
	cmd.Env = append(os.Environ(), "TZ=UTC", "OASA_BROWSER_PASSWORD="+password)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser test: %v\n%s", err, output)
	}
}

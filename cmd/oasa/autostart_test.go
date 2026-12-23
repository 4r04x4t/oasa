package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/usage"
)

// A station marked "Start when the server starts" that a cap or a limit
// refuses at startup gets a saved start request, so it is tried again until
// there is room. A station that was started keeps following the mark.
func TestAutostartRefusedAtStartupIsTriedAgain(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	source := httptest.NewServer(http.NotFoundHandler())
	defer source.Close()
	for _, c := range []struct {
		name string
		set  func(*config)
		want string
	}{
		{"storage cap", func(c *config) {
			c.usage = usage.Config{StorageCap: 1, StorageAction: usage.ActionStop, Enforce: usage.EnforceWarn, ResetDay: 1}
		}, "1,2"},
		{"recorder limit", func(c *config) { c.limits = recorder.Limits{MaxRecorders: 1} }, "2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			storage := t.TempDir()
			db, err := server.OpenDatabase(ctx, storage)
			if err != nil {
				t.Fatal(err)
			}
			// Two stations of a migrated database: marked, no start request.
			_, err = db.Exec(`INSERT INTO stations(id,name,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,is_recording,created_at)
				VALUES(1,'a','a',?1,'transcode','mp3','64k',5,1,30,0,'x'),(2,'b','b',?1,'transcode','mp3','64k',5,1,30,0,'x')`, source.URL)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			cfg := config{storage: storage, ffmpeg: "ffmpeg", ffprobe: "ffprobe", autoStart: true,
				adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long"}
			c.set(&cfg)
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg, listener, runHooks{}) }()
			// The API answers once the autostart is over.
			client := &http.Client{Timeout: time.Minute}
			resp, err := client.Get("http://" + listener.Addr().String() + "/api/health")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if db, err = server.OpenDatabase(context.Background(), storage); err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var requests string
			if err := db.QueryRow(`SELECT COALESCE(group_concat(station_id),'') FROM (SELECT station_id FROM go_station_intents
				WHERE desired=1 ORDER BY station_id)`).Scan(&requests); err != nil {
				t.Fatal(err)
			}
			if requests != c.want {
				t.Errorf("start requests of stations %q, want %q", requests, c.want)
			}
		})
	}
}

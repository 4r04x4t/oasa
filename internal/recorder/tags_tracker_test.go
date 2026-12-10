package recorder

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// The capture runs with -icy 0 and -map_metadata -1, so titles never reach
// the segments. Metadata-dynamics does not read them from there: the title
// tracker keeps its own connection, asks for inline ICY titles and stores
// them while the recorder captures the same stream without them.
func TestTrackerKeepsTitlesWhileCaptureDropsSourceTags(t *testing.T) {
	db, root, _ := salvageFixture(t)
	if _, err := db.Exec(`CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, source, "30")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	const metaint = 4000
	var withTitles, withoutTitles atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		icy := r.Header.Get("Icy-MetaData") == "1"
		if icy {
			withTitles.Add(1)
		} else {
			withoutTitles.Add(1)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		if icy {
			w.Header().Set("icy-metaint", fmt.Sprint(metaint))
		}
		sent := 0
		block := []byte("StreamTitle='Live Artist - Live Title';")
		meta := append([]byte{byte((len(block) + 15) / 16)}, block...)
		meta = append(meta, make([]byte, int(meta[0])*16-len(block))...)
		pace(w, r, data, 0, 8000, func(p []byte) error {
			for len(p) > 0 {
				n := len(p)
				if icy {
					n = min(n, metaint-sent%metaint)
				}
				if _, err := w.Write(p[:n]); err != nil {
					return err
				}
				sent += n
				p = p[n:]
				if icy && sent%metaint == 0 {
					if _, err := w.Write(meta); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := NewManager(ctx, db, "", "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	run := &runningStation{}
	manager.runs[1] = run
	manager.startMetadata(ctx, 1, server.URL, "", run)

	w := Worker{DB: db, Root: filepath.Join(root, "recordings"), StallAfter: 10 * time.Second}
	station := Station{ID: 1, Slug: "titles", URL: server.URL, Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 2}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()

	// Wait for the title and for a few closed segments.
	started := time.Now()
	deadline := started.Add(10 * time.Second)
	for {
		_, track, _ := manager.CurrentTrack(1)
		if track != nil && track.Raw == "Live Artist - Live Title" && time.Since(started) > 5*time.Second {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			run.metaWG.Wait()
			<-done
			t.Fatalf("the tracker did not report the title: %+v", track)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	run.metaWG.Wait()

	if withTitles.Load() == 0 || withoutTitles.Load() == 0 {
		t.Fatalf("connections with titles=%d without=%d; want the tracker's and the capture's", withTitles.Load(), withoutTitles.Load())
	}
	var stored int
	if err := db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE station_id=1 AND artist='Live Artist' AND title='Live Title'`).Scan(&stored); err != nil || stored != 1 {
		t.Fatalf("stored titles=%d err=%v", stored, err)
	}
	segments, err := archive.Segments(context.Background(), db, 1)
	if err != nil || len(segments) == 0 {
		t.Fatalf("segments=%v err=%v", segments, err)
	}
	for _, segment := range segments {
		raw, err := os.ReadFile(segment.Path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("Live Title")) {
			t.Errorf("%s contains the stream title", filepath.Base(segment.Path))
		}
	}
}

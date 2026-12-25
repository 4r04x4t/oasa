package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// icyBlock is four audio bytes and a metadata block naming title, for
// icy-metaint 4.
func icyBlock(title string) string {
	meta := "StreamTitle='" + title + "';"
	blocks := (len(meta) + 15) / 16
	return "abcd" + string(rune(blocks)) + meta + strings.Repeat("\x00", blocks*16-len(meta))
}

// lockWrites holds the write lock of db's file, as a writer stuck on a busy
// disk does, until unlock is called. db itself gives up on it quickly.
func lockWrites(t *testing.T, db *sql.DB) (unlock func()) {
	t.Helper()
	db.SetMaxOpenConns(1)
	var seq int
	var name, path string
	if err := db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA busy_timeout=50"); err != nil {
		t.Fatal(err)
	}
	holder, err := sql.Open("sqlite3", path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := holder.Begin()
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		_ = tx.Rollback()
		_ = holder.Close()
	}
}

func waitTrack(t *testing.T, manager *Manager, title string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		state, track, problem := manager.CurrentTrack(1)
		if track != nil && track.Raw == title {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("title %q not read: state=%s track=%+v error=%s", title, state, track, problem)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stopMetadata stops the title connection the way a capture leaving
// "recording" does.
func stopMetadata(manager *Manager, run *runningStation) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	run.metaCancel()
	run.metaCancel = nil
	run.metaGeneration++
}

// A title the database did not take is not lost when the capture leaves
// "recording", even if the database stays locked for longer than the
// stopping tracker retries: the station's next tracker stores it.
func TestTitleQueuedBeforeCaptureRestartIsStored(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		title := "After"
		if requests.Add(1) == 1 {
			title = "Before"
		}
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write([]byte(icyBlock(title)))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := NewManager(ctx, db, "", "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	run := &runningStation{}
	manager.runs[1] = run
	unlock := lockWrites(t, db)
	manager.startMetadata(ctx, 1, server.URL, "", run)
	waitTrack(t, manager, "Before")
	stopMetadata(manager, run)
	run.metaWG.Wait()
	unlock()
	manager.startMetadata(ctx, 1, server.URL, "", run)
	waitTrack(t, manager, "After")
	cancel()
	run.metaWG.Wait()
	for _, title := range []string{"Before", "After"} {
		if n := count(t, db, "SELECT count(*) FROM metadata_logs WHERE raw_text='"+title+"'"); n != 1 {
			t.Fatalf("%q stored %d times", title, n)
		}
	}
}

// Stopping a station while the database is locked retries for a while instead
// of dropping the queued titles.
func TestStopRetriesQueuedTitlesWhileDatabaseIsLocked(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "4")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(icyBlock("Last")))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	manager := NewManager(context.Background(), db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	unlock := lockWrites(t, db)
	close(release)
	waitTrack(t, manager, "Last")
	go func() {
		time.Sleep(7 * time.Second) // past one busy timeout
		unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := manager.Stop(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM metadata_logs WHERE raw_text='Last'"); n != 1 {
		t.Fatalf("title stored %d times", n)
	}
}

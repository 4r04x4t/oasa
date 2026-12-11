package recorder

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestStatusSourcedTitlesOnlyStation: a metadata-only station whose titles
// come from the observed status page opens no audio connection; when the
// status has no title it reads the stream (audio discarded) and stops again
// when the status has a title.
func TestStatusSourcedTitlesOnlyStation(t *testing.T) {
	var connections, open atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		open.Add(1)
		defer open.Add(-1)
		w.Header().Set("icy-metaint", "8")
		w.Header().Set("Content-Type", "audio/mpeg")
		text := "StreamTitle='Stream - Fallback';"
		size := (len(text) + 15) / 16
		_, _ = w.Write([]byte("audio..." + string([]byte{byte(size)}) + text + strings.Repeat("\x00", size*16-len(text))))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	root := t.TempDir()
	ctx := context.Background()
	manager := NewManager(ctx, db, root, "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	var asked atomic.Int32
	manager.TitleSource = func(_ context.Context, id int64) (string, string, error) {
		asked.Add(1)
		return TitleSourceStatus, "Artist - Song", nil
	}
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	if asked.Load() != 1 {
		t.Fatal("the title source was not consulted")
	}
	status := manager.Status(1)
	if status.State != StateTracking || status.Capture != "metadata" || status.MetadataSource != metadata.SourceStatus {
		t.Fatalf("status %+v", status)
	}
	count := func(query string) int {
		var n int
		_ = db.QueryRow(query).Scan(&n)
		return n
	}
	// The current title of the mount is stored at the start.
	waitFor(t, "the start title", func() bool {
		return count(`SELECT count(*) FROM metadata_logs WHERE source='icecast-status' AND artist='Artist' AND title='Song'`) == 1
	})
	handled, err := manager.ObserveStatusTitle(ctx, 1, "Jingle 2", time.Now())
	if err != nil || !handled {
		t.Fatalf("%v %v", handled, err)
	}
	if count(`SELECT count(*) FROM metadata_logs WHERE raw_text='Jingle 2' AND ignored=1 AND source='icecast-status'`) != 1 {
		t.Fatal("the ignore list was not applied to status titles")
	}
	if _, err := manager.ObserveStatusTitle(ctx, 1, "Next - One", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, track, _ := manager.CurrentTrack(1); track == nil || track.Raw != "Next - One" {
		t.Fatalf("current track %+v", track)
	}
	time.Sleep(100 * time.Millisecond)
	if connections.Load() != 0 {
		t.Fatalf("%d audio connections with status titles", connections.Load())
	}
	if count(`SELECT count(*) FROM go_metadata_coverage WHERE station_id=1`) != 1 {
		t.Fatal("no coverage for the status titles")
	}

	// No title in the status: the stream fallback runs.
	manager.StatusTitleMissing(1, true)
	manager.StatusTitleMissing(1, true) // repeats are ignored
	waitFor(t, "the fallback title", func() bool {
		return count(`SELECT count(*) FROM metadata_logs WHERE raw_text='Stream - Fallback' AND source='icy'`) == 1
	})
	if connections.Load() != 1 {
		t.Fatalf("%d fallback connections", connections.Load())
	}
	if source := manager.Status(1).MetadataSource; source != metadata.SourceICY {
		t.Fatalf("fallback source %q", source)
	}

	// A status title again: the stream connection closes.
	if handled, err := manager.ObserveStatusTitle(ctx, 1, "Back - Again", time.Now()); err != nil || !handled {
		t.Fatalf("%v %v", handled, err)
	}
	waitFor(t, "the fallback to close", func() bool { return open.Load() == 0 })
	status = manager.Status(1)
	if status.MetadataSource != metadata.SourceStatus || status.CurrentTrack == nil || status.CurrentTrack.Raw != "Back - Again" {
		t.Fatalf("status after the fallback %+v", status)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := manager.Stop(stopCtx, 1); err != nil {
		t.Fatal(err)
	}
	if connections.Load() != 1 {
		t.Fatalf("%d connections in all", connections.Load())
	}
	text := checkNoAudio(t, db, root)
	for _, want := range []string{"\tArtist - Song", "\tNext - One", "\tStream - Fallback", "\tBack - Again"} {
		if !strings.Contains(text, want) {
			t.Fatalf("title log lacks %q:\n%s", want, text)
		}
	}
	// A stopped station leaves status titles to the caller.
	if handled, err := manager.ObserveStatusTitle(ctx, 1, "Later", time.Now()); handled || err != nil {
		t.Fatalf("stopped station: %v %v", handled, err)
	}
}

func TestStatusTitleRecoveryCarriesUnchangedTrack(t *testing.T) {
	opened := make(chan struct{})
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(opened)
		<-r.Context().Done()
	}))
	defer stream.Close()
	db := titlesOnlyDB(t, stream.URL, "timestamps")
	ctx := context.Background()
	manager := NewManager(ctx, db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true
	manager.TitleSource = func(context.Context, int64) (string, string, error) {
		return TitleSourceStatus, "Artist - Song", nil
	}
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := manager.Stop(stopCtx, 1); err != nil {
			t.Error(err)
		}
	}()
	waitFor(t, "initial status title", func() bool {
		var count int
		return db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE raw_text='Artist - Song'`).Scan(&count) == nil && count == 1
	})
	manager.StatusTitleMissing(1, true)
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("fallback did not connect")
	}
	if handled, err := manager.ObserveStatusTitle(ctx, 1, "Artist - Song", time.Now()); err != nil || !handled {
		t.Fatalf("recovery: handled=%v error=%v", handled, err)
	}
	status := manager.Status(1)
	if status.MetadataSource != metadata.SourceStatus || status.CurrentTrack == nil ||
		status.CurrentTrack.Raw != "Artist - Song" {
		t.Fatalf("recovered status: %+v", status)
	}
	var count, carried int
	if err := db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE raw_text='Artist - Song'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM go_metadata_coverage WHERE carried_id IS NOT NULL`).Scan(&carried); err != nil {
		t.Fatal(err)
	}
	if count != 1 || carried != 1 {
		t.Fatalf("track entries=%d carried coverage=%d", count, carried)
	}
}

// TestStreamSourcedTitlesOnlyIgnoresStatusTitles: a running station with its
// own stream connection keeps its stream titles.
func TestStreamSourcedTitlesOnlyIgnoresStatusTitles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "8")
		_, _ = w.Write([]byte("audio..."))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	manager := NewManager(context.Background(), db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	manager.TitleSource = func(context.Context, int64) (string, string, error) { return TitleSourceStream, "", nil }
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	defer manager.StopAll(context.Background())
	handled, err := manager.ObserveStatusTitle(context.Background(), 1, "Status - Title", time.Now())
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM metadata_logs`).Scan(&n)
	if !handled || err != nil || n != 0 {
		t.Fatalf("%v %v %d", handled, err, n)
	}
	manager.StatusTitleMissing(1, true) // not a status station: nothing happens
	if source := manager.Status(1).MetadataSource; source == metadata.SourceStatus {
		t.Fatal("stream station switched to status titles")
	}
}

// TestStatusSourcedStartWithoutTitle: a status-sourced station started while
// the status has no usable title reads the stream at once, without waiting
// for a poll to say so (a 304 poll never does).
func TestStatusSourcedStartWithoutTitle(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connections.Add(1)
		w.Header().Set("icy-metaint", "8")
		text := "StreamTitle='Stream - Start';"
		size := (len(text) + 15) / 16
		_, _ = w.Write([]byte("audio..." + string([]byte{byte(size)}) + text + strings.Repeat("\x00", size*16-len(text))))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	ctx := context.Background()
	manager := NewManager(ctx, db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	manager.TitleSource = func(context.Context, int64) (string, string, error) { return TitleSourceStatus, "", nil }
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	defer manager.StopAll(ctx)
	waitFor(t, "the stream title", func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE raw_text='Stream - Start' AND source='icy'`).Scan(&n)
		return n == 1
	})
	if connections.Load() != 1 {
		t.Fatalf("%d connections", connections.Load())
	}
}

// TestStatusTitlesDuringStop: status titles and fallback switches that race
// with the station's stop never write after the teardown (run with -race).
func TestStatusTitlesDuringStop(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "8")
		_, _ = w.Write([]byte("audio..."))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db := titlesOnlyDB(t, server.URL, "timestamps")
	ctx := context.Background()
	root := t.TempDir()
	manager := NewManager(ctx, db, root, "missing-ffmpeg", "missing-ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	manager.TitleSource = func(context.Context, int64) (string, string, error) { return TitleSourceStatus, "First - One", nil }
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			if handled, _ := manager.ObserveStatusTitle(ctx, 1, "Title - "+string(rune('a'+i%26)), time.Now()); !handled {
				return
			}
			manager.StatusTitleMissing(1, i%3 == 0)
		}
	}()
	time.Sleep(20 * time.Millisecond)
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := manager.Stop(stopCtx, 1); err != nil {
		t.Fatal(err)
	}
	<-done
	// Once stopped, titles are left to the caller.
	if handled, err := manager.ObserveStatusTitle(ctx, 1, "Late - Title", time.Now()); handled || err != nil {
		t.Fatalf("stopped station: %v %v", handled, err)
	}
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM metadata_logs WHERE raw_text='Late - Title'`).Scan(&n)
	if n != 0 {
		t.Fatal("a title was stored for a stopped station")
	}
}

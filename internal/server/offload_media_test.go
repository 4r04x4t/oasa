package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

// offloadedDay is dailyFixture with every segment finalized, offloaded to a
// fake S3 and removed locally.
func offloadedDay(t *testing.T) (*Server, time.Time, map[int64]string) {
	s, day, paths, _ := offloadedDayS3(t)
	return s, day, paths
}

func offloadedDayS3(t *testing.T) (*Server, time.Time, map[int64]string, *destinationtest.FakeS3) {
	t.Helper()
	s, day := dailyFixture(t)
	rows, err := s.DB.Query(`SELECT id,filepath FROM segments ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{}
	for rows.Next() {
		var id int64
		var path string
		rows.Scan(&id, &path)
		paths[id] = path
	}
	rows.Close()
	for id, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		s.DB.Exec(`UPDATE segments SET size_bytes=? WHERE id=?`, info.Size(), id)
		s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`, id, info.Size(), info.ModTime().UnixNano())
	}
	fake, _ := fakeDestinations(t, s, "download")
	s.Offload = &OffloadConfig{Store: s.Destinations["s3"], Destination: "s3", DeleteLocal: true, Backfill: true, CacheBytes: 1 << 30}
	if err := s.OffloadPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, path := range paths {
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("segment %d was not removed locally", id)
		}
	}
	return s, day, paths, fake
}

func probeOK(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).CombinedOutput(); err != nil ||
		strings.TrimSpace(string(out)) == "" {
		t.Fatalf("not valid audio: %v %s", err, out)
	}
}

func TestExportOfRemoteSegments(t *testing.T) {
	s, day, _ := offloadedDay(t)
	out, _ := filepath.Abs(filepath.Join(s.Exports, "go-remote.mp3"))
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,bitrate,output_path,status,created_at)
		VALUES('go-remote',1,'Remote',?,?,'mp3','128k',?,'pending','x')`, day.Add(500*time.Millisecond).Format(time.RFC3339Nano),
		day.Add(5*time.Second).Format(time.RFC3339Nano), out); err != nil {
		t.Fatal(err)
	}
	if err := s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, path string
	var message *string
	s.DB.QueryRow(`SELECT status,COALESCE(output_path,''),error_msg FROM export_jobs WHERE id='go-remote'`).Scan(&status, &path, &message)
	if status != "completed" {
		t.Fatalf("export %s %v", status, message)
	}
	probeOK(t, path)
}

func TestDailyRenderOfRemoteSegments(t *testing.T) {
	s, _, _ := offloadedDay(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "local" {
		t.Fatalf("day %s: %s", status, message)
	}
	var path string
	s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE filename LIKE '%.flac'`).Scan(&path)
	probeOK(t, path)
}

func TestArchiveUploadOfRemoteSegment(t *testing.T) {
	s, _, paths := offloadedDay(t)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	fake := &fakeArchive{}
	s.Archive = fake
	req := httptest.NewRequest(http.MethodPost, "http://example.test/api/segments/1/publish",
		strings.NewReader(`{"item_id":"example-item","title":"Test","description":"Example","rights_confirmed":true}`))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	req.Header.Set("Origin", "http://example.test")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("publish %d %s", w.Code, w.Body)
	}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, message string
	s.DB.QueryRow(`SELECT status,error FROM go_archive_segment_jobs`).Scan(&status, &message)
	if status != "staged" || fake.uploads != 1 {
		t.Fatalf("upload of a remote segment: %s %s uploads=%d", status, message, fake.uploads)
	}
	if _, err := os.Stat(paths[1]); err != nil {
		t.Fatal("the hydrated copy is missing")
	}
}

func TestConcurrentMaterializeDownloadsOnce(t *testing.T) {
	s, _, paths, fake := offloadedDayS3(t)
	gets := func() int {
		n := 0
		for _, r := range fake.Requests() {
			if strings.HasPrefix(r, "GET /test-bucket/oasa/segments/") {
				n++
			}
		}
		return n
	}
	before := gets()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := s.materialize(context.Background(), []archive.Segment{{ID: 2, Path: paths[2]}, {ID: 3, Path: paths[3]}})
			if err == nil {
				release()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []int64{2, 3} {
		probeOK(t, paths[id])
	}
	if n := gets() - before; n != 2 {
		t.Fatalf("%d downloads for 2 segments", n)
	}
	if s.pinned(2) || s.pinned(3) {
		t.Fatal("pins left after release")
	}
}

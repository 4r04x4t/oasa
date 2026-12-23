package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

// slowArchive looks at the interface's upload state while a file is sent.
type slowArchive struct {
	*updatingArchive
	during func(opts internetarchive.UploadOptions)
}

func (a slowArchive) UploadWith(ctx context.Context, item, name, path string, m internetarchive.Metadata, opts internetarchive.UploadOptions) error {
	a.during(opts)
	return a.updatingArchive.UploadWith(ctx, item, name, path, m, opts)
}

func TestChosenPartIsUploadedWhenItsClipIsFinished(t *testing.T) {
	env := newClipTestEnv(t)
	ctx := context.Background()
	archive := slowArchive{updatingArchive: newUpdatingArchive()}
	env.s.Archive = archive
	for i, path := range recordFixture(t, env.rec, "seg", "libmp3lame", ".mp3", "mp3", nil, 2) {
		env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
	}
	part := func(from, to time.Duration, publish string) (int, string) {
		w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, from, to, `"format":"opus","bitrate":"64k","title":"Part","publish":`+publish), "admin")
		var job map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &job)
		return w.Code, job["id"]
	}
	jobs := func() (n int) {
		t.Helper()
		if err := env.db.QueryRow(`SELECT count(*) FROM go_archive_jobs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	overview := func() map[string]any {
		t.Helper()
		view, err := env.s.uploadsOverview(ctx, env.db, true)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	good := `{"item_id":"radio-20260101-1200","title":"Radio","description":"","rights_confirmed":true}`
	// Refused at once: no rights, a bad item, a range with a gap. Nothing is made.
	for _, tc := range []struct {
		from, to time.Duration
		publish  string
	}{
		{0, 3 * time.Second, strings.Replace(good, `:true`, `:false`, 1)},
		{0, 3 * time.Second, strings.Replace(good, `radio-2026`, `Radio 2026`, 1)},
		{0, 9 * time.Second, good},
	} {
		if code, _ := part(tc.from, tc.to, tc.publish); code != http.StatusBadRequest {
			t.Errorf("%s: %d", tc.publish, code)
		}
	}
	code, clip := part(500*time.Millisecond, 3500*time.Millisecond, good)
	if code != http.StatusAccepted {
		t.Fatal(code)
	}
	if list := overview()["requested"].([]map[string]any); len(list) != 1 || list[0]["id"] != clip || list[0]["status"] != "pending" || jobs() != 0 {
		t.Fatalf("before the clip is finished: %v, %d jobs", list, jobs())
	}
	if err := env.s.processNextExport(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.s.publishFinishedClips(ctx); err != nil {
		t.Fatal(err)
	}
	var item, status string
	if err := env.db.QueryRow(`SELECT item_id,status FROM go_archive_jobs WHERE export_id=?`, clip).Scan(&item, &status); err != nil || item != "radio-20260101-1200" || status != "pending" {
		t.Fatalf("%s %s %v", item, status, err)
	}
	if list := overview()["requested"].([]map[string]any); len(list) != 0 {
		t.Errorf("still requested: %v", list)
	}
	// While it is sent, the interface knows how much is done.
	seen := false
	archive.during = func(opts internetarchive.UploadOptions) {
		opts.Progress(1000)
		current, _ := overview()["queue"].(map[string]any)["current"].(map[string]any)
		seen = current["sent_bytes"] == int64(1000) && current["size_bytes"].(int64) > 1000 && current["station_id"] == int64(1)
		if !seen {
			t.Errorf("current upload %v", current)
		}
	}
	env.s.Archive = archive
	if _, err := env.s.uploadNextArchiveFile(ctx); err != nil {
		t.Fatal(err)
	}
	if !seen || overview()["queue"].(map[string]any)["current"] != nil || len(archive.uploads) != 1 {
		t.Errorf("seen %v, uploads %v", seen, archive.uploads)
	}
	// A clip that fails is never uploaded, and the interface can say so.
	_, broken := part(0, 1500*time.Millisecond, strings.Replace(good, "1200", "1300", 1))
	segments, _ := os.ReadDir(env.rec)
	for _, entry := range segments {
		_ = os.RemoveAll(env.rec + "/" + entry.Name())
	}
	_ = env.s.processNextExport(ctx)
	if err := env.s.publishFinishedClips(ctx); err != nil {
		t.Fatal(err)
	}
	if list := overview()["requested"].([]map[string]any); len(list) != 1 || list[0]["id"] != broken || list[0]["status"] != "failed" || jobs() != 1 {
		t.Errorf("after the failure: %v, %d jobs", list, jobs())
	}
}

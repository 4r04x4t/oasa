package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type clipTestEnv struct {
	s                 *Server
	db                *sql.DB
	dir, rec, exports string
	nextSegment       int64
}

func newClipTestEnv(t *testing.T) *clipTestEnv {
	t.Helper()
	dir := t.TempDir()
	env := &clipTestEnv{dir: dir, rec: filepath.Join(dir, "recordings"), exports: filepath.Join(dir, "exports"), nextSegment: 1}
	if err := os.MkdirAll(env.rec, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	env.db = db
	for id := 1; id <= 3; id++ {
		if _, err := db.Exec(`INSERT INTO stations (id,name,slug,stream_url,created_at) VALUES (?,?,?,'https://invalid.example','2026-01-01T00:00:00Z')`,
			id, "Test "+strconv.Itoa(id), []string{"", "test", "second", "third"}[id]); err != nil {
			t.Fatal(err)
		}
	}
	env.s = New(db, env.rec, env.exports, false)
	env.s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	env.s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return env
}

func (env *clipTestEnv) call(method, path, body, who string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	if who != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: who})
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Origin", "http://example.test")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	env.s.ServeHTTP(w, req)
	return w
}

// addSegment indexes path for station from start for length.
func (env *clipTestEnv) addSegment(t *testing.T, station int64, path string, start time.Time, length time.Duration) int64 {
	t.Helper()
	id := env.nextSegment
	env.nextSegment++
	size := int64(0)
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	}
	if _, err := env.db.Exec(`INSERT INTO segments (id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,'completed',?)`, id, station, filepath.Base(path), path, start.Format(time.RFC3339Nano),
		start.Add(length).Format(time.RFC3339Nano), length.Seconds(), size, strings.TrimPrefix(filepath.Ext(path), "."), start.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	return id
}

// recordFixture writes count 2-second segments of a sine with encoder the
// way the recorder does, and returns their paths.
func recordFixture(t *testing.T, dir, prefix, encoder, ext, muxer string, extra []string, count int) []string {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=6"}
	args = append(args, extra...)
	args = append(args, "-c:a", encoder, "-f", "segment", "-segment_time", "2", "-reset_timestamps", "1",
		"-segment_format", muxer, filepath.Join(dir, prefix+"%d"+ext))
	if output, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	var paths []string
	for i := 0; i < count; i++ {
		paths = append(paths, filepath.Join(dir, prefix+strconv.Itoa(i)+ext))
	}
	return paths
}

var clipBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func clipBody(station int, from, to time.Duration, extra string) string {
	body := fmt.Sprintf(`{"station_id":%d,"start_time":%q,"end_time":%q`, station,
		clipBase.Add(from).Format(time.RFC3339Nano), clipBase.Add(to).Format(time.RFC3339Nano))
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

func TestCreateExportValidatesOptions(t *testing.T) {
	env := newClipTestEnv(t)
	for i, ext := range []string{".mp3", ".aac"} {
		path := filepath.Join(env.rec, "one"+ext)
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*10*time.Second), 10*time.Second)
		path = filepath.Join(env.rec, "two"+strconv.Itoa(i)+".aac")
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		env.addSegment(t, 2, path, clipBase.Add(time.Duration(i)*10*time.Second), 10*time.Second)
	}
	wav := filepath.Join(env.rec, "three.wav")
	if err := os.WriteFile(wav, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	env.addSegment(t, 3, wav, clipBase, 10*time.Second)
	for _, test := range []struct {
		body, detail string
	}{
		{clipBody(1, 0, 5*time.Second, `"format":"mp3","bitrate":"320k","sample_rate":22050`), "This bit rate is not available for the chosen format"},
		{clipBody(1, 0, 5*time.Second, `"format":"mp3","bitrate":"128"`), "This bit rate is not available for the chosen format"},
		{clipBody(1, 0, 5*time.Second, `"format":"flac","bitrate":"128k"`), "This bit rate is not available for the chosen format"},
		{clipBody(1, 0, 5*time.Second, `"format":"opus","sample_rate":44100`), "This sample rate is not available for the chosen format"},
		{clipBody(1, 0, 5*time.Second, `"format":"mp3","channels":"surround"`), "Invalid channel setting"},
		{clipBody(1, 0, 5*time.Second, `"format":"copy","channels":"mono"`), "The original format cannot be combined with conversion settings"},
		{clipBody(1, 0, 5*time.Second, `"format":"copy","bitrate":"128k"`), "The original format cannot be combined with conversion settings"},
		{clipBody(1, 0, 5*time.Second, `"format":"copy","sample_rate":44100`), "The original format cannot be combined with conversion settings"},
		{clipBody(1, 0, 5*time.Second, `"format":"wav"`), "Invalid time range or format"},
		{clipBody(1, 5*time.Second, 15*time.Second, `"format":"copy"`), "The selected recordings use more than one format; choose MP3, Opus or FLAC"},
		{clipBody(3, 0, 5*time.Second, `"format":"copy"`), "Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC"},
		{clipBody(1, 15*time.Second, 25*time.Second, `"format":"mp3"`), "The selected time range is incomplete or has too many segments"},
	} {
		w := env.call(http.MethodPost, "/api/exports/slice", test.body, "admin")
		var failure struct {
			Detail string `json:"detail"`
		}
		if w.Code != http.StatusBadRequest || json.Unmarshal(w.Body.Bytes(), &failure) != nil || failure.Detail != test.detail {
			t.Errorf("%s: %d %s", test.body, w.Code, w.Body)
		}
	}
	queue := func(body string) map[string]string {
		t.Helper()
		w := env.call(http.MethodPost, "/api/exports/slice", body, "admin")
		var job map[string]string
		if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &job) != nil || job["id"] == "" {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
		return job
	}
	job := queue(clipBody(1, 0, 5*time.Second, `"format":"mp3","bitrate":"128k","channels":"mono"`))
	var bitrate, channels, sourceExt, filename string
	var rate int
	if err := env.db.QueryRow(`SELECT e.bitrate,o.channels,o.sample_rate,o.source_extension,e.output_filename FROM export_jobs e
		JOIN go_export_options o ON o.job_id=e.id WHERE e.id=?`, job["id"]).Scan(&bitrate, &channels, &rate, &sourceExt, &filename); err != nil ||
		bitrate != "128k" || channels != "mono" || rate != 0 || sourceExt != "" || filename != job["id"]+".mp3" || job["extension"] != ".mp3" {
		t.Fatalf("mp3 job: %q %q %d %q %q %v", bitrate, channels, rate, sourceExt, filename, err)
	}
	job = queue(clipBody(2, 5*time.Second, 15*time.Second, `"format":"copy"`))
	if job["format"] != "copy" || job["extension"] != ".aac" {
		t.Fatalf("copy job: %v", job)
	}
	var path string
	if err := env.db.QueryRow(`SELECT e.bitrate,e.output_filename,e.output_path,o.source_extension FROM export_jobs e
		JOIN go_export_options o ON o.job_id=e.id WHERE e.id=?`, job["id"]).Scan(&bitrate, &filename, &path, &sourceExt); err != nil ||
		bitrate != "" || filename != job["id"]+".aac" || filepath.Base(path) != filename || sourceExt != ".aac" {
		t.Fatalf("copy job stored %q %q %q %q %v", bitrate, filename, path, sourceExt, err)
	}
	job = queue(clipBody(1, 0, 5*time.Second, `"format":"opus"`))
	if err := env.db.QueryRow(`SELECT bitrate FROM export_jobs WHERE id=?`, job["id"]).Scan(&bitrate); err != nil || bitrate != "96k" {
		t.Fatalf("opus default bit rate %q %v", bitrate, err)
	}
	if w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 0, 5*time.Second, `"format":"mp3"`), "viewer"); w.Code != http.StatusForbidden {
		t.Fatalf("viewer clip=%d", w.Code)
	}
	w := env.call(http.MethodGet, "/api/exports/options", "", "viewer")
	var options struct {
		Formats []struct {
			ID             string   `json:"id"`
			Bitrates       []string `json:"bitrates"`
			DefaultBitrate string   `json:"default_bitrate"`
			SampleRates    []int    `json:"sample_rates"`
			Channels       []string `json:"channels"`
		} `json:"formats"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &options) != nil || len(options.Formats) != 4 ||
		options.Formats[1].ID != "opus" || options.Formats[1].DefaultBitrate != "96k" || len(options.Formats[1].SampleRates) != 0 ||
		options.Formats[3].ID != "copy" || len(options.Formats[3].Channels) != 1 || options.Formats[2].Bitrates == nil {
		t.Fatalf("options: %d %s", w.Code, w.Body)
	}
	w = env.call(http.MethodGet, "/api/exports", "", "viewer")
	var list struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Jobs) != 3 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	found := false
	for _, listed := range list.Jobs {
		if listed["format"] == "copy" {
			found = listed["extension"] == ".aac" && listed["content_type"] == "audio/aac" && listed["bitrate"] == "" && listed["channels"] == "keep"
		}
	}
	if !found {
		t.Fatalf("copy job not listed correctly: %s", w.Body)
	}
	for i := 0; i < 97; i++ {
		if _, err := env.db.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,format,status,created_at)
			VALUES(?,1,'2026-01-01T00:00:00Z','2026-01-01T00:00:01Z','mp3','pending','2026-01-01T00:00:00Z')`, "go-filler-"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 0, 5*time.Second, `"format":"mp3"`), "admin"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("full queue=%d %s", w.Code, w.Body)
	}
	var orphans int
	if err := env.db.QueryRow(`SELECT count(*) FROM go_export_options o LEFT JOIN export_jobs e ON e.id=o.job_id WHERE e.id IS NULL`).Scan(&orphans); err != nil || orphans != 0 {
		t.Fatalf("orphan options=%d %v", orphans, err)
	}
}

func TestQueuedCopyExportDownloadAndShare(t *testing.T) {
	env := newClipTestEnv(t)
	paths := recordFixture(t, env.rec, "seg", "aac", ".aac", "adts", nil, 2)
	for i, path := range paths {
		env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
	}
	w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 500*time.Millisecond, 3500*time.Millisecond, `"format":"copy","title":"Copy"`), "admin")
	var job map[string]string
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	if err := env.s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, message string
	if err := env.db.QueryRow("SELECT status,COALESCE(error_msg,'') FROM export_jobs WHERE id=?", job["id"]).Scan(&status, &message); err != nil || status != "completed" {
		t.Fatalf("status=%s %s %v", status, message, err)
	}
	w = env.call(http.MethodGet, "/api/exports/"+job["id"]+"/download", "", "viewer")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "audio/aac" ||
		w.Header().Get("Content-Disposition") != `attachment; filename=`+job["id"]+`.aac` {
		t.Fatalf("download: %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Header().Get("Content-Disposition"))
	}
	w = env.call(http.MethodPost, "/api/exports/"+job["id"]+"/share", `{"ttl_seconds":60}`, "admin")
	var share struct {
		Path string `json:"path"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &share) != nil {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	if w = env.call(http.MethodGet, share.Path, "", ""); w.Code != http.StatusOK || w.Header().Get("Content-Type") != "audio/aac" {
		t.Fatalf("shared: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	w = env.call(http.MethodGet, "/api/exports", "", "admin")
	if !strings.Contains(w.Body.String(), `"format":"copy"`) || !strings.Contains(w.Body.String(), `"extension":".aac"`) ||
		!strings.Contains(w.Body.String(), `"content_type":"audio/aac"`) {
		t.Fatalf("list: %s", w.Body)
	}
	// Archive.org receives the clip in its own container.
	fake := &fakeArchive{}
	env.s.Archive = fake
	payload := `{"item_id":"example-item","title":"Test","description":"Example","rights_confirmed":true}`
	if w = env.call(http.MethodPost, "/api/exports/"+job["id"]+"/publish", payload, "admin"); w.Code != http.StatusAccepted {
		t.Fatalf("publish: %d %s", w.Code, w.Body)
	}
	var archiveID, filename string
	if err := env.db.QueryRow("SELECT id,filename FROM go_archive_jobs WHERE export_id=?", job["id"]).Scan(&archiveID, &filename); err != nil ||
		filename != "oasa-"+archiveID+".aac" {
		t.Fatalf("archive file name %q %v", filename, err)
	}
	wavPath := filepath.Join(env.exports, "go-wav.wav")
	if err := os.WriteFile(wavPath, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,format,output_path,output_filename,status,created_at)
		VALUES('go-wav',1,'2026-01-01','2026-01-02','copy',?,'go-wav.wav','completed','2026-01-01')`, wavPath); err != nil {
		t.Fatal(err)
	}
	if w = env.call(http.MethodPost, "/api/exports/go-wav/publish", payload, "admin"); w.Code != http.StatusBadRequest {
		t.Fatalf("wav publish: %d %s", w.Code, w.Body)
	}
}

func TestCopyExportFailsWithSpecificMessage(t *testing.T) {
	env := newClipTestEnv(t)
	first := recordFixture(t, env.rec, "a", "libmp3lame", ".mp3", "mp3", []string{"-ac", "2", "-ar", "44100"}, 1)
	second := recordFixture(t, env.rec, "b", "libmp3lame", ".mp3", "mp3", []string{"-ac", "1", "-ar", "22050"}, 1)
	env.addSegment(t, 1, first[0], clipBase, 2*time.Second)
	env.addSegment(t, 1, second[0], clipBase.Add(2*time.Second), 2*time.Second)
	w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, time.Second, 3*time.Second, `"format":"copy"`), "admin")
	var job map[string]string
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	if err := env.s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, message string
	if err := env.db.QueryRow("SELECT status,error_msg FROM export_jobs WHERE id=?", job["id"]).Scan(&status, &message); err != nil ||
		status != "failed" || message != "The selected recordings use different codecs or audio settings; choose MP3, Opus or FLAC" {
		t.Fatalf("status=%s message=%q %v", status, message, err)
	}
	entries, err := os.ReadDir(env.exports)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("files left in the exports directory: %v", entries)
	}
	if got := exportFailure(fmt.Errorf("wrapped: %w", os.ErrNotExist)); got != "Export failed; details are in the server log" {
		t.Fatalf("generic failure %q", got)
	}
}

func TestOldExportJobsSurviveMigration(t *testing.T) {
	env := newClipTestEnv(t)
	paths := recordFixture(t, env.rec, "seg", "pcm_s16le", ".wav", "wav", nil, 2)
	for i, path := range paths {
		env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
	}
	// The schema from before clip options: no go_export_options.
	if _, err := env.db.Exec("DROP TABLE go_export_options"); err != nil {
		t.Fatal(err)
	}
	exports, err := filepath.Abs(env.exports)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(exports, 0700); err != nil {
		t.Fatal(err)
	}
	for _, job := range []struct{ id, format string }{{"go-oldmp3", "mp3"}, {"go-oldflac", "flac"}} {
		if _, err := env.db.Exec(`INSERT INTO export_jobs (id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,status,created_at)
			VALUES (?,1,'Old','2026-01-01T00:00:01Z','2026-01-01T00:00:03Z',?,'192k',?,?,'pending','2026-01-01T00:00:00Z')`,
			job.id, job.format, filepath.Join(exports, job.id+"."+job.format), job.id+"."+job.format); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.db.Exec(`INSERT INTO export_jobs (id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,status,created_at)
		VALUES ('legacy-1',1,'Legacy','2026-01-01T00:00:00Z','2026-01-01T00:00:01Z','mp3','128k','/legacy/x.mp3','x.mp3','pending','2025-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		rows, err := env.db.Query("SELECT id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,file_size,status,COALESCE(error_msg,''),created_at FROM export_jobs ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out strings.Builder
		for rows.Next() {
			values := make([]any, 13)
			pointers := make([]any, 13)
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		return out.String()
	}
	before := snapshot()
	env.db.Close()
	db, err := OpenDatabase(context.Background(), env.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	env.db = db
	env.s = New(db, env.rec, env.exports, false)
	var options int
	if err := db.QueryRow("SELECT count(*) FROM go_export_options").Scan(&options); err != nil || options != 0 {
		t.Fatalf("options table: %d %v", options, err)
	}
	if after := snapshot(); after != before {
		t.Fatalf("rows changed:\n%s\n%s", before, after)
	}
	for i := 0; i < 2; i++ {
		if err := env.s.processNextExport(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	var status, legacyStatus string
	for _, id := range []string{"go-oldmp3", "go-oldflac"} {
		if err := db.QueryRow("SELECT status FROM export_jobs WHERE id=?", id).Scan(&status); err != nil || status != "completed" {
			t.Fatalf("%s status=%s %v", id, status, err)
		}
	}
	if err := db.QueryRow("SELECT status FROM export_jobs WHERE id='legacy-1'").Scan(&legacyStatus); err != nil || legacyStatus != "pending" {
		t.Fatalf("legacy row touched: %s %v", legacyStatus, err)
	}
	output, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=bit_rate", "-of", "csv=p=0",
		filepath.Join(exports, "go-oldmp3.mp3")).Output()
	if err != nil {
		t.Fatal(err)
	}
	if rate, err := strconv.ParseFloat(strings.TrimSpace(string(output)), 64); err != nil || rate < 182000 || rate > 202000 {
		t.Fatalf("old job bit rate %q", output)
	}
}

func TestSegmentDownloadHeaders(t *testing.T) {
	env := newClipTestEnv(t)
	path := filepath.Join(env.rec, "part.wav")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	env.addSegment(t, 1, path, clipBase, 2*time.Second)
	for _, who := range []string{"admin", "viewer"} {
		w := env.call(http.MethodGet, "/api/timeshift/segment/1?download=1", "", who)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "audio/wav" ||
			w.Header().Get("Content-Disposition") != "attachment; filename=test_20260101T000000Z_1.wav" || w.Body.String() != "0123456789" {
			t.Fatalf("%s: %d %q %q", who, w.Code, w.Header().Get("Content-Type"), w.Header().Get("Content-Disposition"))
		}
	}
	if w := env.call(http.MethodGet, "/api/timeshift/segment/1", "", "viewer"); w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != "" {
		t.Fatalf("playback: %d %q", w.Code, w.Header().Get("Content-Disposition"))
	}
	if w := env.call(http.MethodHead, "/api/timeshift/segment/1?download=1", "", "viewer"); w.Code != http.StatusOK || w.Header().Get("Content-Disposition") == "" {
		t.Fatalf("head: %d", w.Code)
	}
	if w := env.call(http.MethodGet, "/api/timeshift/segment/1?download=1", "", "viewer", "Range", "bytes=2-4"); w.Code != http.StatusPartialContent || w.Body.String() != "234" {
		t.Fatalf("range: %d %q", w.Code, w.Body)
	}
	if w := env.call(http.MethodGet, "/api/timeshift/segment/99?download=1", "", "viewer"); w.Code != http.StatusNotFound {
		t.Fatalf("missing: %d", w.Code)
	}
	if w := env.call(http.MethodGet, "/api/timeshift/segment/1?download=1", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	if got := segmentDownloadName(`my "st" x`, clipBase, 7, ".MP3"); got != "my__st__x_20260101T000000Z_7.mp3" {
		t.Fatalf("sanitized name %q", got)
	}
	if got := segmentDownloadName("", clipBase, 7, ".aac"); got != "segment_20260101T000000Z_7.aac" {
		t.Fatalf("fallback name %q", got)
	}
	for ext, want := range map[string]string{".mp3": "audio/mpeg", ".opus": "audio/ogg", ".ogg": "audio/ogg", ".aac": "audio/aac",
		".m4a": "audio/mp4", ".flac": "audio/flac", ".wav": "audio/wav"} {
		if got, ok := audioContentType(ext); !ok || got != want {
			t.Errorf("%s: %q", ext, got)
		}
	}
	if _, ok := audioContentType(".txt"); ok {
		t.Error("text treated as audio")
	}
}

func TestTimelineSegmentFields(t *testing.T) {
	env := newClipTestEnv(t)
	path := filepath.Join(env.rec, "part.aac")
	if err := os.WriteFile(path, []byte("0123456789"), 0600); err != nil {
		t.Fatal(err)
	}
	env.addSegment(t, 1, path, clipBase, 2*time.Second)
	w := env.call(http.MethodGet, "/api/timeshift/timeline?station_id=1", "", "viewer")
	var data struct {
		Segments []map[string]any `json:"segments"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil || len(data.Segments) != 1 {
		t.Fatalf("timeline: %d %s", w.Code, w.Body)
	}
	segment := data.Segments[0]
	if segment["format"] != "aac" || segment["size_bytes"] != float64(10) || segment["download_url"] != "/api/timeshift/segment/1?download=1" {
		t.Fatalf("segment fields: %v", segment)
	}
	if _, ok := segment["filepath"]; ok || strings.Contains(w.Body.String(), env.rec) {
		t.Fatal("timeline exposes file paths")
	}
}

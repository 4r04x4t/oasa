package server

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRangeOffloadCopiesTitleLogs(t *testing.T) {
	f := offloadServer(t, "s3")
	s := f.s
	base := time.Date(2026, 3, 1, 6, 0, 0, 0, time.UTC)
	addOffloadSegment(t, s, base, []byte(strings.Repeat("a", 500)), false)
	s.Offload.Backfill = false
	dir := filepath.Join(s.Recordings, "radio", "metadata")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	log := []byte("06:00:00  Artist - Title\n")
	for _, day := range []string{"2026-03-01", "2026-03-02"} {
		if err := os.WriteFile(filepath.Join(dir, day+".txt"), log, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(start, end time.Time) {
		t.Helper()
		code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/offload",
			`{"station_id":1,"start":"`+start.Format(time.RFC3339)+`","end":"`+end.Format(time.RFC3339)+`","free_local":false,"password":"`+adminPassword+`"}`)
		if code != http.StatusAccepted {
			t.Fatalf("offload: %d %v", code, out)
		}
		op := out["op_id"].(string)
		for i := 0; i < 30; i++ {
			s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
			if err := s.managementPass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := s.uploadPending(context.Background(), 20); err != nil {
				t.Fatal(err)
			}
			if err := s.destinationPass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if status, _, _ := opState(t, s, op); status == "completed" || status == "failed" {
				break
			}
		}
		if status, _, message := opState(t, s, op); status != "completed" {
			t.Fatalf("op: %s %s", status, message)
		}
		if err := s.destinationPass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// The range covers 1 and 2 March; 2 March is today and is left out.
	run(base, base.Add(30*time.Hour))
	objects := f.s3.Objects()
	if !bytes.Equal(objects["oasa/metadata/radio/2026/2026-03-01.txt"], log) {
		t.Fatalf("title log not copied: %v", keysOf(objects))
	}
	if _, ok := objects["oasa/metadata/radio/2026/2026-03-02.txt"]; ok {
		t.Fatal("the log of the unfinished day was copied")
	}
	var copies int
	s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads WHERE source_kind='titlelog'`).Scan(&copies)
	// The unchanged log is not copied again; a changed one is.
	run(base, base.Add(time.Hour))
	var again int
	s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads WHERE source_kind='titlelog'`).Scan(&again)
	if copies != 1 || again != 1 {
		t.Fatalf("copies %d then %d", copies, again)
	}
	changed := append(log, []byte("07:00:00  Other - Song\n")...)
	if err := os.WriteFile(filepath.Join(dir, "2026-03-01.txt"), changed, 0600); err != nil {
		t.Fatal(err)
	}
	run(base, base.Add(time.Hour))
	if !bytes.Equal(f.s3.Objects()["oasa/metadata/radio/2026/2026-03-01.txt"], changed) {
		t.Fatal("the changed title log was not copied again")
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-03-01.txt")); err != nil {
		t.Fatal("offload removed the local title log")
	}
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestStationRenameMovesTitleLogsAndDayTextFiles(t *testing.T) {
	s := manageServer(t)
	s.Recorders = &fakeRecorder{state: "stopped"}
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
	logDir := filepath.Join(s.Recordings, "radio", "metadata")
	os.MkdirAll(logDir, 0700)
	os.WriteFile(filepath.Join(logDir, "2026-12-01.txt"), []byte("titles"), 0600)
	daily := filepath.Join(s.Exports, "daily", "radio")
	os.MkdirAll(daily, 0700)
	s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','local','x','x')`)
	for i, name := range []string{"radio-20261201-summary.txt", "radio-20261201-transcript.de.txt"} {
		path := filepath.Join(daily, name)
		os.WriteFile(path, []byte("text"), 0600)
		kind := []string{"summary", "translation"}[i]
		if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES(?,1,'2026-12-01',?,?,?,'x',4,'local','x','x')`, "f"+kind, kind, name, path); err != nil {
			t.Fatal(err)
		}
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"name":"Radio One","slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	drainOps(t, s)
	if status, _, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	if !exists(filepath.Join(s.Recordings, "radio-one", "metadata", "2026-12-01.txt")) {
		t.Fatal("title log not moved")
	}
	rows, _ := s.DB.Query(`SELECT path FROM go_daily_archive_files WHERE kind IN ('summary','translation')`)
	defer rows.Close()
	moved := 0
	for rows.Next() {
		var path string
		rows.Scan(&path)
		if strings.Contains(path, "/daily/radio-one/") && exists(path) {
			moved++
		}
	}
	if moved != 2 {
		t.Fatalf("%d day text files moved", moved)
	}
	// A title log copy refers to the station by id, so it still resolves.
	if path, ok, err := s.titleLogSource(context.Background(), "1:2026-12-01"); err != nil || !ok || path != filepath.Join("radio-one", "metadata", "2026-12-01.txt") {
		t.Fatalf("source %q %v %v", path, ok, err)
	}
}

// offloadTitleLogDays writes the plain-text title logs of days days from
// 1 December 2025 on, moves the whole range to the offload storage and
// returns how many logs reached it.
func offloadTitleLogDays(t *testing.T, f *destFixture, days int) int {
	t.Helper()
	s := f.s
	dir := filepath.Join(s.Recordings, "radio", "metadata")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < days; i++ {
		if err := os.WriteFile(filepath.Join(dir, first.AddDate(0, 0, i).Format(dayLayout)+".txt"), []byte("06:00:00  Artist - Title\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/offload",
		`{"station_id":1,"start":"2025-12-01T00:00:00Z","end":"2026-03-01T00:00:00Z","free_local":false,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("moving the range is refused: %d %v", code, out["detail"])
	}
	op := out["op_id"].(string)
	status, message := "", ""
	for i := 0; i < 40 && status != "completed" && status != "failed"; i++ {
		if _, err := s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`); err != nil {
			t.Fatal(err)
		}
		if err := s.managementPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 10; j++ {
			f.pass(t)
		}
		status, _, message = opState(t, s, op)
	}
	if status != "completed" {
		t.Fatalf("the operation is %s: %s", status, message)
	}
	for j := 0; j < 2*days; j++ {
		f.pass(t)
	}
	return count(t, s, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='titlelog' AND status='verified'`)
}

// Only titles-only stations have plain-text title logs, and they have no
// segments: a range with nothing but logs can be moved too.
func TestRangeOffloadCopiesTitleLogsOfATitlesOnlyStation(t *testing.T) {
	f := offloadServer(t, "s3")
	if _, err := f.s.DB.Exec(`INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(1,'metadata','x')`); err != nil {
		t.Fatal(err)
	}
	if n := offloadTitleLogDays(t, f, 3); n != 3 {
		t.Fatalf("%d of 3 title logs were copied", n)
	}
}

func TestRangeOffloadCopiesEveryTitleLogOfALongRange(t *testing.T) {
	f := offloadServer(t, "s3")
	addOffloadSegment(t, f.s, time.Date(2026, 2, 28, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
	passOffload(t, f.s)
	if n := offloadTitleLogDays(t, f, 60); n != 60 {
		t.Fatalf("the operation completed, but %d of 60 title logs were copied", n)
	}
}

// A full copy queue makes the operation wait; it does not end before every
// title log has its copy queued.
func TestRangeOffloadWaitsForTheCopyQueue(t *testing.T) {
	f := offloadServer(t, "s3")
	if _, err := f.s.DB.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<199)
		INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,status,next_attempt_at,created_at,updated_at)
		SELECT 'du-'||i,'s3','export','go-clip1',1,'clips/'||i||'.mp3','x','pending','9999-01-01T00:00:00.000000000Z','x','x' FROM n`); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.s.Recordings, "radio", "metadata")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, day := range []string{"2026-02-01", "2026-02-02", "2026-02-03"} {
		if err := os.WriteFile(filepath.Join(dir, day+".txt"), []byte("06:00:00  Artist - Title\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, out := epgCall(t, f.s, "admin", http.MethodPost, "/api/manage/ranges/offload",
		`{"station_id":1,"start":"2026-02-01T00:00:00Z","end":"2026-03-01T00:00:00Z","free_local":false,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("offload: %d %v", code, out)
	}
	op := out["op_id"].(string)
	pass := func() (string, int) {
		t.Helper()
		if err := f.s.managementPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		status, _, _ := opState(t, f.s, op)
		return status, count(t, f.s, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='titlelog'`)
	}
	if status, queued := pass(); status != "pending" || queued != 1 {
		t.Fatalf("with one free place the operation is %s and %d logs are queued", status, queued)
	}
	if _, err := f.s.DB.Exec(`DELETE FROM go_destination_uploads WHERE source_kind='export'`); err != nil {
		t.Fatal(err)
	}
	*f.now = f.now.Add(time.Minute)
	if status, queued := pass(); status != "completed" || queued != 3 {
		t.Fatalf("with free places the operation is %s and %d logs are queued", status, queued)
	}
}

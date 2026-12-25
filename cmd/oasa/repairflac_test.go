package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
)

func TestRepairFLACDryRunApplyAndDuplicate(t *testing.T) {
	cfg, source := repairFixture(t)
	before, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	if err := os.Chtimes(source, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	var dryRun bytes.Buffer
	if err := repairFLACCommand(context.Background(), cfg, nil, &dryRun); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dryRun.String(), "eligible=1 written=0 skipped=0 failed=0") {
		t.Fatalf("dry-run output: %s", dryRun.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.storage, "repair-flac")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created an output directory: %v", err)
	}
	if got, err := os.ReadFile(source); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("dry run changed the source: %v", err)
	}

	var applied bytes.Buffer
	if err := repairFLACCommand(context.Background(), cfg, []string{"--apply"}, &applied); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(cfg.storage, "repair-flac", "segment-1.flac")
	if !strings.Contains(applied.String(), "eligible=1 written=1 skipped=0 failed=0") {
		t.Fatalf("apply output: %s", applied.String())
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(source); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("apply changed the source: %v", err)
	}
	if got, err := os.Stat(source); err != nil || !got.ModTime().Equal(fixedTime) {
		t.Fatalf("apply changed the source mtime: %v", err)
	}
	if got, err := os.Stat(output); err != nil || !got.ModTime().Equal(fixedTime) {
		t.Fatalf("output mtime=%v err=%v, want %v", got, err, fixedTime)
	}
	if needsRepair, err := recorder.InspectFLACRepair(context.Background(), cfg.ffprobe, output); err != nil || needsRepair {
		t.Fatalf("output standalone check needsRepair=%v err=%v", needsRepair, err)
	}
	if err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", output, "-f", "null", "-").Run(); err != nil {
		t.Fatalf("repaired output does not decode: %v", err)
	}
	sourceDuration, err := archive.MeasureDuration(context.Background(), cfg.ffprobe, source)
	if err != nil {
		t.Fatal(err)
	}
	outputDuration, err := archive.MeasureDuration(context.Background(), cfg.ffprobe, output)
	if err != nil || (outputDuration-sourceDuration).Abs() > 100*time.Millisecond {
		t.Fatalf("source duration=%s output duration=%s err=%v", sourceDuration, outputDuration, err)
	}
	decode := func(path string) []byte {
		t.Helper()
		pcm, err := exec.Command(cfg.ffmpeg, "-nostdin", "-v", "error", "-i", path, "-map", "0:a:0",
			"-c:a", "pcm_s32le", "-f", "s32le", "pipe:1").Output()
		if err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return pcm
	}
	if original, repaired := decode(source), decode(output); !bytes.Equal(original, repaired) {
		t.Fatalf("repaired waveform differs: source=%d bytes repaired=%d bytes", len(original), len(repaired))
	}
	var current, start, end string
	if err := readRepairDB(t, cfg.storage, "SELECT filepath,start_time,end_time FROM segments WHERE id=1").Scan(&current, &start, &end); err != nil {
		t.Fatal(err)
	}
	if current != source || start != "2026-12-10T08:00:00Z" || end != "2026-12-10T08:00:02.020Z" {
		t.Fatalf("archive index changed: path=%q start=%q end=%q", current, start, end)
	}

	outputBefore, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	var duplicate bytes.Buffer
	if err := repairLegacyFLAC(context.Background(), cfg, true, &duplicate); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(duplicate.String(), "output already exists") {
		t.Fatalf("duplicate run did not report collision: %s", duplicate.String())
	}
	if got, err := os.ReadFile(output); err != nil || !bytes.Equal(got, outputBefore) {
		t.Fatalf("duplicate run overwrote output: %v", err)
	}
}

func TestRepairFLACSkipsProtectionEvidenceAndSymlinks(t *testing.T) {
	cfg, source := repairFixture(t)
	db, err := server.OpenDatabase(context.Background(), cfg.storage)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(source), "linked.flac")
	if err := os.Symlink(source, link); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(2,1,'linked.flac',?,'2026-12-10T08:00:00Z','2026-12-10T08:00:02Z','completed','2026-12-10')`, link); err != nil {
		db.Close()
		t.Fatal(err)
	}
	archivePath := copyRepairSource(t, source, "archive.flac")
	offloadPath := copyRepairSource(t, source, "offload.flac")
	outsidePath := filepath.Join(t.TempDir(), "outside.flac")
	data, err := os.ReadFile(source)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(outsidePath, data, 0600); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(3,1,'archive.flac',?,'2026-12-10T08:00:00Z','2026-12-10T08:00:02Z','completed','2026-12-10');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(4,1,'offload.flac',?,'2026-12-10T08:00:00Z','2026-12-10T08:00:02Z','completed','2026-12-10');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(5,1,'outside.flac',?,'2026-12-10T08:00:00Z','2026-12-10T08:00:02Z','completed','2026-12-10')`,
		archivePath, offloadPath, outsidePath); err != nil {
		db.Close()
		t.Fatal(err)
	}
	archiveInfo, err := os.Stat(archivePath)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(3,?,?);
		INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('archive-job',3,'item','archive.flac','Title','Description','verified','2026-12-10','2026-12-10');
		INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,local_state,
			verify_grade,created_at,uploaded_at,local_changed_at)
		VALUES(4,'s3','offload.flac',0,'','verified','present','checksum','2026-12-10','2026-12-10','')`,
		archiveInfo.Size(), archiveInfo.ModTime().UnixNano()); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,status,created_at,updated_at)
		VALUES('upload-1','s3','segment','1',1,'remote/segment.flac',?,'failed','2026-12-10','2026-12-10')`, source); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := repairLegacyFLAC(context.Background(), cfg, true, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "segment 1: skipped: segment has destination upload history") ||
		!strings.Contains(output.String(), "segment 2: skipped: indexed source is not a regular file") ||
		!strings.Contains(output.String(), "segment 3: skipped: segment has Archive.org upload history") ||
		!strings.Contains(output.String(), "segment 4: skipped: segment has offload history") ||
		!strings.Contains(output.String(), "segment 5: skipped: path is outside the configured recordings root") {
		t.Fatalf("protected/symlink result: %s", output.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.storage, "repair-flac")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsafe candidates created output directory: %v", err)
	}
}

func copyRepairSource(t *testing.T, source, name string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(source), name)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRepairFLACRequiresProtectionStateAndProcessLock(t *testing.T) {
	cfg, _ := repairFixture(t)
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = repairLegacyFLAC(context.Background(), cfg, true, &output)
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("active storage owner error=%v", err)
	}
	if err := server.ReleaseLock(lock); err != nil {
		t.Fatal(err)
	}

	db, err := server.OpenDatabase(context.Background(), cfg.storage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE go_segment_offloads"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := repairLegacyFLAC(context.Background(), cfg, true, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "upload-protection state unavailable; missing go_segment_offloads") ||
		!strings.Contains(output.String(), "written=0") {
		t.Fatalf("missing protection state was not rejected: %s", output.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.storage, "repair-flac")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing protection state created output directory: %v", err)
	}
	var tableCount int
	if err := readRepairDB(t, cfg.storage, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='go_segment_offloads'`).
		Scan(&tableCount); err != nil || tableCount != 0 {
		t.Fatalf("read-only command recreated missing protection table: count=%d err=%v", tableCount, err)
	}
}

func TestRepairFLACCopyInterruptionKeepsOriginalAndRemovesStage(t *testing.T) {
	cfg, source := repairFixture(t)
	before, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	helperDir := t.TempDir()
	scriptPath := filepath.Join(helperDir, "ffmpeg-interrupt.sh")
	script := `#!/usr/bin/env bash
set -euo pipefail
real_ffmpeg="${OASA_REPAIR_REAL_FFMPEG:?}"
previous=""
for arg in "$@"; do
  if [[ "$previous" == "-f" && "$arg" == "s32le" ]]; then
    exec "$real_ffmpeg" "$@"
  fi
  previous="$arg"
done
exec /bin/sleep 30
`
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("bash", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v: %s", err, output)
	}
	if shellcheck, err := exec.LookPath("shellcheck"); err == nil {
		if output, err := exec.Command(shellcheck, scriptPath).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck: %v: %s", err, output)
		}
	}
	t.Setenv("OASA_REPAIR_REAL_FFMPEG", "ffmpeg")
	outputDir := filepath.Join(cfg.storage, "repair-flac")
	if err := os.Mkdir(outputDir, 0700); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(outputDir, "interrupted.flac")
	if _, err := recorder.RepairFLACCopy(ctx, scriptPath, "ffprobe", source, destination); err == nil {
		t.Fatal("interrupted rewrite succeeded")
	}
	if got, err := os.ReadFile(source); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("interrupted rewrite changed the original: %v", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted rewrite published an output: %v", err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(outputDir, ".repair-*")); len(leftovers) != 0 {
		t.Fatalf("interrupted rewrite left staging files: %v", leftovers)
	}
}

func repairFixture(t *testing.T) (config, string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	storage := t.TempDir()
	recordingDir := filepath.Join(storage, "recordings", "synthetic")
	if err := os.MkdirAll(recordingDir, 0700); err != nil {
		t.Fatal(err)
	}
	pattern := filepath.Join(recordingDir, "segment-%03d.flac")
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i",
		"sine=frequency=440:sample_rate=44100:duration=5", "-metadata", "title=Legacy Fixture", "-c:a", "flac",
		"-f", "segment", "-segment_time", "2", "-segment_format", "flac", pattern)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate synthetic legacy FLAC: %v: %s", err, output)
	}
	source := filepath.Join(recordingDir, "segment-000.flac")
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at)
		VALUES(1,'Synthetic','synthetic','http://127.0.0.1/stream','2026-12-10');
		INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(1,1,'segment-000.flac',?,'2026-12-10T08:00:00Z','2026-12-10T08:00:02.020Z','completed','2026-12-10')`, source); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return config{storage: storage, ffmpeg: ffmpeg, ffprobe: "ffprobe"}, source
}

func readRepairDB(t *testing.T, storage, query string) *sql.Row {
	t.Helper()
	u := url.URL{Scheme: "file", Path: filepath.Join(storage, "data.db")}
	db, err := sql.Open("sqlite3", u.String()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db.QueryRow(query)
}

func TestRepairFLACCommandRejectsUnexpectedArguments(t *testing.T) {
	var out bytes.Buffer
	err := repairFLACCommand(context.Background(), config{storage: t.TempDir()}, []string{"segment.flac"}, &out)
	if err == nil || !strings.Contains(err.Error(), "usage: oasa repair-flac") {
		t.Fatalf("unexpected argument error=%v", err)
	}
}

// The command must run the programs that the worker uses: those saved on the
// settings page, not others that happen to be on the PATH. The test runs main
// in a child process.
func TestRepairFLACUsesTheSavedPrograms(t *testing.T) {
	if os.Getenv("OASA_TEST_RUN_MAIN") == "1" {
		os.Args = []string{"oasa", "repair-flac", "--apply"}
		main()
		return
	}
	cfg, _ := repairFixture(t)
	dir := t.TempDir()
	for key, tool := range map[string]string{"OASA_FFMPEG": "ffmpeg", "OASA_FFPROBE": "ffprobe"} {
		program := filepath.Join(dir, tool)
		script := "#!/bin/sh\n: > \"$0.used\"\nexec " + tool + " \"$@\"\n"
		if err := os.WriteFile(program, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		prepareDatabase(t, cfg.storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('`+key+`','`+program+`','x')`)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRepairFLACUsesTheSavedPrograms$")
	cmd.Env = append(os.Environ(), "OASA_TEST_RUN_MAIN=1", "OASA_STORAGE="+cfg.storage, "OASA_LISTEN=127.0.0.1:8000")
	output, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(output), "eligible=1 written=1 skipped=0 failed=0") {
		t.Fatalf("%v\n%s", err, output)
	}
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := os.Stat(filepath.Join(dir, tool+".used")); err != nil {
			t.Errorf("the saved %s was not used: %v", tool, err)
		}
	}
}

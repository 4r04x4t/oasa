package server

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/transcribe"
)

// llmDayFixture adds a transcript job with one line, a day summary and a
// German translation of the job.
func llmDayFixture(t *testing.T, s *Server, day time.Time) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES('tr-1',1,?,?,'en','local','completed',1,'2026-03-02T00:00:00Z','x')`,
		day.Format(time.RFC3339Nano), day.Add(20*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	from := float64(day.Add(11*time.Second).UnixNano()) / 1e9
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tr-1',0,?,?,'Hello there')`,
		from, from+1); err != nil {
		t.Fatal(err)
	}
	translated, err := segmentsJSON([]transcribe.TimedLine{{Start: day.Add(11 * time.Second), End: day.Add(12 * time.Second), Text: "Hallo"},
		{Start: day.Add(-time.Hour), End: day.Add(-time.Hour + time.Second), Text: "Gestern"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at) VALUES
		('summary','day:1:2026-03-01',1,'en','local','m','1','A calm day of talk.','2026-03-02T01:00:00Z'),
		('translation','job:tr-1',1,'de','local','m','1',?,'2026-03-02T01:00:00Z')`, translated); err != nil {
		t.Fatal(err)
	}
}

func TestLateTranscriptsAddSummaryAndTranslations(t *testing.T) {
	s, fake, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	llmDayFixture(t, s, day)
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	rows, err := s.DB.Query(`SELECT kind,filename,path,status FROM go_daily_archive_files WHERE kind IN ('summary','translation')`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var kind, name, path, status string
		if err := rows.Scan(&kind, &name, &path, &status); err != nil {
			t.Fatal(err)
		}
		if status != "pending" {
			t.Fatalf("%s is %s, not queued", name, status)
		}
		paths[name] = path
	}
	rows.Close()
	summary, _ := os.ReadFile(paths["testradio-20260301-summary.txt"])
	german, _ := os.ReadFile(paths["testradio-20260301-transcript.de.txt"])
	if !strings.Contains(string(summary), "A calm day of talk.") || !strings.Contains(string(summary), "Machine-generated") ||
		!strings.Contains(string(german), "00:00:11  Hallo") || strings.Contains(string(german), "Gestern") {
		t.Fatalf("files %v: %q %q", paths, summary, german)
	}
	// The notes list the new files.
	var notes string
	_ = s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='notes' ORDER BY revision DESC LIMIT 1`).Scan(&notes)
	body, _ := os.ReadFile(notes)
	if !strings.Contains(string(body), "testradio-20260301-summary.txt") {
		t.Fatalf("notes without the summary file: %s", body)
	}
	// Through the paced queue into the day's item.
	uploadAll(t, s)
	found := 0
	for _, name := range fake.uploads {
		if strings.HasSuffix(name, "-summary.txt") || strings.HasSuffix(name, "-transcript.de.txt") {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("uploads %v", fake.uploads)
	}
	// Unchanged content makes no new revision and no new upload.
	before := fake.uploadCount()
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	var revisions int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE kind IN ('summary','translation')`).Scan(&revisions)
	if revisions != 2 || fake.uploadCount() != before {
		t.Fatalf("duplicate: %d revisions, uploads %v", revisions, fake.uploads[before:])
	}
	// A whole-day translation wins over the job translations.
	if _, err := s.DB.Exec(`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
		VALUES('translation','day:1:2026-03-01',1,'de','local','m','1',?,'2026-03-02T02:00:00Z')`,
		`[{"start":"2026-03-01T00:00:11Z","end":"2026-03-01T00:00:12Z","text":"Guten Tag"}]`); err != nil {
		t.Fatal(err)
	}
	lines, err := dayTranslations(ctx, s.DB, 1, "2026-03-01", day, day.AddDate(0, 0, 1))
	if err != nil || len(lines["de"]) != 1 || lines["de"][0].Text != "Guten Tag" {
		t.Fatalf("day translation: %+v %v", lines, err)
	}
}

func TestSummaryFilesNeedTheTranscriptGate(t *testing.T) {
	for name, options := range map[string]string{"no opt-in": "", "no rights": "late_transcripts=1,rights_confirmed_at=''"} {
		t.Run(name, func(t *testing.T) {
			s, _, day := uploadingFixture(t, options)
			llmDayFixture(t, s, day)
			s.ArchiveUpdates.Days = 14
			if err := s.scanDailyUpdates(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			var files int
			_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE kind IN ('summary','translation','transcript')`).Scan(&files)
			if files != 0 {
				t.Fatalf("%d files without the gate", files)
			}
		})
	}
}

func TestIndexSummariesFollowThePublicGate(t *testing.T) {
	s, _, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	llmDayFixture(t, s, day)
	idx, err := s.buildIndexWithSummaries(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range idx.Entries {
		if e.Summary != "" {
			t.Fatal("summary in the index without the notes opt-in")
		}
	}
	if _, err := s.DB.Exec(`INSERT INTO go_llm_auto(station_id,in_notes,summary_language,updated_at) VALUES(1,1,'en','x')`); err != nil {
		t.Fatal(err)
	}
	idx, err = s.buildIndexWithSummaries(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range idx.Entries {
		if e.Date == "2026-03-01" && e.Summary == "A calm day of talk." {
			found = true
		}
	}
	csv, _ := idx.render("csv")
	page, _ := idx.render("html")
	if !found || !strings.Contains(string(csv), "A calm day of talk.") || !strings.Contains(string(page), "A calm day of talk.") {
		t.Fatalf("index %+v", idx.Entries)
	}
	// Without the rights confirmation the summary stays out of the index.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET rights_confirmed_at=''`); err != nil {
		t.Fatal(err)
	}
	idx, _ = s.buildIndexWithSummaries(ctx, 1)
	for _, e := range idx.Entries {
		if e.Summary != "" {
			t.Fatal("summary in the index without the rights confirmation")
		}
	}
}

func TestUploadsOverviewCountsNewFileKinds(t *testing.T) {
	s, _, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	llmDayFixture(t, s, day)
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	list, err := s.stationUploadList(ctx, s.DB, time.Time{}, false)
	if err != nil || len(list) == 0 {
		t.Fatal(err)
	}
	counts := map[string]uploadKindCount{}
	for _, c := range list[0].Files {
		counts[c.Kind] = c
	}
	if !list[0].LateTranscripts || counts["summary"].Waiting != 1 || counts["translation"].Waiting != 1 || counts["transcript"].Waiting != 1 {
		t.Fatalf("before upload: %+v", list[0])
	}
	uploadAll(t, s)
	list, _ = s.stationUploadList(ctx, s.DB, time.Time{}, false)
	counts = map[string]uploadKindCount{}
	for _, c := range list[0].Files {
		counts[c.Kind] = c
	}
	if counts["summary"].Uploaded != 1 || counts["translation"].Uploaded != 1 || counts["audio"].Uploaded == 0 || counts["summary"].Waiting != 0 {
		t.Fatalf("after upload: %+v", list[0].Files)
	}
	// Without the rights confirmation an Archive.org-only rule adds nothing.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET rights_confirmed_at=''`); err != nil {
		t.Fatal(err)
	}
	list, _ = s.stationUploadList(ctx, s.DB, time.Time{}, false)
	if list[0].LateTranscripts {
		t.Fatal("transcripts shown as uploaded without the rights confirmation")
	}
}

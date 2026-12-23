package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// Deleting a transcript removes every result made from it: its summary,
// the translation of that summary, its translation, the day summary, and
// their search entries, even when no language model is configured any more.
func TestDeletingTranscriptRemovesDerivedLLMResults(t *testing.T) {
	s, _, _ := llmServer(t)
	if w := call(s, http.MethodPost, "/api/llm/summarize", "admin", `{"job_id":"`+llmTestJob+`","lang":"hu"}`); w.Code != http.StatusAccepted {
		t.Fatalf("summary: %d %s", w.Code, w.Body)
	}
	if w := call(s, http.MethodPost, "/api/llm/summarize", "admin", `{"station_id":1,"date":"2026-01-01","lang":"hu"}`); w.Code != http.StatusAccepted {
		t.Fatalf("day summary: %d %s", w.Code, w.Body)
	}
	runLLMJobs(t, s)
	var summary int64
	if err := s.DB.QueryRow(`SELECT id FROM go_llm_results WHERE ref=?`, "job:"+llmTestJob).Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", `{"summary_id":`+strconv.FormatInt(summary, 10)+`,"lang":"en"}`); w.Code != http.StatusAccepted {
		t.Fatalf("summary translation: %d %s", w.Code, w.Body)
	}
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", `{"job_id":"`+llmTestJob+`","lang":"en"}`); w.Code != http.StatusAccepted {
		t.Fatalf("translation: %d %s", w.Code, w.Body)
	}
	runLLMJobs(t, s)
	var results, docs int
	s.DB.QueryRow(`SELECT count(*) FROM go_llm_results`).Scan(&results)
	s.DB.QueryRow(`SELECT count(*) FROM go_search_docs WHERE kind='llm'`).Scan(&docs)
	if results < 4 || docs == 0 {
		t.Fatalf("setup: %d results, %d docs", results, docs)
	}
	// The language model settings are removed before the transcript is.
	s.LLM = nil
	if w := call(s, http.MethodDelete, "/api/transcripts/"+llmTestJob, "admin", ""); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	s.DB.QueryRow(`SELECT count(*) FROM go_llm_results`).Scan(&results)
	s.DB.QueryRow(`SELECT count(*) FROM go_search_docs WHERE kind='llm'`).Scan(&docs)
	if results != 0 || docs != 0 {
		t.Fatalf("left behind: %d results, %d search docs", results, docs)
	}
	hits, err := searchIndex(context.Background(), s.DB, searchQuery{Text: "weather", Limit: 10})
	if err != nil || len(hits) != 0 {
		t.Fatalf("search: %+v %v", hits, err)
	}
}

// The periodic cleanup also removes translations of summaries whose
// summary was removed in another way.
func TestCleanupRemovesTranslationsOfRemovedSummaries(t *testing.T) {
	s, _, _ := llmServer(t)
	if _, err := s.DB.Exec(`INSERT INTO go_llm_results(id,kind,ref,station_id,lang,provider,model,prompt_version,text,created_at) VALUES
		(50,'summary','summary:49',1,'en','local','m','v','orphan','x'),(51,'summary','summary:50',1,'de','local','m','v','orphan 2','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupLLMResults(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	s.DB.QueryRow(`SELECT count(*) FROM go_llm_results`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d left", n)
	}
}

func countAutoDaySummaries(t *testing.T, s *Server) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM go_llm_jobs WHERE kind='summary' AND ref='day:1:2026-01-01' AND origin='auto'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The automatic day summary waits until the transcription planner has
// passed the day's end, ignores a partial-day summary made during the day,
// and is made again when a late transcript of the day is finished.
func TestAutoDaySummaryWaitsForPlannerAndLateTranscripts(t *testing.T) {
	s, _, _ := llmServer(t)
	ctx := context.Background()
	clock := time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)
	s.Now = func() time.Time { return clock }
	for _, statement := range []string{
		`INSERT INTO go_llm_auto(station_id,summarize_day,summary_language,updated_at) VALUES(1,1,'hu','x')`,
		`INSERT INTO go_transcribe_auto(station_id,enabled,planned_until,updated_at) VALUES(1,1,'2026-01-01T23:50:00Z','x')`,
		`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
			VALUES('summary','day:1:2026-01-01',1,'hu','local','m','v','partial','2026-01-01T15:00:00Z')`,
	} {
		if _, err := s.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.planLLM(ctx); err != nil || countAutoDaySummaries(t, s) != 0 {
		t.Fatalf("queued before the planner passed the day end: %v", err)
	}
	if _, err := s.DB.Exec(`UPDATE go_transcribe_auto SET planned_until='2026-01-02T00:00:30Z'`); err != nil {
		t.Fatal(err)
	}
	if err := s.planLLM(ctx); err != nil || countAutoDaySummaries(t, s) != 1 {
		t.Fatalf("the partial-day summary blocked the automatic one: %v", err)
	}
	runLLMJobs(t, s)
	if err := s.planLLM(ctx); err != nil || countAutoDaySummaries(t, s) != 1 {
		t.Fatalf("summarized twice: %v", err)
	}
	// A late transcript of the day's last minutes is finished.
	late := time.Date(2026, 1, 1, 23, 50, 0, 0, time.UTC)
	clock = time.Date(2026, 1, 2, 0, 31, 0, 0, time.UTC)
	for _, statement := range []string{
		fmt.Sprintf(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
			VALUES('tr-latelatelatelatelatelate',1,'%s','%s','hu','local','completed',1,1,'2026-01-02T00:10:00Z','2026-01-02T00:30:00Z')`,
			late.Format(time.RFC3339Nano), late.Add(10*time.Minute).Format(time.RFC3339Nano)),
		fmt.Sprintf(`INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tr-latelatelatelatelatelate',0,%f,%f,'Késő esti hírek.')`,
			epochSeconds(late.Add(time.Minute)), epochSeconds(late.Add(2*time.Minute))),
	} {
		if _, err := s.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.planLLM(ctx); err != nil || countAutoDaySummaries(t, s) != 2 {
		t.Fatalf("not redone after a late transcript: %v", err)
	}
}

// A planner held back by a recording gap does not hold the summary forever.
func TestAutoDaySummaryAfterGrace(t *testing.T) {
	s, _, _ := llmServer(t)
	clock := time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)
	s.Now = func() time.Time { return clock }
	for _, statement := range []string{
		`INSERT INTO go_llm_auto(station_id,summarize_day,summary_language,updated_at) VALUES(1,1,'hu','x')`,
		`INSERT INTO go_transcribe_auto(station_id,enabled,planned_until,updated_at) VALUES(1,1,'2026-01-01T13:00:00Z','x')`,
	} {
		if _, err := s.DB.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.planLLM(context.Background()); err != nil || countAutoDaySummaries(t, s) != 0 {
		t.Fatalf("queued early: %v", err)
	}
	clock = clock.Add(daySummaryGrace)
	if err := s.planLLM(context.Background()); err != nil || countAutoDaySummaries(t, s) != 1 {
		t.Fatalf("held after the grace period: %v", err)
	}
}

// Day subtitles follow the daily archive file, which leaves out the time
// nothing was recorded.
func TestDaySubtitlesFollowTheDayFile(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(h, m, s int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	info := dayInfo{spans: []archive.Span{
		{Segment: archive.Segment{Start: at(6, 0, 0), End: at(8, 0, 0)}, Length: 2 * time.Hour},
		{Segment: archive.Segment{Start: at(8, 10, 0), End: at(9, 0, 0)}, Length: 50 * time.Minute},
	}}
	lines := []transcribe.TimedLine{
		{Start: at(6, 0, 5), End: at(6, 0, 9), Text: "first"},
		{Start: at(8, 5, 0), End: at(8, 5, 3), Text: "not recorded"},
		{Start: at(8, 15, 0), End: at(8, 15, 2), Text: "after the gap"},
	}
	got := transcribe.SRT(mapToDayFile(info, day, lines), day)
	want := "1\n00:00:05,000 --> 00:00:09,000\nfirst\n\n2\n02:05:00,000 --> 02:05:02,000\nafter the gap\n\n"
	if got != want {
		t.Fatalf("srt %q", got)
	}
	if out := mapToDayFile(dayInfo{}, day, lines); len(out) != 3 || !out[0].Start.Equal(lines[0].Start) {
		t.Fatal("without recordings the lines stay")
	}
}

// heldLLM is a Workers AI stand-in whose budget runs out.
type heldLLM struct{ *fakeLLM }

func (h heldLLM) Complete(context.Context, string, string, llm.Options) (string, llm.Usage, error) {
	return "", llm.Usage{}, &llm.BudgetHoldError{Until: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)}
}

// A run held by Workers AI falls back to the next provider in the order.
func TestHeldWorkersAIFallsBackToTheNextProvider(t *testing.T) {
	s, local, _ := llmServer(t)
	workers := heldLLM{&fakeLLM{name: llm.WorkersAI}}
	s.LLM = &LLMConfig{Providers: map[string]llm.Provider{llm.WorkersAI: workers, llm.Local: local},
		Order: []string{llm.WorkersAI, llm.Local}, Targets: []string{"en"}}
	id, _, err := queueLLMJob(context.Background(), s.DB, s.clock(), llmRequest{Kind: "summary", Ref: "programme:7", Lang: "en", Origin: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	runLLMJobs(t, s)
	var status, provider string
	if err := s.DB.QueryRow(`SELECT status,provider FROM go_llm_jobs WHERE id=?`, id).Scan(&status, &provider); err != nil ||
		status != "completed" || provider != llm.Local || local.count() != 1 {
		t.Fatalf("%s %s calls=%d %v", status, provider, local.count(), err)
	}
	// Without another provider the job is held.
	s.LLM.Order = []string{llm.WorkersAI}
	id, _, err = queueLLMJob(context.Background(), s.DB, s.clock(), llmRequest{Kind: "summary", Ref: "job:" + llmTestJob, Lang: "en", Origin: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	runLLMJobs(t, s)
	var reason string
	if err := s.DB.QueryRow(`SELECT status,hold_reason FROM go_llm_jobs WHERE id=?`, id).Scan(&status, &reason); err != nil ||
		status != "pending" || reason != "daily_budget" {
		t.Fatalf("held: %s %s %v", status, reason, err)
	}
}

// Map-step parts are removed after a finished run and pruned when a run
// never finishes.
func TestLLMPartCacheLifecycle(t *testing.T) {
	s, _, _ := llmServer(t)
	ctx := context.Background()
	parts := s.newPartCache("workers-ai", "m")
	parts.PutPart(ctx, "k1", "partial one")
	if text, ok := s.newPartCache("workers-ai", "m").GetPart(ctx, "k1"); !ok || text != "partial one" {
		t.Fatalf("get %q %v", text, ok)
	}
	if _, ok := s.newPartCache("local", "m").GetPart(ctx, "k1"); ok {
		t.Fatal("another provider read the part")
	}
	parts.done(ctx)
	if _, ok := parts.GetPart(ctx, "k1"); ok {
		t.Fatal("kept after the run")
	}
	parts.PutPart(ctx, "k2", "stale")
	if err := pruneLLMParts(ctx, s.DB, s.clock().Add(llmPartKeep+time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, ok := parts.GetPart(ctx, "k2"); ok {
		t.Fatal("not pruned")
	}
}

// The FTS4 fallback ranks the newest matches, not the oldest documents.
func TestFTS4SearchKeepsNewestMatches(t *testing.T) {
	s, _, origin := llmServer(t)
	ctx := context.Background()
	backend, err := searchBackend(ctx, s.DB)
	if err != nil || backend != searchFTS4 {
		t.Skipf("backend %s %v", backend, err)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2100; i++ {
		at := origin.AddDate(-1, 0, 0).Add(time.Duration(i) * time.Minute)
		if err := indexSearchDoc(ctx, tx, "transcript", llmTestJob, 100+i, 1, at, at.Add(time.Second), "régi hírek"); err != nil {
			t.Fatal(err)
		}
	}
	newest := origin.Add(30 * time.Minute)
	if err := indexSearchDoc(ctx, tx, "transcript", llmTestJob, 5000, 1, newest, newest.Add(time.Second), "friss hírek"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hits, err := searchIndex(ctx, s.DB, searchQuery{Text: "hírek", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, hit := range hits {
		found = found || strings.Contains(hit.Snippet, "friss")
	}
	if !found {
		t.Fatalf("this week's hit is missing: %+v", hits)
	}
}

// A day summary hit has no 12-hour clip, and a redone summary is found once.
func TestSummaryHitsHaveNoClipAndNoDuplicates(t *testing.T) {
	s, _, _ := llmServer(t)
	for i := 0; i < 2; i++ {
		if w := call(s, http.MethodPost, "/api/llm/summarize", "admin", `{"station_id":1,"date":"2026-01-01","lang":"hu","refresh":true}`); w.Code != http.StatusAccepted {
			t.Fatalf("summary %d: %d %s", i, w.Code, w.Body)
		}
		runLLMJobs(t, s)
	}
	var results int
	s.DB.QueryRow(`SELECT count(*) FROM go_llm_results WHERE ref='day:1:2026-01-01'`).Scan(&results)
	hits, err := searchIndex(context.Background(), s.DB, searchQuery{Text: "weather", Limit: 10})
	if err != nil || results != 2 || len(hits) != 1 {
		t.Fatalf("results=%d hits=%+v %v", results, hits, err)
	}
	if hits[0].Clip.StartTime != "" || hits[0].Clip.EndTime != "" || hits[0].TimelineURL == "" {
		t.Fatalf("clip of a day summary: %+v", hits[0])
	}
	// A translated line keeps its short clip.
	line := searchHit{Kind: "llm", StationID: 1, start: time.Date(2026, 1, 1, 12, 0, 5, 0, time.UTC), end: time.Date(2026, 1, 1, 12, 0, 9, 0, time.UTC)}
	line.fillLinks()
	if line.Clip.StartTime != "2026-01-01T12:00:02Z" || line.Clip.EndTime != "2026-01-01T12:00:12Z" {
		t.Fatalf("line clip %+v", line.Clip)
	}
}

// Blank and no-title metadata rows are not counted as played tracks.
func TestDayTracklistSkipsBlankTitles(t *testing.T) {
	s, _, origin := llmServer(t)
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,created_at,no_title)
		VALUES(1,'','','','x',?,'x',0),(1,'','','  ','x',?,'x',0),(1,'Station','Jingle','Station - Jingle','x',?,'x',1)`,
		epochSeconds(origin.Add(30*time.Minute)), epochSeconds(origin.Add(31*time.Minute)), epochSeconds(origin.Add(32*time.Minute))); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	text, err := compactTracklist(context.Background(), s.DB, 1, day, day.AddDate(0, 0, 1))
	if err != nil || !strings.Contains(text, "Tracks played: 2\n") || strings.Contains(text, "unknown artist") || strings.Contains(text, "Station") {
		t.Fatalf("%q %v", text, err)
	}
}

// dayTranslationThenLaterJob translates a day at 14:00 and then finishes one
// more transcript of the same day, which is translated automatically.
func dayTranslationThenLaterJob(t *testing.T) (*Server, time.Time) {
	t.Helper()
	s, _, origin := llmServer(t)
	ctx := context.Background()
	clock := origin.Add(2 * time.Hour)
	s.Now = func() time.Time { return clock }
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET created_at='2026-01-01T13:00:00Z',updated_at='2026-01-01T13:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if w := call(s, http.MethodPost, "/api/llm/auto", "admin", `{"station_id":1,"translate_to":["en"]}`); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", `{"station_id":1,"date":"2026-01-01","lang":"en"}`); w.Code != http.StatusAccepted {
		t.Fatalf("day translation=%d %s", w.Code, w.Body)
	}
	if err := s.planLLM(ctx); err != nil {
		t.Fatal(err)
	}
	runLLMJobs(t, s)
	later := origin.Add(6 * time.Hour)
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-laterlaterlaterlaterlate',1,?,?,'hu','local','completed',1,1,'2026-01-01T19:05:00Z','2026-01-01T19:10:00Z');
		INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tr-laterlaterlaterlaterlate',0,?,?,'Esti hírek')`,
		later.Format(time.RFC3339Nano), later.Add(time.Hour).Format(time.RFC3339Nano),
		epochSeconds(later.Add(time.Minute)), epochSeconds(later.Add(time.Minute+time.Second))); err != nil {
		t.Fatal(err)
	}
	clock = origin.Add(8 * time.Hour)
	if err := s.planLLM(ctx); err != nil {
		t.Fatal(err)
	}
	runLLMJobs(t, s)
	var translated int
	if err := s.DB.QueryRow(`SELECT count(*) FROM go_llm_results WHERE kind='translation' AND ref='job:tr-laterlaterlaterlaterlate'`).Scan(&translated); err != nil || translated != 1 {
		t.Fatalf("the later transcript has %d automatic translations: %v", translated, err)
	}
	return s, origin.Truncate(24 * time.Hour)
}

// Asking again for a day's translation after more of the day was
// transcribed makes a new one; an up-to-date one is returned as it is.
func TestDayTranslationIsRenewedAfterLaterTranscripts(t *testing.T) {
	s, _ := dayTranslationThenLaterJob(t)
	request := func() (int, int) {
		t.Helper()
		w := call(s, http.MethodPost, "/api/llm/translate", "admin", `{"station_id":1,"date":"2026-01-01","lang":"en"}`)
		var out struct{ Result llmResultJSON }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, len(out.Result.Segments)
	}
	if code, segments := request(); code != http.StatusAccepted {
		t.Errorf("the old translation is reported as ready: %d with %d of 3 lines", code, segments)
	}
	runLLMJobs(t, s)
	if code, segments := request(); code != http.StatusOK || segments != 3 {
		t.Errorf("after the second request: %d with %d of 3 lines", code, segments)
	}
}

// The published translation has the lines of transcripts that were finished
// and translated after a whole-day translation was made.
func TestPublishedDayTranslationHasLaterTranscripts(t *testing.T) {
	s, day := dayTranslationThenLaterJob(t)
	translations, err := dayTranslations(context.Background(), s.DB, 1, "2026-01-01", day, day.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if lines := translations["en"]; len(lines) != 3 {
		t.Errorf("%d of 3 lines: %+v", len(lines), lines)
	}
}

// A range transcribed again after the whole-day translation replaces the
// lines that translation has for it, instead of standing beside them.
func TestPublishedDayTranslationFollowsARetranscribedRange(t *testing.T) {
	s, _, origin := llmServer(t)
	day := origin.Truncate(24 * time.Hour)
	add := func(ref, at string, lines ...transcribe.TimedLine) {
		t.Helper()
		text, err := segmentsJSON(lines)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
			VALUES('translation',?,1,'en','local','m','1',?,?)`, ref, text, at); err != nil {
			t.Fatal(err)
		}
	}
	line := func(offset time.Duration, text string) transcribe.TimedLine {
		return transcribe.TimedLine{Start: origin.Add(offset), End: origin.Add(offset + time.Second), Text: text}
	}
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET updated_at='2026-01-01T13:00:00Z';
		INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-again',1,'2026-01-01T12:00:00Z','2026-01-01T12:30:00Z','hu','workers-ai','completed',3,3,'2026-01-01T15:00:00Z','2026-01-01T15:10:00Z')`); err != nil {
		t.Fatal(err)
	}
	add("day:1:2026-01-01", "2026-01-01T14:00:00Z", line(5*time.Second, "old wording"), line(40*time.Minute, "kept"))
	add("job:tr-again", "2026-01-01T15:20:00Z", line(6*time.Second, "new wording"))
	// The day translation was made from this transcript, whenever its own
	// translation was finished.
	add("job:"+llmTestJob, "2026-01-01T15:30:00Z", line(5*time.Second, "old wording"), line(40*time.Minute, "kept"))
	translations, err := dayTranslations(context.Background(), s.DB, 1, "2026-01-01", day, day.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if lines := translations["en"]; len(lines) != 2 || lines[0].Text != "new wording" || lines[1].Text != "kept" {
		t.Errorf("lines=%+v", lines)
	}
}

// The translation has no lines of a transcript that a newer one has replaced,
// also when the newer one found nothing at that time.
func TestPublishedTranslationLeavesOutReplacedLines(t *testing.T) {
	for name, wholeDay := range map[string]bool{"with a day translation": true, "with transcript translations only": false} {
		t.Run(name, func(t *testing.T) {
			s, _, origin := llmServer(t)
			ctx, day := context.Background(), origin.Truncate(24*time.Hour)
			add := func(ref, at string, offsets ...time.Duration) {
				t.Helper()
				var lines []transcribe.TimedLine
				for _, offset := range offsets {
					lines = append(lines, transcribe.TimedLine{Start: origin.Add(offset), End: origin.Add(offset + time.Second), Text: ref})
				}
				text, err := segmentsJSON(lines)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.DB.Exec(`INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
					VALUES('translation',?,1,'en','local','m','1',?,?)`, ref, text, at); err != nil {
					t.Fatal(err)
				}
			}
			// The first transcript has lines at 12:00:05 and 12:01:10; the
			// newer one of the whole hour has only one at 12:30.
			if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET end_time='2026-01-01T12:10:00Z',updated_at='2026-01-01T13:00:00Z';
				INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
				VALUES('tr-better',1,'2026-01-01T12:00:00Z','2026-01-01T13:00:00Z','hu','workers-ai','completed',6,6,'2026-01-01T14:00:00Z','2026-01-01T14:10:00Z');
				INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tr-better',0,?,?,'Valódi beszéd')`,
				epochSeconds(origin.Add(30*time.Minute)), epochSeconds(origin.Add(30*time.Minute+time.Second))); err != nil {
				t.Fatal(err)
			}
			add("job:"+llmTestJob, "2026-01-01T13:05:00Z", 5*time.Second, 70*time.Second)
			add("job:tr-better", "2026-01-01T14:20:00Z", 30*time.Minute)
			if wholeDay {
				add("day:1:2026-01-01", "2026-01-01T15:00:00Z", 30*time.Minute)
			}
			transcript, err := s.dayTranscript(ctx, 1, day, day.AddDate(0, 0, 1))
			if err != nil || len(transcript) != 1 {
				t.Fatalf("transcript %+v %v", transcript, err)
			}
			translations, err := dayTranslations(ctx, s.DB, 1, "2026-01-01", day, day.AddDate(0, 0, 1))
			if err != nil {
				t.Fatal(err)
			}
			if lines := translations["en"]; len(lines) != 1 || !lines[0].Start.Equal(transcript[0].start) {
				t.Errorf("the transcript has one line, its translation has %+v", lines)
			}
		})
	}
}

// With automatic transcription the planner makes one transcript per ten
// minutes. Finished transcripts of the last days that are already translated
// must not keep the new ones from being translated.
func TestNewTranscriptsAreTranslatedWithContinuousTranscription(t *testing.T) {
	s, _, _ := llmServer(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM go_transcript_jobs`)
	exec(`INSERT INTO go_llm_auto(station_id,summarize_day,translate_to,summary_language,updated_at) VALUES(1,0,'en','hu','x')`)
	clock := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return clock }
	n := 0
	for hour := 0; hour < 48; hour++ {
		for i := 0; i < 6; i++ {
			end := clock.Add(time.Duration(i+1) * 10 * time.Minute)
			exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at,origin)
				VALUES(?,1,?,?,'hu','local','completed',1,1,?,?,'auto')`, fmt.Sprintf("tr-%024d", n), end.Add(-10*time.Minute).Format(time.RFC3339Nano),
				end.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
			n++
		}
		clock = clock.Add(time.Hour)
		if err := s.planLLM(context.Background()); err != nil {
			t.Fatal(err)
		}
		// The language model keeps up.
		exec(`UPDATE go_llm_jobs SET status='completed' WHERE status='pending'`)
	}
	waiting := count(t, s, `SELECT count(*) FROM go_transcript_jobs j WHERE NOT EXISTS (SELECT 1 FROM go_llm_jobs l WHERE l.ref='job:'||j.id)`)
	if waiting != 0 {
		var oldest string
		if err := s.DB.QueryRow(`SELECT min(updated_at) FROM go_transcript_jobs j WHERE NOT EXISTS (SELECT 1 FROM go_llm_jobs l WHERE l.ref='job:'||j.id)`).
			Scan(&oldest); err != nil {
			t.Fatal(err)
		}
		at, _ := time.Parse(time.RFC3339Nano, oldest)
		t.Fatalf("%d of %d transcripts are not queued for translation; the oldest has waited %s", waiting, n, clock.Sub(at))
	}
	if jobs := count(t, s, `SELECT count(*) FROM go_llm_jobs`); jobs != n {
		t.Fatalf("%d translations of %d transcripts", jobs, n)
	}
}

// A database whose search index is FTS5 (made by the Docker image or
// install.sh) must keep working with a binary built without the sqlite_fts5
// tag: the index falls back to FTS4 and backups succeed. The virtual table
// is written into the schema directly, because this binary cannot create it.
func TestFTS5DatabaseWorksWithoutFTS5Module(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	var modules int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_module_list WHERE name='fts5'`).Scan(&modules); err != nil {
		t.Fatal(err)
	}
	if modules != 0 {
		db.Close()
		t.Skip("this binary has FTS5")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`DROP TABLE ` + searchFTS4,
		`PRAGMA writable_schema=ON`,
		`INSERT INTO sqlite_master(type,name,tbl_name,rootpage,sql) VALUES('table','` + searchFTS5 + `','` + searchFTS5 + `',0,
			'CREATE VIRTUAL TABLE ` + searchFTS5 + ` USING fts5(text, tokenize=''unicode61 remove_diacritics 2'')')`,
		`PRAGMA writable_schema=OFF`,
		`UPDATE go_search_state SET value='` + searchFTS5 + `' WHERE key='backend'`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	conn.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if backend, err := searchBackend(ctx, db); err != nil || backend != searchFTS4 {
		t.Errorf("search backend without the FTS5 module: %s %v", backend, err)
	}
	if _, err := searchIndex(ctx, db, searchQuery{Text: "hírek", Limit: 5}); err != nil {
		t.Errorf("search: %v", err)
	}
	s := New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
	s.Storage = dir
	fakeDestinations(t, s, "download")
	s.Backups = &BackupConfig{Store: s.Destinations["s3"], Destination: "s3", Interval: time.Hour, Keep: 2, Key: testBackupKey}
	id, err := s.BackupNow(ctx, "test")
	if status, _, message := backupStatus(t, db, id); err != nil || status != "verified" {
		t.Errorf("backup: %s %q %v", status, message, err)
	}
}

// A configured language model that is for admins only (the default) must not
// make the page of other users ask for refused data: one refused request
// stops the refresh, so the daily archive and the uploads never load.
func TestLLMScriptAsksOnlyWhatTheUserMayRead(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	if out, err := exec.Command(node, "testdata/llm_unit.js").CombinedOutput(); err != nil {
		t.Fatalf("llm.js: %v\n%s", err, out)
	}
}

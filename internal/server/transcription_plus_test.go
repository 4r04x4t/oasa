package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/epg"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// fakeWorkers is a stand-in for the Cloudflare Workers AI REST API; tests
// never call the real service.
type fakeWorkers struct {
	mu      sync.Mutex
	calls   int
	next429 bool
}

func newFakeWorkers(t *testing.T) (*fakeWorkers, *transcribe.WorkersAI) {
	t.Helper()
	fake := &fakeWorkers{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.calls++
		call, busy := fake.calls, fake.next429
		fake.next429 = false
		fake.mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/ai/run/@cf/openai/whisper-large-v3-turbo") {
			t.Errorf("path %s", r.URL.Path)
		}
		if busy {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":3040,"message":"Capacity temporarily exceeded"}]}`))
			return
		}
		fmt.Fprintf(w, `{"success":true,"result":{"text":"x","segments":[{"start":0.1,"end":0.9,"text":"workers %d","avg_logprob":-0.2}]}}`, call)
	}))
	t.Cleanup(server.Close)
	engine, err := transcribe.NewWorkersAI("0123456789abcdef0123456789abcdef", "test-token-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	engine.BaseURL = server.URL
	return fake, engine
}

func (f *fakeWorkers) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func createTranscript(t *testing.T, s *Server, body string) string {
	t.Helper()
	w := call(s, http.MethodPost, "/api/transcripts", "admin", body)
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || w.Code != http.StatusAccepted {
		t.Fatalf("create=%d %s", w.Code, w.Body)
	}
	return created.ID
}

func jobHold(t *testing.T, s *Server, id string) (string, string, string, int, string) {
	t.Helper()
	var status, until, reason, engine string
	var done int
	if err := s.DB.QueryRow(`SELECT status,hold_until,hold_reason,chunks_done,engine FROM go_transcript_jobs WHERE id=?`, id).
		Scan(&status, &until, &reason, &done, &engine); err != nil {
		t.Fatal(err)
	}
	return status, until, reason, done, engine
}

func TestWorkersAIDailyBudgetHoldResetAndRetryLater(t *testing.T) {
	s, origin := transcriptServer(t)
	clock := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return clock }
	fake, engine := newFakeWorkers(t)
	budget := &aibudget.Budget{DB: s.DB, Daily: 2, Now: s.Now}
	s.Transcribers = map[string]transcribe.Engine{"workers-ai": engine}
	s.Transcription = &TranscriptionConfig{Order: []string{"workers-ai"}, Budget: budget, MinScore: 0.5}
	ctx := context.Background()
	// Two 2-second chunks of 1.56 Neurons each; the budget holds one.
	id := createTranscript(t, s, transcriptRequest(origin, 0, 4*time.Second, "hu", "workers-ai"))
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	status, until, reason, done, _ := jobHold(t, s, id)
	if status != "pending" || reason != "daily_budget" || until != "2026-01-02T00:00:00Z" || done != 1 || fake.count() != 1 {
		t.Fatalf("after the budget ran out: %s %s %s %d calls=%d", status, until, reason, done, fake.count())
	}
	if used, _ := budget.Status(ctx); used.Used != 1.56 {
		t.Fatalf("budget %+v", used)
	}
	// Held until 00:00 UTC: nothing is sent before.
	clock = time.Date(2026, 1, 1, 23, 59, 59, 0, time.UTC)
	if err := s.processTranscript(ctx); err != nil || fake.count() != 1 {
		t.Fatalf("held job ran: %v calls=%d", err, fake.count())
	}
	clock = time.Date(2026, 1, 2, 0, 0, 1, 0, time.UTC)
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, reason, done, _ := jobHold(t, s, id); status != "completed" || reason != "" || done != 2 || fake.count() != 2 {
		t.Fatalf("after the reset: %s %s %d calls=%d", status, reason, done, fake.count())
	}
	lines, err := transcriptLines(ctx, s.DB, id, 10)
	if err != nil || len(lines) != 2 || lines[1].Text != "workers 2" || lines[1].Confidence < 0.8 {
		t.Fatalf("lines=%+v err=%v", lines, err)
	}
	// A 429 or capacity error holds the job and returns the reservation.
	budget.Daily = 4
	fake.next429 = true
	id2 := createTranscript(t, s, transcriptRequest(origin, 4*time.Second, 6*time.Second, "auto", "workers-ai"))
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	status, until, reason, done, _ = jobHold(t, s, id2)
	if status != "pending" || reason != "rate_limited" || until != "2026-01-02T00:01:01Z" || done != 0 {
		t.Fatalf("after 429: %s %s %s %d", status, until, reason, done)
	}
	if used, _ := budget.Status(ctx); used.Used != 1.56 {
		t.Fatalf("429 was not refunded: %+v", used)
	}
	clock = clock.Add(61 * time.Second)
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := jobHold(t, s, id2); status != "completed" || fake.count() != 4 {
		t.Fatalf("after retry: %s calls=%d", status, fake.count())
	}
	// The status panel shows the meter.
	var panel struct {
		WorkersAI struct {
			Budget      aibudget.Status `json:"budget"`
			MinutesLeft float64         `json:"minutes_left"`
		} `json:"workers_ai"`
		Engines []struct {
			Name      string `json:"name"`
			Automatic bool   `json:"automatic"`
		} `json:"engines"`
	}
	w := call(s, http.MethodGet, "/api/transcription/status", "viewer", "")
	if err := json.Unmarshal(w.Body.Bytes(), &panel); err != nil || panel.WorkersAI.Budget.Used != 3.12 || panel.WorkersAI.Budget.Limit != 4 ||
		panel.Engines[1].Name != "workers-ai" || !panel.Engines[1].Automatic {
		t.Fatalf("status=%s", w.Body)
	}
	// A restart resumes Workers AI jobs automatically (free tier, enabled
	// by the administrator), unlike the paid API.
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='running' WHERE id=?`, id2); err != nil {
		t.Fatal(err)
	}
	if err := s.resetInterruptedTranscripts(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := jobHold(t, s, id2); status != "pending" {
		t.Fatalf("Workers AI job after restart: %s", status)
	}
}

func TestAutomaticEngineFallbackNeverPicksThePaidAPI(t *testing.T) {
	s, origin := transcriptServer(t)
	ctx := context.Background()
	local := &fakeEngine{name: "local"}
	cloud := &fakeEngine{name: "cloud", external: true}
	s.Transcribers = map[string]transcribe.Engine{"local": local, "cloud": cloud}
	s.Transcription = &TranscriptionConfig{Order: []string{"cloud", "local"}}
	var list struct {
		AutoAvailable bool `json:"auto_available"`
	}
	if err := json.Unmarshal(call(s, http.MethodGet, "/api/transcripts", "viewer", "").Body.Bytes(), &list); err != nil || !list.AutoAvailable {
		t.Fatal("automatic choice not offered")
	}
	id := createTranscript(t, s, transcriptRequest(origin, 0, 2*time.Second, "hu", "auto"))
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, engine := jobHold(t, s, id); status != "completed" || engine != "local" || cloud.calls != 0 || local.calls != 1 {
		t.Fatalf("auto job: %s %s local=%d cloud=%d", status, engine, local.calls, cloud.calls)
	}
	// Only the paid API configured: an automatic job is not sent to it.
	s.Transcribers = map[string]transcribe.Engine{"cloud": cloud}
	id = createTranscript(t, s, transcriptRequest(origin, 2*time.Second, 4*time.Second, "hu", "auto"))
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, message := jobStatus(t, s, id); status != "failed" || message != "No transcription engine is available" || cloud.calls != 0 {
		t.Fatalf("paid only: %s %q calls=%d", status, message, cloud.calls)
	}
	// Listed and explicitly enabled, it may be chosen.
	s.Transcription.PaidAuto = true
	if w := call(s, http.MethodPost, "/api/transcripts/"+id+"/resume", "admin", "{}"); w.Code != http.StatusAccepted {
		t.Fatalf("resume=%d %s", w.Code, w.Body)
	}
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := jobStatus(t, s, id); status != "completed" || cloud.calls != 1 {
		t.Fatalf("paid allowed: %s calls=%d", status, cloud.calls)
	}
	// Workers AI without budget: the automatic job waits for the reset.
	s.Now = func() time.Time { return time.Date(2026, 1, 1, 15, 0, 0, 0, time.UTC) }
	s.Transcribers = map[string]transcribe.Engine{"workers-ai": &fakeEngine{name: "workers-ai", external: true}}
	s.Transcription = &TranscriptionConfig{Order: []string{"local", "workers-ai"}, Budget: &aibudget.Budget{DB: s.DB, Daily: 1, Now: s.Now}}
	id = createTranscript(t, s, transcriptRequest(origin, 4*time.Second, 6*time.Second, "hu", "auto"))
	if err := s.processTranscript(ctx); err != nil {
		t.Fatal(err)
	}
	if status, until, reason, _, engine := jobHold(t, s, id); status != "pending" || reason != "daily_budget" ||
		until != "2026-01-02T00:00:00Z" || engine != "auto" {
		t.Fatalf("no budget: %s %s %s %s", status, until, reason, engine)
	}
}

func TestTranscriptRangesAreIdempotent(t *testing.T) {
	s, origin := transcriptServer(t)
	s.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
	first := createTranscript(t, s, transcriptRequest(origin, 0, time.Second, "hu", "local"))
	if again := createTranscript(t, s, transcriptRequest(origin, 0, time.Second, "hu", "local")); again != first {
		t.Fatal("the same range, engine and language was queued twice")
	}
	if other := createTranscript(t, s, transcriptRequest(origin, 0, time.Second, "en", "local")); other == first {
		t.Fatal("another language is another transcript")
	}
	// Automatic planning never queues a covered range again.
	defer func(previous time.Duration) { planMinNew = previous }(planMinNew)
	planMinNew = time.Second
	clock := origin.Add(-time.Minute)
	s.Now = func() time.Time { return clock }
	body := `{"station_id":1,"enabled":true,"mode":"all","window_start":"00:00","window_end":"00:00","window_zone":"utc","language":"hu"}`
	if w := call(s, http.MethodPost, "/api/transcription/auto", "viewer", body); w.Code != http.StatusForbidden {
		t.Fatalf("viewer save=%d", w.Code)
	}
	if w := call(s, http.MethodPost, "/api/transcription/auto", "admin", body); w.Code != http.StatusOK {
		t.Fatalf("save=%d %s", w.Code, w.Body)
	}
	clock = origin.Add(time.Hour)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := s.planTranscripts(ctx); err != nil {
			t.Fatal(err)
		}
		// Plan the same audio again from the start.
		if _, err := s.DB.Exec(`UPDATE go_transcribe_auto SET planned_until=?`, origin.Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.DB.Query(`SELECT start_time,end_time,engine,language FROM go_transcript_jobs WHERE origin='auto'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var auto []string
	for rows.Next() {
		var start, end, engine, language string
		if err := rows.Scan(&start, &end, &engine, &language); err != nil {
			t.Fatal(err)
		}
		auto = append(auto, start+" "+end+" "+engine+" "+language)
	}
	// 0–1 s is covered by the manual jobs; the rest is queued once.
	want := origin.Add(time.Second).Format(time.RFC3339Nano) + " " + origin.Add(6*time.Second).Format(time.RFC3339Nano) + " auto hu"
	if len(auto) != 1 || auto[0] != want {
		t.Fatalf("auto jobs=%v", auto)
	}
}

func TestPlannerProgrammeAndSpeechModes(t *testing.T) {
	s, origin := transcriptServer(t)
	s.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
	defer func(previous time.Duration) { planMinNew = previous }(planMinNew)
	planMinNew = time.Second
	clock := origin.Add(-time.Minute)
	s.Now = func() time.Time { return clock }
	if w := call(s, http.MethodPost, "/api/transcription/auto", "admin",
		`{"station_id":1,"enabled":true,"mode":"programmes","window_start":"00:00","window_end":"00:00","titles":[],"categories":[]}`); w.Code != http.StatusBadRequest {
		t.Fatalf("programmes without a filter=%d", w.Code)
	}
	if w := call(s, http.MethodPost, "/api/transcription/auto", "admin",
		`{"station_id":1,"enabled":true,"mode":"programmes","window_start":"00:00","window_end":"00:00","categories":["news"]}`); w.Code != http.StatusOK {
		t.Fatalf("save=%d %s", w.Code, w.Body)
	}
	for i, p := range []struct {
		title, category string
		from, to        time.Duration
	}{{"Esti hírek", "News", 0, 5 * time.Second}, {"Zene", "music", 5 * time.Second, 6 * time.Second}} {
		start, end := origin.Add(p.from), origin.Add(p.to)
		if _, err := s.DB.Exec(`INSERT INTO go_epg_programmes(station_id,source_kind,external_id,title,category,start_epoch,end_epoch,
			start_time,end_time,first_seen,updated_at) VALUES(1,'xmltv',?,?,?,?,?,?,?,'x','2026-01-01T00:00:00Z')`, fmt.Sprint(i), p.title, p.category,
			epochSeconds(start), epochSeconds(end), start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	clock = origin.Add(time.Hour)
	if err := s.planTranscripts(context.Background()); err != nil {
		t.Fatal(err)
	}
	var start, end string
	if err := s.DB.QueryRow(`SELECT start_time,end_time FROM go_transcript_jobs WHERE origin='auto'`).Scan(&start, &end); err != nil ||
		start != origin.Format(time.RFC3339Nano) || end != origin.Add(5*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("programme job %s %s %v", start, end, err)
	}
	// Speech mode: the fixtures are steady tones, so nothing is queued, and
	// the plan still moves on.
	if _, err := s.DB.Exec(`DELETE FROM go_transcript_jobs; UPDATE go_transcribe_auto SET mode='speech',planned_until=?`,
		origin.Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := s.planTranscripts(context.Background()); err != nil {
		t.Fatal(err)
	}
	var jobs int
	var planned, lastError string
	if err := s.DB.QueryRow(`SELECT (SELECT count(*) FROM go_transcript_jobs),planned_until,last_error FROM go_transcribe_auto`).
		Scan(&jobs, &planned, &lastError); err != nil || jobs != 0 || planned != origin.Add(6*time.Second).Format(time.RFC3339Nano) || lastError != "" {
		t.Fatalf("speech mode on tones: jobs=%d planned=%s error=%q %v", jobs, planned, lastError, err)
	}
}

func TestAutoRuleWindowIsStoredInUTC(t *testing.T) {
	s, _ := transcriptServer(t)
	s.Now = func() time.Time { return time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC) }
	if _, err := s.DB.Exec(`INSERT INTO go_station_options(station_id,timezone,updated_at) VALUES(1,'Europe/Budapest','x')`); err != nil {
		t.Fatal(err)
	}
	w := call(s, http.MethodPost, "/api/transcription/auto", "admin",
		`{"station_id":1,"enabled":false,"mode":"speech","window_start":"06:00","window_end":"09:30","language":"hu"}`)
	var rule autoRule
	if err := json.Unmarshal(w.Body.Bytes(), &rule); err != nil || w.Code != http.StatusOK || rule.WindowStart != "05:00" ||
		rule.WindowEnd != "08:30" || rule.WindowStartLocal != "06:00" || rule.TimeZone != "Europe/Budapest" {
		t.Fatalf("rule=%d %s", w.Code, w.Body)
	}
	if got := windowIntervals(22*60, 2*60, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)); len(got) != 2 ||
		got[0].to != time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC) || got[1].from != time.Date(2026, 1, 1, 22, 0, 0, 0, time.UTC) {
		t.Fatalf("wrapping window=%v", got)
	}
}

// searchFixture stores transcript lines (through the chunk commit), a
// track title and a programme, and indexes them.
func searchFixture(t *testing.T) (*Server, time.Time, string) {
	t.Helper()
	s, origin := transcriptServer(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-searchsearchsearchsearch',1,?,?,'hu','local','running',0,1,'2026-01-01','2026-01-01')`,
		origin.Format(time.RFC3339Nano), origin.Add(6*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	lines := []transcribe.Line{
		{Start: 0, End: time.Second, Text: "Jó reggelt, itt vannak a reggeli hírek és sok minden más is ma"},
		{Start: time.Second, End: 2 * time.Second, Text: "Hírek, hírek, hírek", Confidence: 0.9},
		{Start: 2 * time.Second, End: 3 * time.Second, Text: "Az időjárás következik"},
	}
	if err := s.commitChunk(ctx, "tr-searchsearchsearchsearch", 1, 0, origin, lines); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES(1,'Zenekar','Hírek dala','Zenekar - Hírek dala',?,?,30,'x')`, origin.Add(4*time.Second).Format(time.RFC3339), epochSeconds(origin.Add(4*time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_epg_programmes(station_id,source_kind,external_id,title,category,start_epoch,end_epoch,
		start_time,end_time,first_seen,updated_at) VALUES(1,'xmltv','p1','Esti hírek','news',?,?,'a','b','x','2026-01-01T00:00:00.5Z')`,
		epochSeconds(origin), epochSeconds(origin.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := s.indexTitles(ctx); err != nil {
		t.Fatal(err)
	}
	return s, origin, "tr-searchsearchsearchsearch"
}

func TestSearchRankingSnippetsAndLinks(t *testing.T) {
	s, origin, job := searchFixture(t)
	ctx := context.Background()
	hits, err := searchIndex(ctx, s.DB, searchQuery{Text: "hirek"})
	if err != nil || len(hits) != 4 {
		t.Fatalf("hits=%+v err=%v", hits, err)
	}
	// The short line with the word three times ranks first.
	if hits[0].Kind != "transcript" || hits[0].Snippet != "Hírek, hírek, hírek" || len(hits[0].Parts) < 2 ||
		!hits[0].Parts[0].Match || hits[0].Parts[0].Text != "Hírek" || hits[0].Score <= hits[3].Score {
		t.Fatalf("best hit=%+v", hits[0])
	}
	kinds := map[string]bool{}
	for _, hit := range hits {
		kinds[hit.Kind] = true
	}
	if !kinds["track"] || !kinds["programme"] {
		t.Fatalf("kinds=%v", kinds)
	}
	// Prefixes of three or more letters match word endings.
	if hits, err := searchIndex(ctx, s.DB, searchQuery{Text: "időjár"}); err != nil || len(hits) != 1 || hits[0].JobID != job {
		t.Fatalf("prefix=%+v %v", hits, err)
	}
	for name, q := range map[string]searchQuery{
		"other station": {Text: "hírek", Station: 2},
		"later dates":   {Text: "hírek", From: origin.Add(48 * time.Hour)},
		"earlier dates": {Text: "hírek", To: origin.Add(-48 * time.Hour)},
		"no match":      {Text: "kosárlabda"},
	} {
		if hits, err := searchIndex(ctx, s.DB, q); err != nil || len(hits) != 0 {
			t.Errorf("%s: %d %v", name, len(hits), err)
		}
	}
	// Operators and quotes are plain words, never query syntax.
	if _, err := searchIndex(ctx, s.DB, searchQuery{Text: `"hírek" OR NEAR(* -`}); err != nil {
		t.Fatalf("operators: %v", err)
	}
	var response struct {
		Hits []searchHit `json:"hits"`
	}
	w := call(s, http.MethodGet, "/api/search?q=H%C3%ADrek+h%C3%ADrek&station=1&from=2026-01-01&to=2026-01-01", "viewer", "")
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || len(response.Hits) != 4 {
		t.Fatalf("api=%d %s", w.Code, w.Body)
	}
	best := response.Hits[0]
	if best.TimelineURL != "/?date=2026-01-01&station=1&t=2026-01-01T12%3A00%3A01Z" || best.Clip.StartTime != "2026-01-01T11:59:58Z" ||
		best.Clip.EndTime != "2026-01-01T12:00:05Z" || best.StationName != "Test" {
		t.Fatalf("links=%+v", best)
	}
	for _, bad := range []string{"/api/search?q=%21%21", "/api/search?q=x&station=a", "/api/search?q=x&from=yesterday"} {
		if w := call(s, http.MethodGet, bad, "viewer", ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, w.Code)
		}
	}
	// Deleting the transcript removes its sentences from the index.
	if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='completed'`); err != nil {
		t.Fatal(err)
	}
	if w := call(s, http.MethodDelete, "/api/transcripts/"+job, "admin", ""); w.Code != http.StatusOK {
		t.Fatalf("delete=%d", w.Code)
	}
	if hits, _ := searchIndex(ctx, s.DB, searchQuery{Text: "hírek"}); len(hits) != 2 {
		t.Fatalf("after delete: %d", len(hits))
	}
	// Removed titles disappear in the cleanup pass.
	if _, err := s.DB.Exec(`DELETE FROM metadata_logs`); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupSearchIndex(ctx); err != nil {
		t.Fatal(err)
	}
	if hits, _ := searchIndex(ctx, s.DB, searchQuery{Text: "hírek"}); len(hits) != 1 || hits[0].Kind != "programme" {
		t.Fatalf("after cleanup: %+v", hits)
	}
	// Lines stored before the index existed are added at startup.
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tr-oldoldoldoldoldoldoldold',1,'2026-01-01T12:00:00Z','2026-01-01T12:00:01Z','hu','local','completed',1,1,'x','x');
		INSERT INTO go_transcript_lines VALUES('tr-oldoldoldoldoldoldoldold',0,?,?,'Régi hírek')`, epochSeconds(origin), epochSeconds(origin)+1); err != nil {
		t.Fatal(err)
	}
	if err := s.backfillTranscripts(ctx); err != nil {
		t.Fatal(err)
	}
	if hits, _ := searchIndex(ctx, s.DB, searchQuery{Text: "régi"}); len(hits) != 1 {
		t.Fatalf("backfill: %+v", hits)
	}
}

func TestBM25FromMatchinfo(t *testing.T) {
	blob := func(tf uint32, length uint32) []byte {
		values := []uint32{1, 1, 10, 5, length, tf, 4, 2}
		out := make([]byte, 0, len(values)*4)
		for _, v := range values {
			out = append(out, byte(v), byte(v>>8), byte(v>>16), byte(v>>24))
		}
		return out
	}
	if bm25FromMatchinfo(blob(3, 3)) <= bm25FromMatchinfo(blob(1, 3)) || bm25FromMatchinfo(blob(1, 3)) <= bm25FromMatchinfo(blob(1, 30)) ||
		bm25FromMatchinfo([]byte{1, 2}) != 0 {
		t.Fatal("BM25 order")
	}
}

func TestTelegramSearch(t *testing.T) {
	s, origin, _ := searchFixture(t)
	h := &TelegramCommands{PublicURL: "https://oasa.example", Exports: s.Exports, Language: "hu"}
	reply := func(command, argument string) telegram.Reply {
		t.Helper()
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		r, err := h.HandleReply(context.Background(), tx, telegram.AcceptedUpdate{Command: command, Argument: argument})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := reply("search", "0 hírek")
	if !strings.HasPrefix(r.Text, "Keresés: hírek\n1. ") || !strings.Contains(r.Text, "«Hírek», «hírek», «hírek»") ||
		!strings.Contains(r.Text, "Részletet csak admin készíthet.") || len(r.Buttons) != 4 {
		t.Fatalf("reply=%q buttons=%d", r.Text, len(r.Buttons))
	}
	for _, row := range r.Buttons {
		for _, button := range row {
			command, argument, _ := strings.Cut(button.Data, ":")
			if _, _, ok := telegram.ParseSearchCallback(command, argument); !ok || len(button.Data) > 64 {
				t.Fatalf("button %+v", button)
			}
		}
	}
	// /search only reads: it is answered through Prepare, before the
	// dispatcher's write transaction, with the same text as inside it.
	prepared, ok, err := h.Prepare(context.Background(), s.DB, telegram.AcceptedUpdate{Command: "search", Argument: "0 hírek"})
	if err != nil || !ok || prepared.Text != r.Text || len(prepared.Buttons) != len(r.Buttons) {
		t.Fatalf("prepared search: ok=%v err=%v %q", ok, err, prepared.Text)
	}
	// Without a station 2, the trailing number is part of the text.
	if r := reply("search", "2 hírek"); r.Text != "Nincs találat erre: „hírek 2”." {
		t.Fatalf("no such station: %q", r.Text)
	}
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(2,'Other','other','https://invalid.example','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if r := reply("search", "2 hírek"); r.Text != "Nincs találat erre: „hírek”.\nCsak a(z) 2. állomásban kerestem. Számra végződő szöveg kereséséhez tegye idézőjelbe: /search \"hírek 2\"" {
		t.Fatalf("other station: %q", r.Text)
	}
	if r := reply("search", "0 !!"); r.Text != "Használat: /search SZÖVEG [ID]" {
		t.Fatalf("invalid: %q", r.Text)
	}
	open := reply("splay", fmt.Sprintf("1:%d", origin.Unix()))
	if !strings.Contains(open.Text, "https://oasa.example/?station=1&date=2026-01-01&t=2026-01-01T12:00:00Z") {
		t.Fatalf("open: %q", open.Text)
	}
	clip := reply("sclip", fmt.Sprintf("1:%d:%d", origin.Unix(), origin.Unix()+4))
	var exports int
	if err := s.DB.QueryRow(`SELECT count(*) FROM export_jobs`).Scan(&exports); err != nil || exports != 1 || !strings.Contains(clip.Text, "/jobs") {
		t.Fatalf("clip: %q exports=%d", clip.Text, exports)
	}
}

func TestDayTranscriptOutputsAndUploadGate(t *testing.T) {
	s, origin := transcriptServer(t)
	ctx := context.Background()
	for i, job := range []struct {
		id, created string
		text        string
	}{{"tr-olderolderolderolderold1", "2026-01-01T13:00:00Z", "régi"}, {"tr-newernewernewernewerne12", "2026-01-01T14:00:00Z", "új"}} {
		if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
			VALUES(?,1,?,?,'hu','local','completed',1,1,?,?)`, job.id, origin.Format(time.RFC3339Nano),
			origin.Add(time.Duration(3*(2-i))*time.Second).Format(time.RFC3339Nano), job.created, job.created); err != nil {
			t.Fatal(err)
		}
		for seq, at := range []time.Duration{time.Second, 4 * time.Second} {
			if i == 1 && seq == 1 {
				continue
			}
			if _, err := s.DB.Exec(`INSERT INTO go_transcript_lines VALUES(?,?,?,?,?)`, job.id, seq, epochSeconds(origin.Add(at)),
				epochSeconds(origin.Add(at+time.Second)), fmt.Sprintf("%s %d", job.text, seq)); err != nil {
				t.Fatal(err)
			}
		}
	}
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lines, err := dayTranscript(ctx, s.DB, 1, day, day.AddDate(0, 0, 1))
	// The newer job covers 0–3 s; the older one keeps its line at 4 s.
	if err != nil || len(lines) != 2 || lines[0].Text != "új 0" || lines[1].Text != "régi 1" {
		t.Fatalf("day lines=%+v err=%v", lines, err)
	}
	// Recording starts at 12:00, so the cue times are positions in the day
	// file, which begins then.
	w := call(s, http.MethodGet, "/api/transcription/day?station_id=1&date=2026-01-01&format=srt&download=1", "viewer", "")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "1\n00:00:01,000 --> 00:00:02,000\núj 0\n") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "transcript-1-20260101.srt") {
		t.Fatalf("srt=%d %q", w.Code, w.Body)
	}
	for format, want := range map[string]string{"txt": "[2026-01-01 12:00:01 UTC] új 0", "text": "új 0\nrégi 1\n", "vtt": "WEBVTT",
		"json": `"start": "2026-01-01T12:00:01Z"`} {
		if w := call(s, http.MethodGet, "/api/transcription/day?station_id=1&date=2026-01-01&download=1&format="+format, "viewer", ""); !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %q", format, w.Body)
		}
	}
	if w := call(s, http.MethodGet, "/api/transcription/day?station_id=1&date=2026-01-01", "viewer", ""); !strings.Contains(w.Body.String(), `"segments":[{`) {
		t.Fatalf("pane json=%s", w.Body)
	}
	if w := call(s, http.MethodGet, "/api/transcripts/tr-newernewernewernewerne12/download?format=json", "viewer", ""); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"confidence": null`) {
		t.Fatalf("job json=%d %s", w.Code, w.Body)
	}
	// Notes uploaded to Archive.org contain the transcript only with the
	// late_transcripts opt-in and the rights confirmation.
	gate := func() bool {
		allowed, err := transcriptUploadAllowed(ctx, s.DB, 1)
		if err != nil {
			t.Fatal(err)
		}
		return allowed
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'test-item','auto','2026-01-01','2026-01-01T00:00:00Z','x')`); err != nil {
		t.Fatal(err)
	}
	if gate() {
		t.Fatal("published without the late_transcripts opt-in")
	}
	if notes, _ := s.notesTranscript(ctx, 1, day, day.AddDate(0, 0, 1), true); notes != nil {
		t.Fatal("uploaded notes include the transcript without the opt-in")
	}
	if notes, _ := s.notesTranscript(ctx, 1, day, day.AddDate(0, 0, 1), false); len(notes) != 2 {
		t.Fatal("local notes lack the transcript")
	}
	if gate() {
		t.Fatal("published without the opt-in")
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET late_transcripts=1,rights_confirmed_at=''`); err != nil {
		t.Fatal(err)
	}
	if gate() {
		t.Fatal("published without the rights confirmation")
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET rights_confirmed_at='2026-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if !gate() {
		t.Fatal("opt-in and rights confirmed, but not allowed")
	}
	info := dayInfo{station: "Test", day: "2026-01-01", start: day, transcript: lines, loc: time.UTC, zone: "UTC"}
	if notes := info.notes(); !strings.Contains(notes, "TRANSCRIPT (UTC, position in the file, automatic speech recognition, may contain errors)\n12:00:01  not recorded  új 0\n") {
		t.Fatalf("notes=%s", notes)
	}
}

// barrierEngine finishes only when two transcriptions run at the same time.
type barrierEngine struct {
	mu      sync.Mutex
	running int
	both    chan struct{}
}

func (b *barrierEngine) Name() string        { return "local" }
func (b *barrierEngine) External() bool      { return false }
func (b *barrierEngine) AudioFormat() string { return "wav" }
func (b *barrierEngine) Transcribe(ctx context.Context, _, _ string) ([]transcribe.Line, error) {
	b.mu.Lock()
	b.running++
	if b.running == 2 {
		close(b.both)
	}
	b.mu.Unlock()
	select {
	case <-b.both:
		return []transcribe.Line{{Start: 0, End: time.Second, Text: "parallel"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestTranscriptionRunsJobsInParallel(t *testing.T) {
	s, origin := transcriptServer(t)
	engine := &barrierEngine{both: make(chan struct{})}
	s.Transcribers = map[string]transcribe.Engine{"local": engine}
	s.Transcription = &TranscriptionConfig{Order: []string{"local"}}
	cfg := limits.Defaults()
	cfg.TranscribeParallel = 2
	s.Limits = limits.New(cfg)
	first := createTranscript(t, s, transcriptRequest(origin, 0, 2*time.Second, "hu", "local"))
	second := createTranscript(t, s, transcriptRequest(origin, 3*time.Second, 5*time.Second, "hu", "local"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		s.runQueue(ctx, limits.PoolTranscribe, 2*time.Second, "transcription", s.processTranscript)
		close(done)
	}()
	for ctx.Err() == nil {
		a, _, _ := jobStatus(t, s, first)
		b, _, _ := jobStatus(t, s, second)
		if a == "completed" && b == "completed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ctx.Err() != nil {
		a, _, m1 := jobStatus(t, s, first)
		b, _, m2 := jobStatus(t, s, second)
		t.Fatalf("two jobs did not run at the same time: %s %q %s %q", a, m1, b, m2)
	}
	cancel()
	<-done
}

// The Clip button of a search hit covers at most 12 hours, also for a hit
// that is longer; a longer range is no valid button and the reply that
// carries it cannot be sent.
func TestSearchClipButtonOfALongHitStaysWithinTwelveHours(t *testing.T) {
	ctx := context.Background()
	for _, hours := range []int{1, 12, 24} {
		dir := t.TempDir()
		db, err := OpenDatabase(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		s := New(db, dir, dir, false)
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Main','main','https://a.example/','x');
			INSERT INTO go_epg_programmes(station_id,source_kind,external_id,title,start_epoch,end_epoch,start_time,end_time,first_seen,updated_at)
			VALUES(1,'xmltv','a','Nonstop music',?,?,'x','x','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
			start.Unix(), start.Add(time.Duration(hours)*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if err := s.indexTitles(ctx); err != nil {
			t.Fatal(err)
		}
		reply, err := (&TelegramCommands{App: s}).searchReply(ctx, db, "0 nonstop")
		if err != nil {
			t.Fatal(err)
		}
		clips := 0
		for _, row := range reply.Buttons {
			for _, button := range row {
				if argument, found := strings.CutPrefix(button.Data, "sclip:"); found {
					clips++
					if _, _, ok := telegram.ParseSearchCallback("sclip", argument); !ok {
						t.Errorf("%d h programme: invalid clip button %q", hours, button.Data)
					}
				}
			}
		}
		if clips != 1 {
			t.Errorf("%d h programme: %d clip buttons in %q", hours, clips, reply.Text)
		}
	}
}

// Programmes that a guide refresh stored (and not only rows written by hand)
// must be found by the search, also after the broadcaster renames one.
func TestSearchFindsProgrammesStoredByAGuideRefresh(t *testing.T) {
	s, now := epgServer(t)
	g := newGuideServer(t)
	g.set("/guide.xml", guideXML(xmltvProgramme("Jazzklub", 5*time.Hour, 8*time.Hour)), "")
	id := createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"Guide","url":"`+g.URL+`/guide.xml","config":{"channel":"radiox"}}`)
	ctx := context.Background()
	search := func(word string) int {
		t.Helper()
		if err := s.indexTitles(ctx); err != nil {
			t.Fatal(err)
		}
		code, out := epgCall(t, s, "admin", http.MethodGet, "/api/search?q="+word, "")
		hits, ok := out["hits"].([]any)
		if code != http.StatusOK || !ok {
			t.Fatalf("search %s: %d %v", word, code, out)
		}
		return len(hits)
	}
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if _, ok := storedProgrammes(t, s.DB)["Jazzklub"]; !ok {
		t.Fatal("the guide did not store the programme")
	}
	if n := search("Jazzklub"); n != 1 {
		t.Errorf("search for a stored guide programme: %d hits, want 1", n)
	}
	*now = now.Add(10 * time.Minute)
	g.set("/guide.xml", guideXML(xmltvProgramme("Bluesklub", 5*time.Hour, 8*time.Hour)), "")
	if _, err := s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if n := search("Bluesklub"); n != 1 {
		t.Errorf("search for the renamed programme: %d hits, want 1", n)
	}
	if n := search("Jazzklub"); n != 0 {
		t.Errorf("search for the old name: %d hits, want 0", n)
	}
	// Sources read from the titles are stored again every minute: programmes
	// that stay the same do not count as changed.
	changed := storedProgrammes(t, s.DB)["Bluesklub"].updated
	*now = now.Add(10 * time.Minute)
	g.set("/guide.xml", guideXML(xmltvProgramme("Bluesklub", 5*time.Hour, 8*time.Hour), xmltvProgramme("Folkklub", 8*time.Hour, 9*time.Hour)), "")
	if _, err := s.DB.Exec(`UPDATE go_epg_sources SET next_due='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.refreshDue(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if n := search("Folkklub"); n != 1 {
		t.Errorf("search for the added programme: %d hits, want 1", n)
	}
	if got := storedProgrammes(t, s.DB)["Bluesklub"].updated; got != changed {
		t.Errorf("an unchanged programme counts as changed: %q, then %q", changed, got)
	}
	// Rows of earlier versions, whose change time has a suffix.
	if _, err := s.DB.Exec(`UPDATE go_epg_programmes SET title='Rockklub',updated_at='2026-12-10T04:00:00.5Z#1194969621818018656' WHERE title='Bluesklub';
		DELETE FROM go_search_state WHERE key='programme'`); err != nil {
		t.Fatal(err)
	}
	if n := search("Rockklub"); n != 1 {
		t.Errorf("search for a programme stored by an earlier version: %d hits, want 1", n)
	}
}

// A guide that takes long to download is stored with the time its refresh
// began. Its programmes must still be found when the index was brought up to
// date in the meantime.
func TestSearchFindsProgrammesOfASlowRefresh(t *testing.T) {
	s, now := epgServer(t)
	ctx := context.Background()
	src := epgSource{StationID: 1, Kind: "xmltv"}
	for _, label := range []string{"fast", "slow"} {
		id := createSource(t, s, `{"station_id":1,"kind":"xmltv","label":"`+label+`","url":"https://guide.example/`+label+`.xml","config":{"channel":"radiox"}}`)
		src.ID, src.Label = id, label
		programme := epg.Programme{ExternalID: label, Title: label + "programme", Start: now.Add(time.Hour), End: now.Add(2 * time.Hour)}
		began := *now
		if label == "slow" {
			began = began.Add(-time.Minute)
		}
		if err := s.storeRefresh(ctx, src, []epg.Programme{programme}, began); err != nil {
			t.Fatal(err)
		}
		if err := s.indexTitles(ctx); err != nil {
			t.Fatal(err)
		}
		if hits, err := searchIndex(ctx, s.DB, searchQuery{Text: label}); err != nil || len(hits) != 1 {
			t.Errorf("%s guide: %d hits, %v", label, len(hits), err)
		}
	}
}

// Titles are indexed while they play, before their length is known. A later
// search must offer the whole track, not one minute of it.
func TestSearchOffersTheWholeTrackOnceItsLengthIsKnown(t *testing.T) {
	s, _ := epgServer(t)
	ctx := context.Background()
	start := epgDay.Add(3 * time.Hour)
	titles := &metadata.Observer{DB: s.DB, Station: 1}
	if err := titles.Begin(ctx, 0, start.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	observe := func(at time.Time, raw string) {
		t.Helper()
		if _, _, err := titles.Observe(ctx, metadata.Observation{At: at, Raw: raw, Source: "icy"}); err != nil {
			t.Fatal(err)
		}
		if err := s.indexTitles(ctx); err != nil {
			t.Fatal(err)
		}
	}
	search := func(want int, parameters string) searchHit {
		t.Helper()
		var response struct {
			Hits []searchHit `json:"hits"`
		}
		w := call(s, http.MethodGet, "/api/search?q=Longsong"+parameters, "viewer", "")
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || len(response.Hits) != want {
			t.Fatalf("search %s: %d %s", parameters, w.Code, w.Body)
		}
		if want == 0 {
			return searchHit{}
		}
		return response.Hits[0]
	}
	clock := func(at time.Time) string { return at.Format(time.RFC3339) }
	observe(start, "Artist - Longsong")
	if hit := search(1, ""); hit.EndTime != clock(start.Add(time.Minute)) {
		t.Errorf("the playing track ends at %s, want a minute after its start", hit.EndTime)
	}
	observe(start.Add(4*time.Minute), "Artist - Nextsong")
	if n := count(t, s, `SELECT count(*) FROM metadata_logs WHERE raw_text='Artist - Longsong' AND duration_sec=240`); n != 1 {
		t.Fatal("the length of the first track was not stored")
	}
	hit := search(1, "")
	if want := clock(start.Add(4 * time.Minute)); hit.EndTime != want {
		t.Errorf("the hit ends at %s, want %s", hit.EndTime, want)
	}
	if want := clock(start.Add(4*time.Minute + clipPadding)); hit.Clip.EndTime != want {
		t.Errorf("the offered clip ends at %s, want %s", hit.Clip.EndTime, want)
	}
	// The dates of a search see the whole track too.
	search(1, "&from="+clock(start.Add(3*time.Minute)))
	search(0, "&from="+clock(start.Add(5*time.Minute)))
}

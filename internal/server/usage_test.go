package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/usage"
)

// usageNotifier collects alerts.
type usageNotifier struct {
	mu       sync.Mutex
	messages []string
}

func (n *usageNotifier) Notify(_ context.Context, text string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.messages = append(n.messages, text)
	return nil
}

func (n *usageNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.messages)
}

// inboundRecorder is a recorder manager that reports received bytes like
// recorder.Manager.InboundBytes and remembers the stations it stopped.
type inboundRecorder struct {
	fakeRecorder
	inbound map[int64]int64
	stopped []int64
}

func (f *inboundRecorder) InboundBytes() map[int64]int64 { return f.inbound }
func (f *inboundRecorder) Stop(ctx context.Context, id int64) error {
	f.stopped = append(f.stopped, id)
	return f.fakeRecorder.Stop(ctx, id)
}
func (f *inboundRecorder) CurrentTrack(int64) (string, *metadata.Track, string) { return "", nil, "" }

func usageMeterAt(db *sql.DB, cfg usage.Config, now *time.Time) *UsageMeter {
	m := NewUsageMeter(db, cfg)
	m.Now = func() time.Time { return *now }
	return m
}

func TestUsageCountersRollOverOnTheResetDayAndPersist(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 14, 23, 59, 0, 0, time.UTC)
	cfg := usage.Defaults()
	cfg.ResetDay = 15
	m := usageMeterAt(db, cfg, &now)
	m.AddIn(usageInStreams, 100)
	m.AddOut(usageOutWeb, 50)
	m.Record(destination.NameS3, destination.ClassA, 10, 0)
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if c := m.Get("data", "total"); c.In != 100 || c.Out != 60 {
		t.Fatalf("before the reset: %+v", c)
	}
	now = time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	if c := m.Get("data", "total"); c.In != 0 || c.Out != 0 {
		t.Fatalf("after the reset day: %+v", c)
	}
	// The destination counts per calendar month: still December.
	if c := m.Get("destination", "s3"); c.A != 1 || c.Out != 10 {
		t.Fatalf("destination in December: %+v", c)
	}
	m.AddIn(usageInStreams, 7)
	now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if c := m.Get("destination", "s3"); c.A != 0 {
		t.Fatalf("destination in January: %+v", c)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	var in int64
	if err := db.QueryRow(`SELECT bytes_in FROM go_usage_counters WHERE scope='data' AND key='total' AND month='2026-11-15'`).Scan(&in); err != nil || in != 100 {
		t.Fatalf("stored period 2026-11-15: %d %v", in, err)
	}
	if err := db.QueryRow(`SELECT bytes_in FROM go_usage_counters WHERE scope='in' AND key='streams' AND month='2026-12-15'`).Scan(&in); err != nil || in != 7 {
		t.Fatalf("stored period 2026-12-15: %d %v", in, err)
	}
	// A new meter (a restart) continues from the stored counters.
	now = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	again := usageMeterAt(db, cfg, &now)
	again.AddIn(usageInStreams, 3)
	if c := again.Get("data", "total"); c.In != 10 {
		t.Fatalf("after a restart: %+v", c)
	}
}

// The r2-free preset refuses the class A operation that would pass 900,000
// a month; the fake S3 server sees no request for it. The held copy waits,
// keeps its attempts and is uploaded after the monthly reset.
func TestR2FreePresetHoldsTheUploadOverTheCapUntilTheReset(t *testing.T) {
	f := destServer(t)
	cfg, err := usage.Parse(func(key string) string { return map[string]string{"OASA_S3_CAP_PRESET": "r2-free"}[key] })
	if err != nil {
		t.Fatal(err)
	}
	f.s.Usage = usageMeterAt(f.s.DB, cfg, f.now)
	for _, store := range f.s.Destinations {
		store.(destination.Meterable).SetMeter(f.s.Usage)
	}
	month := usage.MonthKey(*f.now)
	if _, err := f.s.DB.Exec(`INSERT INTO go_usage_counters(scope,key,month,ops_a,ops_b,updated_at) VALUES('destination','s3',?,899998,0,'x')`, month); err != nil {
		t.Fatal(err)
	}
	puts := func() int {
		n := 0
		for _, line := range f.s3.Requests() {
			if strings.HasPrefix(line, http.MethodPut+" ") {
				n++
			}
		}
		return n
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	first := out["id"].(string)
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, first); status != "verified" {
		t.Fatalf("first copy: %s %s", status, message)
	}
	if c := f.s.Usage.Get("destination", "s3"); c.A != 899999 || c.B < 1 {
		t.Fatalf("counted: %+v", c)
	}
	// The next upload needs one class A operation: 900,000 is still
	// allowed; a third one would pass the cap.
	f.s.Usage.Record("s3", destination.ClassA, 0, 0)
	before := puts()
	second := addClipCopy(t, f, "go-clip2")
	f.pass(t)
	status, _, _, message := copyState(t, f.s.DB, second)
	if status != "pending" || message != msgCapHeld || puts() != before {
		t.Fatalf("held copy: %s %q, PUTs %d -> %d", status, message, before, puts())
	}
	var attempts int
	if err := f.s.DB.QueryRow(`SELECT attempts FROM go_destination_uploads WHERE id=?`, second).Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("a hold counted an attempt: %d %v", attempts, err)
	}
	// The store itself refuses a request over the cap.
	clipPath := filepath.Join(f.s.Exports, "go-clip1.mp3")
	md5Hex, sha, size, err := fileDigests(context.Background(), clipPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Destinations["s3"].Put(context.Background(), "clips/x", clipPath,
		destination.Fingerprint{Size: size, MD5: md5Hex, SHA256: sha}, nil); !destination.CapReached(err) || puts() != before {
		t.Fatalf("direct put: %v", err)
	}
	if !f.s.Usage.DestinationBlocked("s3") {
		t.Fatal("the destination is not shown as blocked")
	}
	// Next month the held copy is uploaded.
	*f.now = time.Date(2026, 4, 1, 0, 0, 1, 0, time.UTC)
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, second); status != "verified" || puts() != before+1 {
		t.Fatalf("after the reset: %s %s", status, message)
	}
}

// addClipCopy adds a finished clip and queues its S3 copy directly.
func addClipCopy(t *testing.T, f *destFixture, id string) string {
	t.Helper()
	path := filepath.Join(f.s.Exports, id+".mp3")
	if err := os.WriteFile(path, bytes.Repeat([]byte(id), 500), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		VALUES(?,1,'Clip','2026-03-01T10:00:00Z','2026-03-01T10:05:00Z','mp3',?,?,?,'completed','2026-03-01T11:00:00Z')`,
		id, path, id+".mp3", len(id)*500); err != nil {
		t.Fatal(err)
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/"+id+"/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send %s: %d %v", id, code, out)
	}
	return out["id"].(string)
}

// usageSegment writes a 1000-byte segment of the retention fixture's
// station between start and start+5m.
func usageSegment(t *testing.T, f *retentionFixture, name string, start time.Time) (int64, string) {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 1000), 0600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	result, err := f.s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
		VALUES (1,?,?,?,?,300,1000,'completed',?)`, name, path, start.Format(time.RFC3339Nano),
		start.Add(5*time.Minute).Format(time.RFC3339Nano), start.Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	if _, err := f.s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`, id, info.Size(), info.ModTime().UnixNano()); err != nil {
		t.Fatal(err)
	}
	return id, path
}

// delete-oldest removes verified local offloads, but not a day the daily
// archive has not verified; when insufficient, new recordings are refused.
func TestStorageCapDeleteOldestKeepsUnverifiedDays(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	// Days that the rule still has to archive would keep every recording.
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET first_day='2026-11-01'`); err != nil {
		t.Fatal(err)
	}
	for _, d := range []struct{ day, status string }{{"2026-11-01", "verified"}, {"2026-11-02", "uploading"}} {
		if _, err := f.s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,?,?,'x','x')`, d.day, d.status); err != nil {
			t.Fatal(err)
		}
	}
	verifiedID, verified := usageSegment(t, f, "verified.mp3", time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	f.verifiedOffload(t, verifiedID, verified)
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), retentionCandidate{id: verifiedID, start: start, end: start.Add(5 * time.Minute)})
	_, unverified := usageSegment(t, f, "unverified.mp3", time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC))
	_, recent := usageSegment(t, f, "recent.mp3", time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC))
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 2100, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if exists(verified) || !exists(unverified) || !exists(recent) {
		t.Fatalf("after the first check: verified %v, unverified %v, recent %v", exists(verified), exists(unverified), exists(recent))
	}
	if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE segment_id=? AND local_state='removed'`, verifiedID); n != 1 {
		t.Fatalf("removed offloads: %d", n)
	}
	if f.s.Usage.Blocked("storage", 1) {
		t.Fatal("blocked although space was freed")
	}
	// A lower cap: still over it, and nothing more may be deleted: refuse.
	f.s.Usage.SetConfig(usage.Config{StorageCap: 1500, StorageAction: usage.ActionDeleteOldest, ResetDay: 1})
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(unverified) || !exists(recent) || !f.s.Usage.Blocked("storage", 1) {
		t.Fatalf("second check: unverified %v recent %v blocked %v", exists(unverified), exists(recent), f.s.Usage.Blocked("storage", 1))
	}
	if err := f.s.Usage.StartGate(1); !errors.Is(err, recorder.ErrCapReached) {
		t.Fatalf("start gate: %v", err)
	}
	// Without OASA_RETENTION_DELETE nothing is deleted at all.
	f.s.RetentionDelete = false
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified'`); err != nil {
		t.Fatal(err)
	}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(unverified) {
		t.Fatal("deleted without OASA_RETENTION_DELETE")
	}
}

func TestStorageCapBlocksWhenVerifiedCopiesCannotFreeEnough(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	f.s.RetentionDelete = true
	firstID, first := f.segment(t, "segment-000000001.mp3", 40)
	secondID, second := f.segment(t, "segment-000000002.mp3", 39)
	f.verifiedOffload(t, firstID, first)
	f.verifiedOffload(t, secondID, second)
	var key string
	if err := f.s.DB.QueryRow(`SELECT object_key FROM go_segment_offloads WHERE segment_id=?`, secondID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Offload.Store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 500, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if exists(first) || !exists(second) || !f.s.Usage.Blocked("storage", 1) {
		t.Fatalf("first=%t second=%t blocked=%t", exists(first), exists(second), f.s.Usage.Blocked("storage", 1))
	}
}

func TestStorageCapKeepsUnprovenDailyCoverage(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	f.s.RetentionDelete = true
	coverageRule(t, f.s)
	start := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	// Days that the rule still has to archive would keep the recording.
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET first_day='2026-11-01'`); err != nil {
		t.Fatal(err)
	}
	id, path := usageSegment(t, f, "old.mp3", start)
	f.verifiedOffload(t, id, path)
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), retentionCandidate{id: id, start: start, end: start.Add(5 * time.Minute)})
	var proof string
	if err := f.s.DB.QueryRow(`SELECT layout_proof_v1 FROM go_daily_archive_parts`).Scan(&proof); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout_proof_v1=''`); err != nil {
		t.Fatal(err)
	}
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 500, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(path) || !f.s.Usage.Blocked("storage", 1) {
		t.Fatalf("unproven: exists=%t blocked=%t", exists(path), f.s.Usage.Blocked("storage", 1))
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout_proof_v1=?`, proof); err != nil {
		t.Fatal(err)
	}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if exists(path) || f.s.Usage.Blocked("storage", 1) {
		t.Fatalf("proven: exists=%t blocked=%t", exists(path), f.s.Usage.Blocked("storage", 1))
	}
}

// stop refuses new recordings and clips and stops the recorder; nothing is
// deleted. Below the cap everything is allowed again.
func TestStorageCapStopRefusesRecordingsAndClips(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	_, path := usageSegment(t, f, "old.mp3", time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	rec := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	f.s.Recorders = rec
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 900, StorageAction: usage.ActionStop, ResetDay: 1}, &now)
	f.s.RetentionDelete = true
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(path) || len(rec.stopped) != 1 || rec.stopped[0] != 1 {
		t.Fatalf("stop: file %v, stopped %v", exists(path), rec.stopped)
	}
	if err := f.s.Usage.StartGate(1); !errors.Is(err, recorder.ErrCapReached) {
		t.Fatalf("start gate: %v", err)
	}
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = queueExportJob(ctx, tx, f.s.Exports, 1, now.Add(-time.Hour), now, "clip", archive.ExportOptions{Format: "mp3"}, ".mp3")
	tx.Rollback()
	if !errors.Is(err, errStorageCap) {
		t.Fatalf("clip over the cap: %v", err)
	}
	f.s.Usage.SetConfig(usage.Config{StorageCap: 1 << 20, StorageAction: usage.ActionStop, ResetDay: 1})
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Usage.StartGate(1); err != nil {
		t.Fatalf("after raising the cap: %v", err)
	}
	if blocked, err := storageBlocked(ctx, f.s.DB, 1); err != nil || blocked {
		t.Fatalf("clips after raising the cap: %v %v", blocked, err)
	}
}

// offload moves the oldest segments to the offload destination, then
// removes the local copies once they are verified there.
func TestStorageCapOffloadMovesTheOldestSegments(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	scratch := &Server{}
	_, _ = fakeDestinations(t, scratch, "size")
	f.s.Offload = &OffloadConfig{Store: scratch.Destinations["s3"], Destination: "s3"}
	f.s.Destinations = scratch.Destinations
	_, old := usageSegment(t, f, "old.mp3", time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	_, newer := usageSegment(t, f, "newer.mp3", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 1500, StorageAction: usage.ActionOffload, ResetDay: 1}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if f.s.Usage.Blocked("storage", 1) || rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE status='pending'`) == 0 {
		t.Fatal("the oldest segments were not queued for offload")
	}
	if err := f.s.OffloadPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if exists(old) || !exists(newer) {
		t.Fatalf("after offload: old %v newer %v", exists(old), exists(newer))
	}
	if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE local_state='removed'`); n != 1 {
		t.Fatalf("removed local copies: %d", n)
	}
}

// Received bytes come from the recorders' progress; a station's inbound
// cap refuses its new recordings, and with OASA_DATA_CAP_ENFORCE=stop
// stops the running recorder too.
func TestInboundCapFromRecorderProgress(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	rec := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}, inbound: map[int64]int64{1: 400}}
	f.s.Recorders = rec
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1, Enforce: usage.EnforceWarn, DataCapIn: 10_000}, &now)
	if _, err := f.s.DB.Exec(`INSERT INTO go_station_options(station_id,data_cap_in_bytes,updated_at) VALUES(1,1000,'x')`); err != nil {
		t.Fatal(err)
	}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	rec.inbound = map[int64]int64{1: 900}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if c := f.s.Usage.Get("station", "1"); c.In != 900 {
		t.Fatalf("station bytes: %+v", c)
	}
	if c := f.s.Usage.Get("in", usageInStreams); c.In != 900 {
		t.Fatalf("stream bytes: %+v", c)
	}
	// A restarted recorder manager starts counting from zero again.
	rec.inbound = map[int64]int64{1: 150}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if c := f.s.Usage.Get("station", "1"); c.In != 1050 {
		t.Fatalf("after a restart: %+v", c)
	}
	if err := f.s.Usage.StartGate(1); !errors.Is(err, recorder.ErrCapReached) || len(rec.stopped) != 0 {
		t.Fatalf("warn: gate %v, stopped %v", err, rec.stopped)
	}
	if err := f.s.Usage.StartGate(2); err != nil {
		t.Fatalf("another station: %v", err)
	}
	cfg := f.s.Usage.Config()
	cfg.Enforce = usage.EnforceStop
	f.s.Usage.SetConfig(cfg)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.stopped) != 1 {
		t.Fatalf("stop: %v", rec.stopped)
	}
}

// Each threshold warns once per period: 80 %, 95 % and 100 %, and again in
// the next period.
func TestUsageWarningsFireOnce(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1, Enforce: usage.EnforceWarn, DataCapOut: 1000}, &now)
	alerts := &usageNotifier{}
	step := func(add int64, want int) {
		t.Helper()
		f.s.Usage.AddOut(usageOutWeb, add)
		for i := 0; i < 2; i++ {
			if err := f.s.UsagePass(ctx, alerts); err != nil {
				t.Fatal(err)
			}
		}
		if alerts.count() != want {
			t.Fatalf("after adding %d: %d alerts, want %d: %v", add, alerts.count(), want, alerts.messages)
		}
	}
	step(500, 0)
	step(300, 1)
	step(10, 1)
	step(150, 2)
	step(100, 3)
	if !strings.Contains(alerts.messages[0], "80%") || !strings.Contains(alerts.messages[2], "reached its cap") {
		t.Fatalf("texts: %v", alerts.messages)
	}
	now = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	step(0, 3)
	step(850, 4)
}

// While the outgoing cap is reached, small API answers keep working and
// downloads above 1 MiB are refused before anything is sent.
func TestOutboundCapExemptsSmallResponses(t *testing.T) {
	f := destServer(t)
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1, DataCapOut: 1000}, f.now)
	f.s.Usage.AddOut(usageOutWeb, 1000)
	if code, out := f.call(t, "viewer", http.MethodGet, "/api/auth/me", ""); code != http.StatusOK {
		t.Fatalf("small answer: %d %v", code, out)
	}
	serve := func(length string, size int) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		w := f.s.countResponse(rec, usageOutWeb)
		if length != "" {
			w.Header().Set("Content-Length", length)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
		return rec
	}
	if rec := serve("2097152", 2<<20); rec.Code != http.StatusInsufficientStorage || strings.Contains(rec.Body.String(), "xxx") ||
		!strings.Contains(rec.Body.String(), msgOutboundCap) {
		t.Fatalf("large download: %d %q", rec.Code, rec.Body.String()[:min(rec.Body.Len(), 200)])
	}
	if rec := serve("524288", 512<<10); rec.Code != http.StatusOK || rec.Body.Len() != 512<<10 {
		t.Fatalf("small download: %d %d", rec.Code, rec.Body.Len())
	}
	if rec := serve("", 2<<20); rec.Body.Len() > usage.ExemptBytes {
		t.Fatalf("unknown length: %d bytes sent", rec.Body.Len())
	}
	// Below the cap a large download is sent.
	f.s.Usage.SetConfig(usage.Config{ResetDay: 1, DataCapOut: 1 << 40})
	if rec := serve("2097152", 2<<20); rec.Code != http.StatusOK || rec.Body.Len() != 2<<20 {
		t.Fatalf("below the cap: %d %d", rec.Code, rec.Body.Len())
	}
	if c := f.s.Usage.Get("out", usageOutWeb); c.Out < 1000+512<<10+2<<20 {
		t.Fatalf("counted: %+v", c)
	}
}

// GET /api/usage shows totals to users and details to admins; raising a cap
// needs no password, letting a cap delete recordings does; station caps go
// to the configuration export.
func TestUsageAPIAndCapsForm(t *testing.T) {
	f := destServer(t)
	f.s.Usage = usageMeterAt(f.s.DB, usage.Defaults(), f.now)
	code, out := f.call(t, "viewer", http.MethodGet, "/api/usage", "")
	if code != http.StatusOK || out["destinations"] != nil || out["local"] == nil {
		t.Fatalf("viewer: %d %v", code, out)
	}
	code, out = f.call(t, "admin", http.MethodGet, "/api/usage", "")
	if code != http.StatusOK || out["destinations"] == nil || out["stations"] == nil {
		t.Fatalf("admin: %d %v", code, out)
	}
	if code, _ := f.call(t, "viewer", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP":"1GiB"}}`); code != http.StatusForbidden {
		t.Fatalf("viewer save: %d", code)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP":"50GiB","OASA_DATA_CAP_OUT":"1TB"}}`); code != http.StatusOK {
		t.Fatalf("raise: %d %v", code, out)
	}
	if cfg := f.s.Usage.Config(); cfg.StorageCap != 50<<30 || cfg.DataCapOut != 1e12 {
		t.Fatalf("not applied at once: %+v", cfg)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP_ACTION":"delete-oldest"}}`); code != http.StatusForbidden {
		t.Fatalf("delete-oldest without a password: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"stations":[{"station_id":1,"storage_cap_bytes":2147483648,"storage_cap_action":"delete-oldest"}]}`); code != http.StatusForbidden {
		t.Fatalf("station delete-oldest without a password: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP":"lots"}}`); code != http.StatusBadRequest {
		t.Fatalf("invalid cap: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_TELEGRAM_TOKEN":"x"}}`); code != http.StatusBadRequest {
		t.Fatalf("other setting: %d", code)
	}
	body := `{"settings":{"OASA_STORAGE_CAP_ACTION":"delete-oldest"},"stations":[{"station_id":1,"storage_cap_bytes":2147483648,"storage_cap_action":"stop","data_cap_in_bytes":1000000000}],"password":"` + adminPassword + `"}`
	if code, out := f.call(t, "admin", http.MethodPost, "/api/usage/caps", body); code != http.StatusOK {
		t.Fatalf("with the password: %d %v", code, out)
	}
	if f.s.Usage.Config().StorageAction != usage.ActionDeleteOldest || f.s.Usage.stationCapsOf()[1].StorageCap != 2<<30 {
		t.Fatal("not applied")
	}
	// Lowering a cap that deletes needs the password too; raising it not.
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP":"10GiB"}}`); code != http.StatusForbidden {
		t.Fatalf("lowering a deleting cap: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_STORAGE_CAP":"60GiB"}}`); code != http.StatusOK {
		t.Fatalf("raising a deleting cap: %d", code)
	}
	doc, err := ExportConfig(context.Background(), f.s.DB, false, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	caps := doc.StationOptions["radio"].Caps
	if caps == nil || caps.StorageCapBytes != 2<<30 || caps.StorageCapAction != "stop" || caps.DataCapInBytes != 1e9 ||
		doc.Settings["OASA_STORAGE_CAP"] != "60GiB" || doc.Settings["OASA_STORAGE_CAP_ACTION"] != "delete-oldest" {
		t.Fatalf("export: %+v %v", caps, doc.Settings)
	}
	if code, out := f.call(t, "admin", http.MethodGet, "/api/usage", ""); code != http.StatusOK ||
		out["settings"].(map[string]any)["OASA_STORAGE_CAP"] != "60GiB" {
		t.Fatalf("form values: %v", out["settings"])
	}
}

// When the space is used by files delete-oldest cannot free, such as
// exports, no recording is deleted: new recordings are refused instead.
func TestStorageCapDeleteOldestKeepsRecordingsWhenTheyCannotFreeEnough(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	f.s.RetentionDelete = true
	_, old := usageSegment(t, f, "old.mp3", time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC))
	if err := os.MkdirAll(f.s.Exports, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.s.Exports, "clip.mp3"), bytes.Repeat([]byte("e"), 20000), 0600); err != nil {
		t.Fatal(err)
	}
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 2100, StorageAction: usage.ActionDeleteOldest, ResetDay: 1}, &now)
	for i := 0; i < 2; i++ {
		if err := f.s.UsagePass(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(old) || !f.s.Usage.Blocked("storage", 0) {
		t.Fatalf("recording kept %v, blocked %v", exists(old), f.s.Usage.Blocked("storage", 0))
	}
	if n := rows(t, f, `SELECT count(*) FROM go_retention_deletions`); n != 0 {
		t.Fatalf("tombstones: %d", n)
	}
}

// The shutdown flush counts the bytes received since the last check and
// saves them.
func TestFlushUsageCountsTheLastInboundBytes(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	rec := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}, inbound: map[int64]int64{1: 400}}
	f.s.Recorders = rec
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	rec.inbound = map[int64]int64{1: 700}
	if err := f.s.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	reloaded := usageMeterAt(f.s.DB, usage.Config{ResetDay: 1}, &now)
	if c := reloaded.Get("station", "1"); c.In != 700 {
		t.Fatalf("saved station bytes: %+v", c)
	}
}

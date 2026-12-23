package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

// updatingArchive is a fake Archive.org that keeps per-item metadata and
// files, and can inject errors.
type updatingArchive struct {
	mu         sync.Mutex
	items      map[string]*internetarchive.Item
	uploads    []string
	options    []internetarchive.UploadOptions
	writes     []internetarchive.Metadata
	uploadErr  error
	writeErr   error
	over       bool
	hits       []internetarchive.SearchHit
	searchErr  error
	searches   int
	itemReads  int
	limitCalls int
}

func newUpdatingArchive() *updatingArchive {
	return &updatingArchive{items: map[string]*internetarchive.Item{}}
}

func (a *updatingArchive) Upload(ctx context.Context, item, name, path string, m internetarchive.Metadata) error {
	return a.UploadWith(ctx, item, name, path, m, internetarchive.UploadOptions{})
}

func (a *updatingArchive) UploadWith(_ context.Context, item, name, path string, m internetarchive.Metadata, opts internetarchive.UploadOptions) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.uploads = append(a.uploads, item+"/"+name)
	a.options = append(a.options, opts)
	if err := a.uploadErr; err != nil {
		a.uploadErr = nil
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := md5.Sum(data)
	it, ok := a.items[item]
	if !ok {
		it = &internetarchive.Item{Exists: true}
		a.items[item] = it
	}
	if !ok && !opts.NoMeta {
		it.Metadata = m
	}
	for i, f := range it.Files {
		if f.Name == name {
			it.Files = append(it.Files[:i], it.Files[i+1:]...)
			break
		}
	}
	it.Files = append(it.Files, internetarchive.RemoteFile{Name: name, MD5: hex.EncodeToString(sum[:]), Size: int64(len(data))})
	return nil
}

func (a *updatingArchive) Verify(_ context.Context, item, name, md5sum string, size int64) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if it := a.items[item]; it != nil {
		for _, f := range it.Files {
			if f.Name == name {
				return f.MD5 == md5sum && f.Size == size, nil
			}
		}
	}
	return false, nil
}

func (a *updatingArchive) ItemMetadata(_ context.Context, item string) (internetarchive.Item, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.itemReads++
	if it := a.items[item]; it != nil {
		copied := *it
		copied.Files = append([]internetarchive.RemoteFile(nil), it.Files...)
		return copied, nil
	}
	return internetarchive.Item{}, nil
}

func (a *updatingArchive) UpdateMetadata(_ context.Context, item string, m internetarchive.Metadata) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.writeErr; err != nil {
		return "", err
	}
	a.writes = append(a.writes, m)
	if it := a.items[item]; it != nil {
		extra := it.Metadata.Extra
		it.Metadata = m
		it.Metadata.Extra = extra
	}
	return strconv.Itoa(len(a.writes)), nil
}

func (a *updatingArchive) CheckLimit(context.Context, string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.limitCalls++
	return a.over, nil
}

func (a *updatingArchive) SearchSource(context.Context, string) ([]internetarchive.SearchHit, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.searches++
	return a.hits, a.searchErr
}

func (a *updatingArchive) uploadCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.uploads)
}

// uploadAll runs the Archive.org worker until nothing is pending or staged,
// skipping the verification waits, then completes the days.
func uploadAll(t *testing.T, s *Server) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 40; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET updated_at='2000-01-01T00:00:00Z',next_check_at='' WHERE status IN ('staged','uncertain')`); err != nil {
			t.Fatal(err)
		}
		var open int
		_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE status IN ('pending','staged','uncertain')`).Scan(&open)
		if open == 0 {
			break
		}
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
}

func uploadingFixture(t *testing.T, options string) (*Server, *updatingArchive, time.Time) {
	t.Helper()
	s, day := dailyFixture(t)
	fake := newUpdatingArchive()
	s.Archive = fake
	s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	if options != "" {
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET ` + options); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	return s, fake, day
}

func metadataState(t *testing.T, s *Server) (string, string) {
	t.Helper()
	var status, message string
	if err := s.DB.QueryRow(`SELECT status,error FROM go_daily_archive_metadata WHERE station_id=1 AND day='2026-03-01'`).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	return status, message
}

func TestDailyMetadataUnchangedDayDoesNotWrite(t *testing.T) {
	s, fake, _ := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	// Golden check: notes and description rebuilt from the stored layout
	// equal the bytes made at render time.
	info, err := s.dayInfoFor(ctx, 1, "2026-03-01", false)
	if err != nil {
		t.Fatal(err)
	}
	var notesPath, description string
	if err := s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='notes'`).Scan(&notesPath); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(`SELECT description FROM go_daily_archive_files WHERE kind='audio'`).Scan(&description); err != nil {
		t.Fatal(err)
	}
	notes, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.notes() != string(notes) || info.description() != description {
		t.Fatalf("rebuilt notes or description differ:\n%s\n---\n%s", info.notes(), notes)
	}
	// Day mode: the audio is sent without derive, the notes (last) with it.
	if len(fake.options) != 2 || !fake.options[0].SkipDerive || fake.options[1].SkipDerive || !fake.options[1].NoMeta ||
		fake.uploads[0] != "testradio-20260301/testradio-20260301.mp3" {
		t.Fatalf("uploads %v options %+v", fake.uploads, fake.options)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, message := metadataState(t, s); status != "current" || len(fake.writes) != 0 {
		t.Fatalf("metadata %s %s, %d writes", status, message, len(fake.writes))
	}
}

func TestDailyMetadataRefreshOnNewTitle(t *testing.T) {
	s, fake, day := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	at := day.Add(13 * time.Second)
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Late & <new>',?,?,'x')`,
		at.Format(time.RFC3339), float64(at.UnixNano())/1e9); err != nil {
		t.Fatal(err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := metadataState(t, s); status != "pending" || len(fake.writes) != 0 {
		t.Fatalf("written before the settle time: %s %d", status, len(fake.writes))
	}
	now := s.clock().Add(16 * time.Minute)
	s.Now = func() time.Time { return now }
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 1 || !strings.Contains(fake.writes[0].Description, "Late &amp; &lt;new&gt;") {
		t.Fatalf("writes %+v", fake.writes)
	}
	if status, _ := metadataState(t, s); status != "current" {
		t.Fatalf("status %s", status)
	}
	now = now.Add(2 * time.Hour)
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 1 {
		t.Fatalf("written again: %d", len(fake.writes))
	}
	// A station rename gives exactly one write with the new title.
	if _, err := s.DB.Exec(`UPDATE stations SET name='Renamed Radio'`); err != nil {
		t.Fatal(err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Minute)
	}
	if len(fake.writes) != 2 || fake.writes[1].Title != "Renamed Radio – 2026-03-01 (UTC)" || fake.writes[1].Subjects[2] != "Renamed Radio" {
		t.Fatalf("rename writes %+v", fake.writes)
	}
	// A new probe of the source does not change what is desired.
	var before string
	_ = s.DB.QueryRow(`SELECT desired_sha256 FROM go_daily_archive_metadata`).Scan(&before)
	if _, err := s.DB.Exec(`INSERT INTO go_station_sources(station_id,codec,bit_rate,decision,updated_at) VALUES(1,'aac',96000,'copy','x')
		ON CONFLICT(station_id) DO UPDATE SET codec='aac'`); err != nil {
		t.Logf("source table: %v", err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	var after string
	_ = s.DB.QueryRow(`SELECT desired_sha256 FROM go_daily_archive_metadata`).Scan(&after)
	if before != after {
		t.Fatal("a source re-probe changed the desired metadata")
	}
}

func TestDailyMetadataLimits(t *testing.T) {
	s, fake, _ := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	if _, err := s.DB.Exec(`UPDATE stations SET name='Other Name'`); err != nil {
		t.Fatal(err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil { // init GET
		t.Fatal(err)
	}
	now := s.clock().Add(20 * time.Minute)
	s.Now = func() time.Time { return now }
	// A Retry-After answer moves the next attempt.
	fake.writeErr = &internetarchive.RetryError{After: 2 * time.Hour}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	var next string
	var attempts int
	_ = s.DB.QueryRow(`SELECT next_attempt_at,attempts FROM go_daily_archive_metadata`).Scan(&next, &attempts)
	if next != copyStamp(now.Add(2*time.Hour)) || attempts != 1 {
		t.Fatalf("retry: %s %d", next, attempts)
	}
	// Eight failed attempts make it failed.
	for i := 0; i < 8; i++ {
		now = now.Add(7 * time.Hour)
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := metadataState(t, s); status != "failed" {
		t.Fatalf("status after retries: %s", status)
	}
	// The 24-hour cap counts every write.
	fake.writeErr = nil
	s.ArchiveUpdates.MetadataPerDay = 1
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_metadata SET status='pending',attempts=0,next_attempt_at=''`); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 0 {
		t.Fatalf("written over the 24-hour cap: %d", len(fake.writes))
	}
	// A forced refresh bypasses the settle time and the item gap, but not
	// the one-minute gap between writes.
	s.ArchiveUpdates.MetadataPerDay = 50
	if queued, err := requestDayRefresh(ctx, s.DB, 1, "2026-03-01", now); err != nil || !queued {
		t.Fatalf("refresh %v %v", queued, err)
	}
	if err := s.dailyPass(ctx); err != nil { // the scan runs at once for a refresh
		t.Fatal(err)
	}
	if err := s.processArchiveMetadata(ctx); err != nil { // init GET
		t.Fatal(err)
	}
	s.archiveState.lastMetadataWrite = now.Add(-30 * time.Second)
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 0 {
		t.Fatal("the one-minute gap was not respected")
	}
	s.archiveState.lastMetadataWrite = time.Time{}
	if err := s.processArchiveMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.writes) != 1 {
		t.Fatalf("forced write: %d", len(fake.writes))
	}
	// A write interrupted by a crash goes back to pending at startup.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_metadata SET status='writing'`); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	s.ArchiveUpdates.MetadataPerDay = 0
	_ = s.RunArchiveUploads(runCtx)
	if status, _ := metadataState(t, s); status != "held" && status != "pending" {
		t.Fatalf("interrupted write: %s", status)
	}
}

func TestDailyMetadataLegacyBackfill(t *testing.T) {
	s, _, _ := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	// Make the day look like one rendered before parts existed.
	if _, err := s.DB.Exec(`DELETE FROM go_daily_archive_parts`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.desiredDayMetadata(ctx, 1, "2026-03-01"); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	var parts int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_parts WHERE part='day' AND status='verified'`).Scan(&parts)
	if parts != 1 {
		t.Fatal("no part backfilled")
	}
	var proof string
	if err := s.DB.QueryRow(`SELECT layout_proof_v1 FROM go_daily_archive_parts WHERE part='day'`).Scan(&proof); err != nil || proof != "" {
		t.Fatalf("reconstructed layout has evidence %q: %v", proof, err)
	}
	if _, err := s.DB.Exec(`DELETE FROM go_daily_archive_parts; DELETE FROM segments WHERE start_time LIKE '%00:00:12%'`); err != nil {
		t.Fatal(err)
	}
	if err := s.syncDayMetadata(ctx, 1, "2026-03-01", "testradio-20260301", false); err != nil {
		t.Fatal(err)
	}
	if status, message := metadataState(t, s); status != "held" || message != errLegacyLayout {
		t.Fatalf("held: %s %s", status, message)
	}
}

func TestLateTranscriptsAddedToVerifiedDay(t *testing.T) {
	s, fake, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES('tr-1',1,?,?,'en','local','completed',1,'2026-03-02T00:00:00Z','x')`,
		day.Format(time.RFC3339Nano), day.Add(20*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	line := func(seq int, at time.Duration, text string) {
		from := float64(day.Add(at).UnixNano()) / 1e9
		if _, err := s.DB.Exec(`INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tr-1',?,?,?,?)`, seq, from, from+1, text); err != nil {
			t.Fatal(err)
		}
	}
	line(0, 11*time.Second, "Hello there")
	line(1, 8*time.Second, "in the gap")
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "updating" {
		t.Fatalf("status %s", status)
	}
	var srtPath, txtPath string
	_ = s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='subtitles' AND revision=1`).Scan(&srtPath)
	_ = s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='transcript' AND revision=1`).Scan(&txtPath)
	srt, _ := os.ReadFile(srtPath)
	txt, _ := os.ReadFile(txtPath)
	if !strings.Contains(string(srt), "00:00:07,000 --> 00:00:08,000\nHello there") || !strings.Contains(string(txt), "left out: 1") ||
		filepath.Base(srtPath) != "testradio-20260301.srt" {
		t.Fatalf("srt %q txt %q", srt, txt)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	// Another line makes revision 2, uploaded keeping the old version.
	line(2, 12*time.Second, "More words")
	before := fake.uploadCount()
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	var superseded int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE kind='transcript' AND status='superseded' AND revision=1`).Scan(&superseded)
	keep := false
	for i, name := range fake.uploads[before:] {
		if strings.HasSuffix(name, "-transcript.txt") && fake.options[before+i].KeepOldVersion {
			keep = true
		}
	}
	if superseded != 1 || !keep {
		t.Fatalf("revision 2: superseded %d keep %v uploads %v", superseded, keep, fake.uploads[before:])
	}
}

func TestLateTranscriptsNeedTheRuleFlag(t *testing.T) {
	s, _, day := uploadingFixture(t, "")
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES('tr-1',1,?,?,'en','local','completed',1,'x','x'); INSERT INTO go_transcript_lines VALUES('tr-1',0,?,?,'hi')`,
		day.Format(time.RFC3339Nano), day.Add(20*time.Second).Format(time.RFC3339Nano),
		float64(day.Add(time.Second).Unix()), float64(day.Add(2*time.Second).Unix())); err != nil {
		t.Fatal(err)
	}
	if err := s.scanDailyUpdates(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	var files int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE kind IN ('transcript','subtitles')`).Scan(&files)
	if files != 0 {
		t.Fatalf("%d transcript files without the rule flag", files)
	}
}

func TestLateAudioSupplement(t *testing.T) {
	s, _, day := uploadingFixture(t, "late_audio=1,update_metadata=1")
	ctx := context.Background()
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_days SET late_until=?`, copyStamp(s.clock().Add(10*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Recordings, "test", "run-1", "late.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=330:sample_rate=44100:duration=12",
		"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	if err := archive.IndexFileAt(ctx, s.DB, s.Recordings, 1, path, day.Add(20*time.Second), 12*time.Second); err != nil {
		t.Fatal(err)
	}
	var lateID int64
	if err := s.DB.QueryRow(`SELECT id FROM segments WHERE filepath LIKE '%late.mp3'`).Scan(&lateID); err != nil {
		t.Fatal(err)
	}
	// At least 10 s of recovered audio make a supplement (the gap after
	// 00:00:14). Retention keeps the recovered segment while additions are possible.
	protections, err := loadProtections(ctx, s.DB, 1, s.clock())
	if err != nil || !protections.protects(retentionCandidate{id: lateID, start: day.Add(20 * time.Second), end: day.Add(32 * time.Second)}) {
		t.Fatalf("late segment not protected: %v", err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	var status string
	_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE part='late01'`).Scan(&status)
	if status != "detected" {
		t.Fatalf("late01 %q", status)
	}
	now := s.clock().Add(31 * time.Minute)
	s.Now = func() time.Time { return now }
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE part='late01'`).Scan(&status)
	audio := filepath.Join(s.Exports, "daily", "test", "testradio-20260301-late01.mp3")
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", audio).Output()
	duration, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if status != "rendered" || err != nil || duration < 11.5 || duration > 12.5 {
		t.Fatalf("late01 %s duration %v %v", status, duration, err)
	}
	requireRenderedLayoutEvidence(t, s, "2026-03-01", "late01")
	var notesPath string
	_ = s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE kind='notes' AND revision=2`).Scan(&notesPath)
	notes, _ := os.ReadFile(notesPath)
	if !strings.Contains(string(notes), "LATE ADDITIONS") || !strings.Contains(string(notes), "testradio-20260301-late01.mp3") {
		t.Fatalf("notes revision 2: %s", notes)
	}
	if day, _ := dayStatus(t, s, "2026-03-01"); day != "updating" {
		t.Fatalf("day %s", day)
	}
	// Until the supplement is verified, the segment stays protected.
	protections, _ = loadProtections(ctx, s.DB, 1, s.clock())
	if !protections.protects(retentionCandidate{id: lateID, start: day.Add(20 * time.Second), end: day.Add(32 * time.Second)}) {
		t.Fatal("late segment unprotected before verification")
	}
	uploadAll(t, s)
	if st, message := dayStatus(t, s, "2026-03-01"); st != "verified" {
		t.Fatalf("status %s: %s", st, message)
	}
}

func TestEmptyDayWithLateAudioGoesBackToPending(t *testing.T) {
	s, day := dailyFixture(t)
	s.Archive = newUpdatingArchive()
	s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,late_audio)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x',1);
		INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','empty','x','x')`); err != nil {
		t.Fatal(err)
	}
	_ = day
	if err := s.scanDailyUpdates(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "pending" {
		t.Fatalf("status %s", status)
	}
}

func TestVerifiedDayKeepsRecordingsIncludingLateSegments(t *testing.T) {
	s, day := dailyFixture(t)
	ctx := context.Background()
	s.Archive = newUpdatingArchive()
	s.RetentionDelete = true
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,
		delete_recordings) VALUES(1,1,1,'testradio','original','2026-03-01','x','x',1)`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	// A recording salvaged after rendering, in the gap: never uploaded.
	path := filepath.Join(s.Recordings, "test", "run-1", "salvaged.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=330:sample_rate=44100:duration=2",
		"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	if err := archive.IndexFileAt(ctx, s.DB, s.Recordings, 1, path, day.Add(7*time.Second), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	var left []string
	rows, _ := s.DB.Query(`SELECT filename FROM segments`)
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		left = append(left, name)
	}
	rows.Close()
	if len(left) != 6 {
		t.Fatalf("left %v", left)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("the salvaged file was removed")
	}
}

func TestDailyRetryKeepsVerifiedFiles(t *testing.T) {
	s, day := dailyFixture(t)
	ctx := context.Background()
	fake := newUpdatingArchive()
	s.Archive = fake
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveUpload(ctx); err != nil { // the audio
		t.Fatal(err)
	}
	fake.uploadErr = &internetarchive.RejectedError{Status: 400}
	if err := s.processArchiveUpload(ctx); err != nil { // the notes, refused
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "failed" {
		t.Fatalf("status %s", status)
	}
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodPost, "http://example.test/api/daily-archive/days/1/2026-03-01/retry", strings.NewReader("{}"))
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), "uploading") {
		t.Fatalf("retry %d %s", w.Code, w.Body)
	}
	before := fake.uploadCount()
	uploadAll(t, s)
	if fake.uploadCount() != before+1 || !strings.HasSuffix(fake.uploads[len(fake.uploads)-1], "-notes.txt") {
		t.Fatalf("uploads after retry: %v", fake.uploads)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s", status)
	}
	_ = day
}

// hourlyFixture adds segments around the first hour boundary: 00:59:59
// (crossing into hour 01) and 01:00:10.
func hourlyFixture(t *testing.T) (*Server, *updatingArchive, time.Time) {
	t.Helper()
	s, day := dailyFixture(t)
	dir := filepath.Join(s.Recordings, "test", "run-1")
	for i, start := range []time.Duration{59*time.Minute + 59*time.Second, time.Hour + 10*time.Second} {
		path := filepath.Join(dir, "hour-"+strconv.Itoa(i)+".mp3")
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=2",
			"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		from := day.Add(start)
		if _, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(1,?,?,?,?,2,1,'mp3','completed','x')`, filepath.Base(path), path, from.Format(time.RFC3339Nano),
			from.Add(2*time.Second).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	fake := newUpdatingArchive()
	s.Archive = fake
	s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,period)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x','hour')`); err != nil {
		t.Fatal(err)
	}
	return s, fake, day
}

func TestHourlyUploads(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	ctx := context.Background()
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "hourly" {
		t.Fatalf("status %s", status)
	}
	requireRenderedLayoutEvidence(t, s, "2026-03-01", "h00")
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.uploads) != 1 || fake.uploads[0] != "testradio-20260301/testradio-20260301-h00.mp3" || !fake.options[0].SkipDerive {
		t.Fatalf("uploads %v %+v", fake.uploads, fake.options)
	}
	if from, ok, err := dailyProtectFrom(ctx, s.DB, 1); err != nil || !ok || !from.Equal(day.Add(time.Hour)) {
		t.Fatalf("protection %v %v %v", from, ok, err)
	}
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	var empty, rendered int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_parts WHERE day='2026-03-01' AND status='empty'`).Scan(&empty)
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_parts WHERE day='2026-03-01' AND status='verified'`).Scan(&rendered)
	if empty != 22 || rendered != 2 {
		t.Fatalf("parts: %d empty %d verified", empty, rendered)
	}
	last := len(fake.uploads) - 1
	if !strings.HasSuffix(fake.uploads[last], "testradio-20260301-notes.txt") || fake.options[last].SkipDerive {
		t.Fatalf("notes upload %v %+v", fake.uploads, fake.options)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	// One forced final description write, although update_metadata is off.
	for i := 0; i < 3; i++ {
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.writes) != 1 || strings.Contains(fake.writes[0].Description, "in progress") {
		t.Fatalf("final writes %+v", fake.writes)
	}
}

func TestHourlyMetadataLimitZeroHolds(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	ctx := context.Background()
	s.ArchiveUpdates.MetadataPerDay = 0
	// Hour 00 is uploaded with the interim description.
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	for i := 0; i < 3; i++ {
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The interim description on Archive.org differs from the final one,
	// which is held while description updates are off.
	if status, _ := metadataState(t, s); status != "held" || len(fake.writes) != 0 {
		t.Fatalf("status %s writes %d", status, len(fake.writes))
	}
}

func TestHourlyDeleteAfterVerifyPerPart(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	ctx := context.Background()
	s.RetentionDelete = true
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_after_verify=1,delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if _, err := os.Stat(filepath.Join(s.Exports, "daily", "test", "testradio-20260301-h00.mp3")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("h00 kept after verification: %v", err)
	}
	segments := func() string {
		var names []string
		rows, _ := s.DB.Query(`SELECT filename FROM segments ORDER BY filename`)
		for rows.Next() {
			var name string
			_ = rows.Scan(&name)
			names = append(names, name)
		}
		rows.Close()
		return strings.Join(names, ",")
	}
	// Verified rendered hours do not prove source segment bytes.
	want := "hour-0.mp3,hour-1.mp3,segment-000000000.mp3,segment-000000001.mp3,segment-000000002.mp3,segment-000000003.mp3,segment-000000004.mp3"
	if got := segments(); got != want {
		t.Fatalf("after h00: %s", got)
	}
	s.Now = func() time.Time { return day.Add(2*time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if got := segments(); got != want {
		t.Fatalf("after h01: %s", got)
	}
	_ = fake
}

func TestHourlySkipFinishesDay(t *testing.T) {
	s, _, day := hourlyFixture(t)
	ctx := context.Background()
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodPost, "http://example.test/api/daily-archive/days/1/2026-03-01/skip", strings.NewReader("{}"))
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("skip %d %s", w.Code, w.Body)
	}
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
}

func TestDailyRuleSavePasswordAndValidation(t *testing.T) {
	s, _ := dailyFixture(t)
	s.Archive = newUpdatingArchive()
	if err := Bootstrap(context.Background(), s.DB, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	var admin User
	_ = s.DB.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role)
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	post := func(body string) int {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/daily-archive/rules", strings.NewReader(body))
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	base := `{"station_id":1,"enabled":true,"format":"auto","first_day":"2026-03-01","item_prefix":"testradio"`
	if code := post(base + `,"upload":false,"period":"hour"}`); code != http.StatusBadRequest {
		t.Fatalf("hour without upload: %d", code)
	}
	if code := post(base + `,"upload":true,"period":"week","rights_confirmed":true}`); code != http.StatusBadRequest {
		t.Fatalf("bad period: %d", code)
	}
	if code := post(strings.Replace(base, `"testradio"`, `"TestRadio"`, 1) + `,"upload":true,"rights_confirmed":true}`); code != http.StatusBadRequest {
		t.Fatalf("uppercase prefix: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":false,"period":"hour"}`); code != http.StatusBadRequest {
		t.Fatalf("no rights: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":true,"update_metadata":true}`); code != http.StatusOK {
		t.Fatalf("plain save: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":true,"delete_recordings":true}`); code != http.StatusForbidden {
		t.Fatalf("deletion without password: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":true,"delete_recordings":true,"password":"` + adminPassword + `"}`); code != http.StatusOK {
		t.Fatalf("deletion with password: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":true,"delete_recordings":true}`); code != http.StatusOK {
		t.Fatalf("unchanged re-save: %d", code)
	}
	if code := post(base + `,"upload":true,"rights_confirmed":true,"delete_recordings":true,"period":"hour"}`); code != http.StatusForbidden {
		t.Fatalf("day to hour with deletion: %d", code)
	}
	var period string
	_ = s.DB.QueryRow(`SELECT period FROM go_daily_archive_rules`).Scan(&period)
	if period != "day" {
		t.Fatalf("period %s", period)
	}
}

func TestMigrateDailyArchiveUpdates(t *testing.T) {
	root := t.TempDir()
	db, err := OpenDatabase(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	// Make the database look like one from before this feature.
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'R','r','https://r.example/','x');
		INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','verified','x','x');
		INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,layout,created_at,updated_at)
		VALUES(1,'2026-03-01','day','start','end','verified','{}','x','x');
		ALTER TABLE go_daily_archive_parts DROP COLUMN layout_proof_v1;
		DROP INDEX idx_go_daily_files_revision; DROP INDEX idx_go_daily_files_day;
		ALTER TABLE go_daily_archive_files DROP COLUMN part; ALTER TABLE go_daily_archive_files DROP COLUMN revision;
		ALTER TABLE go_daily_archive_rules DROP COLUMN late_audio;
		INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
		VALUES('a',1,'2026-03-01','notes','n.txt','p','s',1,'failed','2026-03-02T01:00:00Z','x'),
		('b',1,'2026-03-01','notes','n.txt','p','s',1,'verified','2026-03-02T02:00:00Z','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for i := 0; i < 2; i++ {
		db, err = OpenDatabase(context.Background(), root)
		if err != nil {
			t.Fatal(err)
		}
		var revisions string
		if err := db.QueryRow(`SELECT group_concat(id||revision||part,',') FROM (SELECT * FROM go_daily_archive_files ORDER BY id)`).Scan(&revisions); err != nil {
			t.Fatal(err)
		}
		if revisions != "a1day,b2day" {
			t.Fatalf("revisions %s", revisions)
		}
		var lateAudio int
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('go_daily_archive_rules') WHERE name='late_audio'`).Scan(&lateAudio); err != nil || lateAudio != 1 {
			t.Fatalf("late_audio column %d %v", lateAudio, err)
		}
		var layout, proof string
		if err := db.QueryRow(`SELECT layout,layout_proof_v1 FROM go_daily_archive_parts WHERE part='day'`).Scan(&layout, &proof); err != nil || layout != "{}" || proof != "" {
			t.Fatalf("legacy layout %q proof %q: %v", layout, proof, err)
		}
		if _, err := db.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at,revision)
			VALUES('c',1,'2026-03-01','notes','n.txt','p','s',1,'pending','x','x',2)`); err == nil {
			t.Fatal("duplicate revision accepted")
		}
		db.Close()
	}
}

// An hour verified on Archive.org keeps its local file and recordings
// while a private copy of it is pending, and for good when that copy was
// verified by size only.
func TestHourlyDeleteWaitsForPrivateCopies(t *testing.T) {
	s, _, day := hourlyFixture(t)
	ctx := context.Background()
	s.RetentionDelete = true
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_after_verify=1,delete_recordings=1`); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,remote_key,path,status,created_at,updated_at)
		SELECT 'copy-h00','ftp','daily',id,station_id,day,'daily/h00.mp3',path,'pending','x','x' FROM go_daily_archive_files WHERE part='h00' AND kind='audio'`); err != nil {
		t.Fatal(err)
	}
	h00 := filepath.Join(s.Exports, "daily", "test", "testradio-20260301-h00.mp3")
	segments := func() int {
		var n int
		_ = s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&n)
		return n
	}
	all := segments()
	uploadAll(t, s)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h00); err != nil || segments() != all {
		t.Fatalf("pending copy: file %v, segments %d", err, segments())
	}
	// Verified by size only: the part is done, but nothing is deleted.
	if _, err := s.DB.Exec(`UPDATE go_destination_uploads SET status='verified',verify_grade='size' WHERE id='copy-h00'`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	var part string
	_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE day='2026-03-01' AND part='h00'`).Scan(&part)
	if _, err := os.Stat(h00); err != nil || segments() != all || part != "verified" {
		t.Fatalf("weak copy: file %v, segments %d, part %s", err, segments(), part)
	}
	// A checksum-verified copy allows deleting the rendered file, not sources.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_parts SET status='rendered' WHERE part='h00';
		UPDATE go_destination_uploads SET verify_grade='checksum' WHERE id='copy-h00'`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h00); !errors.Is(err, os.ErrNotExist) || segments() != all {
		t.Fatalf("verified copy: file %v, segments %d", err, segments())
	}
}

// Two workers revising the same day file at once get distinct revisions,
// and each row's SHA-256 matches its file.
func TestDayFileRevisionsAreSerialised(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,updated_at)
		VALUES(1,1,0,'testradio','original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','verified','x','x')`); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func(i int) {
			_, err := s.writeDayFileRevision(ctx, 1, "2026-03-01", "notes", "day", "notes.txt", []byte("body "+strconv.Itoa(i)), false)
			errs <- err
		}(i)
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.DB.Query(`SELECT path,sha256 FROM go_daily_archive_files WHERE filename='notes.txt'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var path, sum string
		if err := rows.Scan(&path, &sum); err != nil {
			t.Fatal(err)
		}
		got, _, err := fileDigest(path)
		if err != nil || got != sum {
			t.Fatalf("%s: %v, content does not match its row", path, err)
		}
		n++
	}
	if n != 8 {
		t.Fatalf("revisions: %d", n)
	}
}

// An hour whose rendering is cut off by a restart is rendered again, so the
// hourly day can finish.
func TestInterruptedHourIsRenderedAgainAfterRestart(t *testing.T) {
	s, _, day := hourlyFixture(t)
	partStatus := func(part string) string {
		var status string
		_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE station_id=1 AND day='2026-03-01' AND part=?`, part).Scan(&status)
		return status
	}
	// The process stops while ffmpeg renders hour 00.
	dir := t.TempDir()
	started, slow, real := filepath.Join(dir, "started"), filepath.Join(dir, "ffmpeg"), s.FFmpeg
	if err := os.WriteFile(slow, []byte("#!/bin/sh\n: > '"+started+"'\nexec sleep 60\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.FFmpeg = slow
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = s.dailyPass(ctx)
	}()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			stop()
			t.Fatal("rendering did not start")
		}
	}
	stop()
	<-stopped
	t.Logf("hour 00 after the stop: %s", partStatus("h00"))

	// The service starts again; one pass renders the rest of the day.
	s.FFmpeg = real
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	ctx, stop = context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- s.RunDailyArchive(ctx, time.Hour) }()
	for deadline := time.Now().Add(2 * time.Minute); partStatus("h23") != "empty" && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if status := partStatus("h23"); status != "empty" {
		t.Fatalf("the pass after the restart did not reach hour 23: %q", status)
	}
	if status := partStatus("h00"); status != "rendered" && status != "verified" {
		t.Errorf("hour 00 is %q after the restart", status)
	}
	// The first round uploads the hours and finishes the day, the second
	// uploads the notes.
	uploadAll(t, s)
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Errorf("the day is stuck: %s (%s)", status, message)
	}
}

// A stop while an hourly day is being finished changes nothing about the day:
// the next start writes its notes.
func TestStopWhileAnHourlyDayIsFinishedDoesNotFailIt(t *testing.T) {
	s, _, day := hourlyFixture(t)
	at := day.Add(25*time.Hour + 16*time.Minute)
	s.Now = func() time.Time { return at }
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "hourly" {
		t.Fatalf("before the end of the grace: %s (%s)", status, message)
	}
	// The worker is stopped once it has found the day to finish.
	ctx, stop := context.WithCancel(context.Background())
	at = day.Add(26*time.Hour + time.Minute)
	s.Now = func() time.Time { stop(); return at }
	if err := s.finishHourlyDays(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "hourly" || message != "" {
		t.Errorf("after the stop the day is %s (%s)", status, message)
	}
	s.Now = func() time.Time { return at }
	uploadAll(t, s)
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || !strings.Contains(fileStates(t, s), "notes:verified") {
		t.Errorf("after the restart the day is %s (%s), files %s", status, message, fileStates(t, s))
	}
}

// An hourly day that failed while its notes were written, after all its hours
// were done, has no failed file or part; Retry finishes it all the same.
func TestRetryFinishesAnHourlyDayWhoseNotesFailed(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	ctx := context.Background()
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	blocked := filepath.Join(s.Exports, "daily", "test", "testradio-20260301-notes.txt")
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" {
		t.Fatalf("without room for the notes: %s (%s)", status, message)
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", code, body)
	}
	uploadAll(t, s)
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fake.uploadCount() != 3 {
		t.Errorf("after the retry the day is %s (%s), uploads %v", status, message, fake.uploads)
	}
	// Nothing is left to retry.
	if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusConflict {
		t.Errorf("retry of the finished day: %d %s", code, body)
	}
}

// A day that was started with hourly uploads is finished, and its
// remaining hours are archived, after the rule changes to daily or local.
func TestHourlyDayFinishesAfterTheRuleChanges(t *testing.T) {
	for name, rule := range map[string]string{
		"daily": `{"station_id":1,"enabled":true,"upload":true,"item_prefix":"testradio","format":"original","first_day":"2026-03-01","rights_confirmed":true,"period":"day"}`,
		"local": `{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"2026-03-01"}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, _, day := hourlyFixture(t)
			ctx := context.Background()
			s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			if code, body := adminPost(t, s, "/api/daily-archive/rules", rule); code != http.StatusOK {
				t.Fatalf("save %d %s", code, body)
			}
			for days := 1; days <= 3; days++ {
				at := day.Add(time.Duration(days)*24*time.Hour + 3*time.Hour)
				s.Now = func() time.Time { return at }
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			uploadAll(t, s)
			if status, message := dayStatus(t, s, "2026-03-01"); status == "hourly" {
				t.Errorf("two days after its end the day is still %q (%s)", status, message)
			}
			// 10 s in hour 00, then 00:59:59-01:00:01 and 01:00:10-01:00:12.
			var recorded float64
			_ = s.DB.QueryRow(`SELECT COALESCE(sum(recorded_seconds),0) FROM go_daily_archive_parts WHERE station_id=1 AND day='2026-03-01'`).Scan(&recorded)
			if recorded < 13.5 {
				t.Errorf("only %.1f of 14 recorded seconds were archived", recorded)
			}
			if from, ok, err := dailyProtectFrom(ctx, s.DB, 1); err != nil || !ok || from.Before(day.AddDate(0, 0, 1)) {
				t.Errorf("retention still keeps everything from %v (%v %v)", from, ok, err)
			}
		})
	}
}

// Hours queued before uploading was turned off settle the day; the hours
// after it stay on this server, and nothing else is sent to Archive.org.
func TestHourlyDayKeepsLaterHoursLocalWhenUploadingIsTurnedOff(t *testing.T) {
	const local = `{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"2026-03-01"}`
	for name, uploaded := range map[string]bool{"after the first hour": true, "before the first hour": false} {
		t.Run(name, func(t *testing.T) {
			s, fake, day := hourlyFixture(t)
			ctx := context.Background()
			s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
			if uploaded {
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
				uploadAll(t, s)
			} else if err := s.scheduleHours(ctx); err != nil {
				t.Fatal(err)
			}
			if code, body := adminPost(t, s, "/api/daily-archive/rules", local); code != http.StatusOK {
				t.Fatalf("save %d %s", code, body)
			}
			s.Now = func() time.Time { return day.Add(27 * time.Hour) }
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			uploadAll(t, s)
			for i := 0; i < 3; i++ {
				if err := s.processArchiveMetadata(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var item string
			var public, kept int
			if err := s.DB.QueryRow(`SELECT item_id,(SELECT count(*) FROM go_daily_archive_files WHERE item_id!=''),
				(SELECT count(*) FROM go_daily_archive_files WHERE item_id='' AND status='local') FROM go_daily_archive_days
				WHERE day='2026-03-01'`).Scan(&item, &public, &kept); err != nil {
				t.Fatal(err)
			}
			// The files are the two hours with recordings and the notes.
			want, status, files := 0, "local", 3
			if uploaded {
				want, status, files = 1, "verified", 2
			}
			if fake.uploadCount() != want || len(fake.writes) != 0 || public != want || kept != files || (item != "") != uploaded {
				t.Errorf("uploads %v, %d description writes, item %q, %d public and %d local files", fake.uploads, len(fake.writes), item, public, kept)
			}
			if got, message := dayStatus(t, s, "2026-03-01"); got != status {
				t.Errorf("the day is %q (%s), want %q", got, message, status)
			}
			if hours, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "testradio-20260301-h0[01].mp3")); len(hours) != 2 {
				t.Errorf("hour files on this server: %v", hours)
			}
		})
	}
}

// Retry uploads and renders failed hours again after the rule has changed to
// daily.
func TestRetryOfAFailedHourAfterTheRuleChanges(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	ctx := context.Background()
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status='failed',error='refused'`); err != nil {
		t.Fatal(err)
	}
	real := s.FFmpeg
	s.FFmpeg = filepath.Join(t.TempDir(), "missing")
	s.Now = func() time.Time { return day.Add(27 * time.Hour) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	s.FFmpeg = real
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET period='day'`); err != nil {
		t.Fatal(err)
	}
	if status, err := s.retryDay(ctx, 1, "2026-03-01", s.clock()); err != nil || status != "hourly" {
		t.Fatalf("retry: %q %v", status, err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fake.uploadCount() != 3 {
		t.Errorf("the day is %q (%s), uploads %v", status, message, fake.uploads)
	}
}

// Segments are not aligned to the clock: with segments longer than the
// hour grace, the one that crosses the end of an hour is still being
// recorded when the grace has passed. The hour must include it.
func TestHourIncludesSegmentFinishedAfterTheHourGrace(t *testing.T) {
	s, _, day := hourlyFixture(t)
	ctx := context.Background()
	// segment_minutes=20: a segment from 00:57 to 01:17, indexed at 01:17.
	path := filepath.Join(s.Recordings, "test", "run-1", "long.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=mono", "-t", "1200",
		"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	for _, query := range []string{`DELETE FROM segments WHERE filename LIKE 'hour-%'`, `UPDATE stations SET segment_minutes=20`} {
		if _, err := s.DB.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	from := day.Add(57 * time.Minute)
	if _, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(1,'long.mp3',?,?,?,1200,1,'mp3','completed','x')`, path, from.Format(time.RFC3339Nano),
		from.Add(20*time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	var h00, h01 float64
	if err := s.DB.QueryRow(`SELECT (SELECT recorded_seconds FROM go_daily_archive_parts WHERE day='2026-03-01' AND part='h00'),
		(SELECT recorded_seconds FROM go_daily_archive_parts WHERE day='2026-03-01' AND part='h01')`).Scan(&h00, &h01); err != nil {
		t.Fatal(err)
	}
	if h01 < 1000 {
		t.Fatalf("hour 01 holds %.0f s of the segment, want 1020 s", h01)
	}
	// 10 s of the fixture and 00:57-01:00.
	if h00 < 180 {
		t.Errorf("hour 00 was recorded from 00:57 to 01:00, but its uploaded file holds only %.0f s", h00)
	}
}

// Hourly days that wait for an administrator because one hour failed must
// not keep the due hours of other stations from being rendered.
func TestHourlyRenderingGoesOnBehindFiftyDaysWithAFailedHour(t *testing.T) {
	f := destServer(t)
	s := f.s
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(2,'Two','two','https://two.example/',5,'x')`)
	for station := 1; station <= 2; station++ {
		exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,period)
			VALUES(?,1,1,?,'original','2026-01-01','x','x','hour')`, station, fmt.Sprintf("prefix%d", station))
	}
	first := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 50; i++ {
		day := first.AddDate(0, 0, i).Format(dayLayout)
		exec(`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,?,'hourly','x','x','x')`, day)
		for hour := 0; hour < 24; hour++ {
			status := "verified"
			if hour == 7 {
				status = "failed"
			}
			exec(`INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,created_at,updated_at)
				VALUES(1,?,?,'x','x',?,'x','x')`, day, fmt.Sprintf("h%02d", hour), status)
		}
	}
	exec(`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(2,'2026-03-01','hourly','x','x','x')`)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 24; i++ {
		if found, err := s.renderNextHour(context.Background()); err != nil || !found {
			t.Fatalf("hour %d of 24 due hours of station 2 is not rendered (found work: %t, %v)", i, found, err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_parts WHERE station_id=2 AND status='empty'`); n != 24 {
		t.Fatalf("%d of 24 hours of station 2 are done", n)
	}
	// The failed hours still wait for Retry or Skip.
	if found, err := s.renderNextHour(context.Background()); err != nil || found {
		t.Fatalf("a failed hour was rendered again: %t %v", found, err)
	}
}

// A refresh request that cannot be served (the station's rule no longer
// uploads) does not stop the automatic updates of the other stations.
func TestUnservableRefreshDoesNotStopAutomaticUpdates(t *testing.T) {
	s, _, day := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	for _, query := range []string{
		`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(2,'Other','other','https://radio.example/other','2026-01-01')`,
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
			VALUES(2,1,0,'other','original','2026-03-01','','x')`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(2,'2026-03-01','verified','other-20260301','x','x')`,
	} {
		if _, err := s.DB.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	desired := func() string {
		var sum string
		_ = s.DB.QueryRow(`SELECT desired_sha256 FROM go_daily_archive_metadata WHERE station_id=1 AND day='2026-03-01'`).Scan(&sum)
		return sum
	}
	at := day.Add(27 * time.Hour)
	s.Now = func() time.Time { return at }
	// follows reports whether a corrected title reaches station 1's
	// description within 20 minutes of 30-second passes.
	follows := func(title string) bool {
		if _, err := s.DB.Exec(`UPDATE metadata_logs SET raw_text=? WHERE raw_text LIKE 'Artist - Second%'`, "Artist - Second "+title); err != nil {
			t.Fatal(err)
		}
		before := desired()
		for i := 0; i < 40; i++ {
			at = at.Add(30 * time.Second)
			if err := s.maybeScanDailyUpdates(ctx); err != nil {
				t.Fatal(err)
			}
		}
		return desired() != before
	}
	if !follows("(one)") {
		t.Fatal("the description does not follow titles before the refresh")
	}
	code, body := adminPost(t, s, "/api/daily-archive/days/2/2026-03-01/refresh", `{}`)
	t.Logf("refresh of station 2's day: %d %s", code, body)
	// A scan that was already due when the request came in still runs.
	_ = follows("(two)")
	if !follows("(three)") {
		t.Error("after one refresh of station 2's day, station 1's description is no longer kept up to date")
	}
}

// A day renamed after its station stopped uploading gets its new title on
// Archive.org, because the administrator asked for that. Nothing else is
// added to the public item, and the request is done.
func TestRenameAfterUploadingWasTurnedOffChangesOnlyTheDescription(t *testing.T) {
	s, fake, day := uploadingFixture(t, "update_metadata=1,late_transcripts=1")
	ctx := context.Background()
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET upload=0`); err != nil {
		t.Fatal(err)
	}
	llmDayFixture(t, s, day)
	files, uploads := count(t, s, `SELECT count(*) FROM go_daily_archive_files`), fake.uploadCount()
	if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/rename", `{"title":"Corrected title"}`); code != http.StatusOK ||
		!strings.Contains(body, `"archive_org_update":true`) {
		t.Fatalf("rename: %d %s", code, body)
	}
	now := day.Add(27 * time.Hour)
	s.Now = func() time.Time { return now }
	for i := 0; i < 4; i++ {
		now = now.Add(11 * time.Minute)
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.processArchiveMetadata(ctx); err != nil {
			t.Fatal(err)
		}
		uploadAll(t, s)
	}
	if title := fake.items["testradio-20260301"].Metadata.Title; title != "Corrected title" || len(fake.writes) != 1 {
		t.Errorf("the item's title is %q after %d writes", title, len(fake.writes))
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_metadata WHERE refresh_requested_at!=''`); n != 0 {
		t.Errorf("%d requests are still open", n)
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_files`); n != files || fake.uploadCount() != uploads {
		t.Errorf("%d new files, %d uploads for a station that no longer uploads", n-files, fake.uploadCount()-uploads)
	}
}

// The transcript added to a published day is built from that day's jobs, no
// matter how many newer transcripts the station has. Automatic transcription
// of everything makes about 144 jobs a day, and a day is rebuilt for 14 days.
func TestPublishedDayTranscriptKeepsLinesBehindManyNewerJobs(t *testing.T) {
	s, _, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	add := func(id string, start, end time.Time, text string) {
		t.Helper()
		if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at,origin)
			VALUES(?,1,?,?,'en','local','completed',1,1,?,?,'auto')`, id, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano),
			end.Add(time.Minute).Format(time.RFC3339Nano), end.Add(time.Minute).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES(?,0,?,?,?)`,
			id, epochSeconds(start.Add(time.Second)), epochSeconds(start.Add(2*time.Second)), text); err != nil {
			t.Fatal(err)
		}
	}
	published := func() (int, string) {
		t.Helper()
		var revision int
		var path string
		if err := s.DB.QueryRow(`SELECT revision,path FROM go_daily_archive_files WHERE kind='transcript' ORDER BY revision DESC LIMIT 1`).
			Scan(&revision, &path); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return revision, string(body)
	}
	add("tr-day-a", day, day.Add(5*time.Second), "first sentence")
	add("tr-day-b", day.Add(10*time.Second), day.Add(20*time.Second), "second sentence")
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if revision, body := published(); revision != 1 || !strings.Contains(body, "first sentence") || !strings.Contains(body, "second sentence") {
		t.Fatalf("revision %d: %s", revision, body)
	}
	uploadAll(t, s)
	// The next days are transcribed too: 199 newer jobs, about 33 hours.
	for i := 0; i < 199; i++ {
		start := day.AddDate(0, 0, 1).Add(time.Duration(i) * 10 * time.Minute)
		add(fmt.Sprintf("tr-next-%d", i), start, start.Add(10*time.Minute), "a later day")
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	revision, body := published()
	if revision != 1 || !strings.Contains(body, "first sentence") || !strings.Contains(body, "second sentence") {
		t.Fatalf("newer jobs of other days changed the published transcript: revision %d\n%s", revision, body)
	}
}

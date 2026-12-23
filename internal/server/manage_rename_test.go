package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// An identifier rename has to wait for a running transcript of the station.
// The station keeps recording during that wait; it is stopped only for the
// moment in which the folders are renamed.
func TestStationRenameKeepsRecordingWhileWaitingForATranscript(t *testing.T) {
	s := manageServer(t)
	now := manageNow
	s.Now = func() time.Time { return now }
	rec := &fakeRecorder{state: "recording"}
	s.Recorders = rec
	// The longest range one transcript job may have (transcriptMaxRange).
	if _, err := s.DB.Exec(`INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(1,1,0,'');
		INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES('tr-1',1,'2026-12-10T06:00:00Z','2026-12-10T10:00:00Z','en','local','running',24,'x','x')`); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	ctx := context.Background()
	const transcript = 90 // minutes the transcript still needs
	silent := 0
	for minute := 0; minute < transcript+10; minute++ {
		if minute == transcript {
			if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='completed'`); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
		if rec.state != "recording" {
			silent++
		}
		now = now.Add(time.Minute)
	}
	if status, phase, message := opState(t, s, op); status != "completed" {
		t.Fatalf("rename: %s/%s %q", status, phase, message)
	}
	if rec.state != "recording" || rec.stops != 1 {
		t.Fatalf("recorder %s after %d stops", rec.state, rec.stops)
	}
	if silent > 1 {
		t.Fatalf("nothing was recorded for %d minutes while the rename waited for the transcript", silent)
	}
}

// Queued deletions of private copies need no local file. They must not
// block an identifier rename (the worker skips them while the station is in
// maintenance, so waiting for them never ends).
func TestStationRenameIsNotBlockedByQueuedCopyDeletions(t *testing.T) {
	f := destServer(t)
	s := f.s
	ctx := context.Background()
	rec := &fakeRecorder{state: "recording"}
	s.Recorders = rec
	if _, err := s.DB.Exec(`INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(1,1,0,'')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"du-a", "du-b", "du-c"} {
		if _, err := s.DB.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,status,sha256,size_bytes,created_at,updated_at)
			VALUES(?,'s3','export','go-clip1',1,'clips/radio/2026-03-01/'||?||'.mp3','x','verified','x',1,?,'x')`, id, id, id); err != nil {
			t.Fatal(err)
		}
		code, out := epgCall(t, s, "admin", http.MethodPost, "/api/destination-uploads/"+id+"/delete-remote",
			`{"password":"`+adminPassword+`","last_copy_confirmed":true}`)
		if code != http.StatusAccepted && code != http.StatusOK {
			t.Fatalf("delete copy %s: %d %v", id, code, out)
		}
	}
	// One copy is deleted per pass, so two are still queued.
	if err := s.destinationPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM go_destination_uploads WHERE status='deleting'`); n != 2 {
		t.Fatalf("%d deletions are queued", n)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	minute, silent := 0, 0
	for ; minute < 7*60; minute++ {
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.destinationPass(ctx); err != nil {
			t.Fatal(err)
		}
		if rec.state != "recording" {
			silent++
		} else if status, _, _ := opState(t, s, op); status == "completed" || status == "failed" {
			break
		}
		*f.now = f.now.Add(time.Minute)
	}
	status, phase, message := opState(t, s, op)
	if status != "completed" || silent > 1 {
		t.Fatalf("rename %s/%s %q after %d minutes, %d of them without recording", status, phase, message, minute, silent)
	}
	// The deletions go on, before or after the rename.
	for i := 0; i < 3; i++ {
		if err := s.destinationPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM go_destination_uploads WHERE status='deleted'`); n != 3 {
		t.Fatalf("%d of 3 copies deleted", n)
	}
}

// An hour that is being rendered for an hourly daily archive uses the
// station's folders, so an identifier rename waits for it and the hour is
// not lost.
func TestStationRenameWaitsForAnHourBeingRendered(t *testing.T) {
	s, day := dailyFixture(t)
	withAdmin(t, s)
	ctx := context.Background()
	s.Archive = newUpdatingArchive()
	dir := t.TempDir()
	started, resume := filepath.Join(dir, "started"), filepath.Join(dir, "resume")
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	// FFmpeg that waits before it opens its input.
	script := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+started+"'\nwhile [ ! -e '"+resume+"' ]; do sleep 0.05; done\nexec '"+ffmpeg+"' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.FFmpeg = script
	now := day.Add(76 * time.Minute)
	s.Now = func() time.Time { return now }
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,period)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x','hour')`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.dailyPass(ctx) }()
	finish := func() {
		os.WriteFile(resume, nil, 0600)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for i := 0; !exists(started); i++ {
		if i > 1200 {
			finish()
			t.Fatal("the hour was not rendered")
		}
		time.Sleep(50 * time.Millisecond)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"renamed"}`)
	if code != http.StatusAccepted {
		finish()
		t.Fatalf("rename: %d %v", code, out)
	}
	if err := s.managementPass(ctx); err != nil {
		t.Error(err)
	}
	finish()
	drainOps(t, s)
	if status, phase, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("rename: %s/%s %q", status, phase, message)
	}
	for i := 0; i < 3; i++ {
		now = now.Add(5 * time.Minute)
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var status, message string
	if err := s.DB.QueryRow(`SELECT status,error FROM go_daily_archive_parts WHERE station_id=1 AND day='2026-03-01' AND part='h00'`).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if status != "rendered" {
		t.Fatalf("hour 00 is %s (%q) after the rename and is never rendered again", status, message)
	}
	var path string
	if err := s.DB.QueryRow(`SELECT path FROM go_daily_archive_files WHERE part='h00' AND kind='audio'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(filepath.Dir(path)) != "renamed" || !exists(path) {
		t.Fatalf("the hour's file is not in the renamed folder: %s", path)
	}
}

// An hour left 'rendering' by a crash counts as running work of the
// station, so the daily archive puts it back when it starts; otherwise no
// identifier rename of that station could ever run.
func TestInterruptedHourDoesNotBlockTheStation(t *testing.T) {
	s := manageServer(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-09','hourly','x','x');
		INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,created_at,updated_at)
		VALUES(1,'2026-12-09','h03','2026-12-09T03:00:00Z','2026-12-09T04:00:00Z','rendering','x','x')`); err != nil {
		t.Fatal(err)
	}
	if busy, err := s.stationBusy(context.Background(), 1); err != nil || !busy {
		t.Fatalf("an hour being rendered does not keep the station busy: %v %v", busy, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.RunDailyArchive(ctx, time.Hour) }()
	for i := 0; i < 200 && count(t, s, `SELECT count(*) FROM go_daily_archive_parts WHERE status='rendering'`) > 0; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if busy, err := s.stationBusy(context.Background(), 1); err != nil || busy {
		t.Fatalf("the interrupted hour still keeps the station busy: %v %v", busy, err)
	}
}

// Identifiers can be renamed when the data directory has non-ASCII
// characters in its path.
func TestStationRenameUnderANonASCIIDirectory(t *testing.T) {
	s := manageServer(t)
	root := filepath.Join(filepath.Dir(s.Recordings), "rádió")
	s.Recordings, s.Exports = filepath.Join(root, "recordings"), filepath.Join(root, "exports")
	id, _ := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	drainOps(t, s)
	if status, _, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("job: %s %q", status, message)
	}
	var stored string
	if err := s.DB.QueryRow(`SELECT filepath FROM segments WHERE id=?`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(s.Recordings, "radio-one", "run-1", "segment-a.mp3"); stored != want || !exists(want) {
		t.Errorf("the recording is stored as %s, want %s", stored, want)
	}
}

// folderRecorder notices when its station's folder disappears while it
// records into it.
type folderRecorder struct {
	fakeRecorder
	folder string
	broken bool
}

func (r *folderRecorder) Snapshot(id int64) (string, string, string) {
	if r.state == "recording" && !exists(r.folder) {
		r.broken = true
	}
	return r.fakeRecorder.Snapshot(id)
}

func (r *folderRecorder) Stop(ctx context.Context, id int64) error {
	_, _, _ = r.Snapshot(id)
	return r.fakeRecorder.Stop(ctx, id)
}

// A failed identifier rename lifts the maintenance and the recorder starts
// again. Its Retry must stop the recorder again before it renames the folder
// the recorder writes to.
func TestRetriedStationRenameStopsTheRecorderFirst(t *testing.T) {
	s := manageServer(t)
	ctx := context.Background()
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
	rec := &folderRecorder{fakeRecorder: fakeRecorder{state: "recording"}, folder: filepath.Join(s.Recordings, "radio")}
	s.Recorders = rec
	if err := s.setRecordingIntent(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	// The first run fails: a folder with the new name appeared meanwhile.
	blocking := filepath.Join(s.Recordings, "radio-one")
	if err := os.Mkdir(blocking, 0700); err != nil {
		t.Fatal(err)
	}
	drainOps(t, s)
	if status, phase, message := opState(t, s, op); status != "failed" || phase != "wait" {
		t.Fatalf("first run: %s/%s %q", status, phase, message)
	}
	if err := s.managementPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRecorderIntents(ctx); err != nil {
		t.Fatal(err)
	}
	if rec.state != "recording" {
		t.Fatalf("the recorder did not start again after the failure: %s", rec.state)
	}
	if err := os.Remove(blocking); err != nil {
		t.Fatal(err)
	}
	stops := rec.stops
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
		t.Fatalf("retry: %d %v", code, out)
	}
	drainOps(t, s)
	if status, _, message := opState(t, s, op); status != "completed" || count(t, s, `SELECT count(*) FROM stations WHERE slug='radio-one'`) != 1 {
		t.Fatalf("retry: %s %q", status, message)
	}
	if rec.broken || rec.stops != stops+1 {
		t.Errorf("the folder was renamed under the running recorder (stopped %d times by the retry)", rec.stops-stops)
	}
}

// A retried job waits its full time again instead of failing at once because
// it was created more than 6 hours ago.
func TestRetriedStationRenameWaitsAgain(t *testing.T) {
	s := manageServer(t)
	now := manageNow
	s.Now = func() time.Time { return now }
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
		VALUES('tr-1',1,'2026-12-10T06:00:00Z','2026-12-10T10:00:00Z','en','local','running',24,'x','x')`); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-one"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	wait := func(d time.Duration, want string) {
		t.Helper()
		for _, step := range []time.Duration{0, d} {
			now = now.Add(step)
			if err := s.managementPass(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if status, _, message := opState(t, s, op); status != want {
			t.Fatalf("job after %s: %s %q, want %s", d, status, message, want)
		}
	}
	wait(7*time.Hour, "failed")
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
		t.Fatalf("retry: %d %v", code, out)
	}
	wait(5*time.Hour, "pending")
	wait(2*time.Hour, "failed")
}

// playingRecorder runs onSnapshot and onStop when the management job looks at
// or stops the recorder.
type playingRecorder struct {
	fakeRecorder
	onSnapshot, onStop func()
}

func (r *playingRecorder) Snapshot(id int64) (string, string, string) {
	if r.onSnapshot != nil {
		r.onSnapshot()
	}
	return r.fakeRecorder.Snapshot(id)
}

func (r *playingRecorder) Stop(ctx context.Context, id int64) error {
	if r.onStop != nil {
		r.onStop()
	}
	return r.fakeRecorder.Stop(ctx, id)
}

// renameWhilePlaying is a recording station with one segment that is stored
// only at the offload destination, and a rename that no worker has run yet.
func renameWhilePlaying(t *testing.T) (s *Server, rec *playingRecorder, segment int64, op string) {
	t.Helper()
	s = offloadServer(t, "s3").s
	segment, _ = addOffloadSegment(t, s, time.Date(2026, 3, 2, 1, 0, 0, 0, time.UTC), []byte("remote audio"), false)
	s.Offload.DeleteLocal = true
	passOffload(t, s)
	if _, local, _, _ := offloadRowState(t, s.DB, segment); local != "removed" {
		t.Fatalf("the segment is %s", local)
	}
	rec = &playingRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	s.Recorders = rec
	if err := s.setRecordingIntent(context.Background(), 1, true); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-new"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	return s, rec, segment, out["op_id"].(string)
}

// A player asks for an offloaded segment while the recorder stops for a rename.
// The job must not wait for that download with the recorder already stopped.
func TestPlaybackWhileTheRecorderStopsDoesNotDelayTheRename(t *testing.T) {
	s, rec, segment, op := renameWhilePlaying(t)
	store := &heldGetStore{Store: s.Offload.Store, resume: make(chan struct{})}
	s.Offload.Store = store
	played := make(chan int, 1)
	rec.onStop = func() {
		go func() {
			code, _ := rawGet(t, s, "/api/timeshift/segment/"+stationIDText(segment), "")
			played <- code
		}()
		select {
		case code := <-played: // refused at once
			played <- code
		case <-time.After(5 * time.Second):
		}
	}
	if err := s.managementPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, phase, message := opState(t, s, op); status != "completed" {
		t.Errorf("rename: %s/%s %q with the recorder %s", status, phase, message, rec.state)
	}
	close(store.resume)
	if code := <-played; code == http.StatusOK || exists(filepath.Join(s.Recordings, "radio")) {
		t.Errorf("playback %d, old folder there: %v", code, exists(filepath.Join(s.Recordings, "radio")))
	}
	// Afterwards the segment plays from the new folder.
	rec.onStop = nil
	if code, _ := rawGet(t, s, "/api/timeshift/segment/"+stationIDText(segment), ""); code != http.StatusOK {
		t.Errorf("playback after the rename: %d", code)
	}
}

// A download that began just before the job stops the recorder is waited for
// while the station still records.
func TestRecorderGoesOnWhileARenameWaitsForPlayback(t *testing.T) {
	s, rec, segment, op := renameWhilePlaying(t)
	m := s.offloadMem()
	playing := make(chan struct{})
	rec.onSnapshot = func() {
		if _, phase, _ := opState(t, s, op); phase == "stopping" {
			m.hydrateMu.Lock()
			m.hydrating[segment] = playing
			m.hydrateMu.Unlock()
		}
	}
	for range 2 {
		if _, err := s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`); err != nil {
			t.Fatal(err)
		}
		if err := s.managementPass(context.Background()); err != nil {
			t.Fatal(err)
		}
		if status, phase, _ := opState(t, s, op); status != "pending" || phase != "maintenance" || rec.state != "recording" {
			t.Fatalf("while a segment is played: job %s/%s, recorder %s", status, phase, rec.state)
		}
	}
	rec.onSnapshot = nil
	m.hydrateMu.Lock()
	delete(m.hydrating, segment)
	m.hydrateMu.Unlock()
	drainOps(t, s)
	if status, phase, message := opState(t, s, op); status != "completed" || rec.stops != 1 {
		t.Errorf("rename: %s/%s %q after %d stops", status, phase, message, rec.stops)
	}
}

// The recordings folder has moved, but that could not be saved, and somebody
// plays an offloaded segment before the next attempt. That must not bring the
// old folder back: the job could not go on then, and the station would record
// under the old identifier.
func TestPlaybackBetweenTheAttemptsOfARenameKeepsTheOldFolderAway(t *testing.T) {
	ctx := context.Background()
	s, rec, segment, op := renameWhilePlaying(t)
	local, _ := addOffloadSegment(t, s, time.Date(2026, 3, 2, 2, 0, 0, 0, time.UTC), []byte("local audio"), false)
	if _, err := s.DB.Exec(`CREATE TRIGGER refuse_phase BEFORE UPDATE ON go_manage_ops WHEN NEW.phase='recordings-dir' AND OLD.phase!=NEW.phase
		BEGIN SELECT RAISE(ABORT,'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.managementPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, phase, _ := opState(t, s, op); status != "failed" || phase != "renaming" || !exists(filepath.Join(s.Recordings, "radio-new")) {
		t.Fatalf("half renamed: job %s/%s", status, phase)
	}
	if code, _ := rawGet(t, s, "/api/timeshift/segment/"+stationIDText(segment), ""); code == http.StatusOK || exists(filepath.Join(s.Recordings, "radio")) {
		t.Errorf("playback while half renamed: %d, old folder there: %v", code, exists(filepath.Join(s.Recordings, "radio")))
	}
	retry := func() {
		t.Helper()
		if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
			t.Fatalf("retry: %d %v", code, out)
		}
		drainOps(t, s)
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DB.Exec(`DROP TRIGGER refuse_phase`); err != nil {
		t.Fatal(err)
	}
	// Even if the old folder is there again, the station does not record into it.
	old := filepath.Join(s.Recordings, "radio")
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	retry()
	if status, phase, _ := opState(t, s, op); status != "failed" || phase != "renaming" || rec.state != "stopped" {
		t.Errorf("with both folders: job %s/%s, recorder %s", status, phase, rec.state)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	retry()
	if status, phase, message := opState(t, s, op); status != "completed" || rec.state != "recording" {
		t.Fatalf("retry: %s/%s %q, recorder %s", status, phase, message, rec.state)
	}
	for _, id := range []int64{local, segment} {
		if code, _ := rawGet(t, s, "/api/timeshift/segment/"+stationIDText(id), ""); code != http.StatusOK {
			t.Errorf("segment %d plays with %d after the rename", id, code)
		}
	}
}

// Cancel looks at the job first. When the worker deletes the first recordings
// meanwhile, the job is not cancelled any more.
func TestCancelDoesNotStopAJobThatWentOn(t *testing.T) {
	ctx := context.Background()
	s := manageServer(t)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	id := out["op_id"].(string)
	before, err := loadOp(ctx, s.DB, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.enterMaintenance(ctx, 1, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE go_manage_ops SET phase='archive-history' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.cancelOp(ctx, before, "user", "admin", "test"); err != errNotCancellable {
		t.Errorf("cancel with the job as it was before: %v", err)
	}
	if status, phase, _ := opState(t, s, id); status != "pending" || count(t, s, `SELECT count(*) FROM go_station_maintenance`) != 1 {
		t.Errorf("the job is %s/%s", status, phase)
	}
}

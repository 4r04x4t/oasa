package server

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A station deletion that is cancelled, or that fails while nothing was
// deleted yet, leaves the station recording, with or without a stored
// recording intent (a recorder started by autostart has none).
func TestStationRecordsOnAfterADeletionThatChangedNothing(t *testing.T) {
	ctx := context.Background()
	for _, intent := range []bool{true, false} {
		// start queues the deletion of a recording station and returns the
		// job while it waits for a running transcript.
		start := func(t *testing.T) (*Server, *fakeRecorder, string) {
			s := manageServer(t)
			rec := &fakeRecorder{state: "recording"}
			s.Recorders = rec
			if intent {
				if err := s.setRecordingIntent(ctx, 1, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
				VALUES('t1',1,'2026-12-01T00:00:00Z','2026-12-01T01:00:00Z','hu','local','running',1,'x','x')`); err != nil {
				t.Fatal(err)
			}
			code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete", `{"password":"`+adminPassword+`","confirm_slug":"radio"}`)
			if code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			op := out["op_id"].(string)
			if err := s.managementPass(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.reconcileRecorderIntents(ctx); err != nil {
				t.Fatal(err)
			}
			if status, phase, _ := opState(t, s, op); status != "pending" || phase != "maintenance" || rec.state != "recording" {
				t.Fatalf("the job does not wait while the station records: %s/%s, recorder %s", status, phase, rec.state)
			}
			return s, rec, op
		}
		records := func(t *testing.T, s *Server, rec *fakeRecorder) {
			t.Helper()
			if err := s.managementPass(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.reconcileRecorderIntents(ctx); err != nil {
				t.Fatal(err)
			}
			if rec.state != "recording" {
				t.Errorf("nothing was deleted, but the station stays %s", rec.state)
			}
		}
		name := map[bool]string{true: "", false: " without intent"}[intent]
		t.Run("cancelled"+name, func(t *testing.T) {
			s, rec, op := start(t)
			if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/cancel", `{}`); code != http.StatusOK {
				t.Fatalf("cancel: %d %v", code, out)
			}
			records(t, s, rec)
		})
		t.Run("failed"+name, func(t *testing.T) {
			s, rec, op := start(t)
			// The transcript is done, but an Archive.org upload was queued.
			segment, _ := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow)
			if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='completed'`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
				VALUES('s1',?,'item','f','t','d','pending','x','x')`, segment); err != nil {
				t.Fatal(err)
			}
			drainOps(t, s)
			if status, _, message := opState(t, s, op); status != "failed" || rec.stops != 1 {
				t.Fatalf("job: %s %q after %d stops", status, message, rec.stops)
			}
			records(t, s, rec)

			// The retry stops the recorder again and deletes the station.
			if _, err := s.DB.Exec(`UPDATE go_archive_segment_jobs SET status='verified'`); err != nil {
				t.Fatal(err)
			}
			if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
				t.Fatalf("retry: %d %v", code, out)
			}
			drainOps(t, s)
			if status, _, message := opState(t, s, op); status != "completed" || rec.state != "stopped" || rec.stops != 2 {
				t.Fatalf("retry: %s %q, recorder %s after %d stops", status, message, rec.state, rec.stops)
			}
			if n := count(t, s, `SELECT count(*) FROM stations WHERE id=1`); n != 0 {
				t.Error("the station was not deleted")
			}
		})
	}
}

// stationRecorders records several stations, each with its own state.
type stationRecorders struct {
	fakeRecorder
	stopped map[int64]bool
}

func (r *stationRecorders) Start(id int64) error { r.stopped[id] = false; return nil }
func (r *stationRecorders) Stop(_ context.Context, id int64) error {
	r.stops++
	r.stopped[id] = true
	return nil
}
func (r *stationRecorders) Snapshot(id int64) (string, string, string) {
	if r.stopped[id] {
		return "stopped", "", ""
	}
	return "recording", "", ""
}

// A station whose extra stream is busy records on while the deletion waits
// for the extra stream's work.
func TestStationRecordsWhileTheDeletionWaitsForAnExtraStream(t *testing.T) {
	ctx := context.Background()
	for _, end := range []string{"cancelled", "deleted"} {
		t.Run(end, func(t *testing.T) {
			s := manageServer(t)
			now := manageNow
			s.Now = func() time.Time { return now }
			rec := &stationRecorders{stopped: map[int64]bool{}}
			s.Recorders = rec
			extraStreamFixture(t, s)
			for _, id := range []int64{1, 2} {
				if err := s.setRecordingIntent(ctx, id, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.DB.Exec(`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
				VALUES('t1',2,'2026-12-01T00:00:00Z','2026-12-01T01:00:00Z','hu','local','running',1,'x','x')`); err != nil {
				t.Fatal(err)
			}
			code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete",
				`{"password":"`+adminPassword+`","confirm_slug":"radio","include_streams":true}`)
			if code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			op := out["op_id"].(string)
			for minute := 0; minute < 60; minute++ {
				if err := s.managementPass(ctx); err != nil {
					t.Fatal(err)
				}
				if err := s.reconcileRecorderIntents(ctx); err != nil {
					t.Fatal(err)
				}
				if rec.stops > 0 {
					t.Fatalf("minute %d: stopped while the extra stream is busy: %v", minute, rec.stopped)
				}
				now = now.Add(time.Minute)
			}
			if status, phase, message := opState(t, s, op); status != "pending" || phase != "maintenance" {
				t.Fatalf("the job does not wait: %s/%s %q", status, phase, message)
			}
			if end == "cancelled" {
				if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/cancel", `{}`); code != http.StatusOK {
					t.Fatalf("cancel: %d %v", code, out)
				}
			}
			if _, err := s.DB.Exec(`UPDATE go_transcript_jobs SET status='completed'`); err != nil {
				t.Fatal(err)
			}
			drainOps(t, s)
			want := map[string][3]int{"cancelled": {1, 1, 0}, "deleted": {0, 2, 0}}[end]
			got := [3]int{count(t, s, `SELECT count(*) FROM stations WHERE id=1`), rec.stops, count(t, s, `SELECT count(*) FROM stations WHERE id=2`)}
			if got != want {
				status, _, message := opState(t, s, op)
				t.Errorf("%s: main station, stops, extra stream %v, want %v; job %s %q", end, got, want, status, message)
			}
		})
	}
}

// extraStreamFixture gives station 1 one recording and its extra stream
// (station 2) two recordings and a track title.
func extraStreamFixture(t *testing.T, s *Server) {
	t.Helper()
	base := manageNow.Add(-2 * time.Hour)
	addManagedSegment(t, s, 1, "radio", "run-1", "a.mp3", base)
	addManagedSegment(t, s, 2, "other", "run-1", "a.mp3", base)
	addManagedSegment(t, s, 2, "other", "run-1", "b.mp3", base.Add(5*time.Minute))
	if _, err := s.DB.Exec(`INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(2,1,'AAC');
		INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(2,'t','x',1,'x')`); err != nil {
		t.Fatal(err)
	}
}

// Extra streams are deleted together with their station, so the preview and
// the audit log of the deletion must say how much goes with them.
func TestStationDeletePreviewCountsTheExtraStreams(t *testing.T) {
	s := manageServer(t)
	extraStreamFixture(t, s)
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/preview", `{"kind":"station-delete","station_id":1}`)
	if code != http.StatusOK || out["segments"] != float64(1) {
		t.Fatalf("preview: %d %v", code, out)
	}
	streams := out["extra_streams"].([]any)
	if len(streams) != 1 {
		t.Fatalf("extra streams: %v", streams)
	}
	stream := streams[0].(map[string]any)
	for key, want := range map[string]any{"id": float64(2), "name": "Other", "segments": float64(2), "segment_bytes": float64(2000),
		"clips": float64(0), "daily_days": float64(0), "metadata_rows": float64(1), "remote_copies": float64(0)} {
		if stream[key] != want {
			t.Errorf("extra stream: %s is %v, want %v", key, stream[key], want)
		}
	}
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/delete",
		`{"password":"`+adminPassword+`","confirm_slug":"radio","include_streams":true}`); code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	if n := count(t, s, `SELECT count(*) FROM go_audit_log WHERE action='station.delete' AND object_id='2' AND outcome='requested'
		AND json_extract(details,'$.segments')=2 AND json_extract(details,'$.segment_bytes')=2000`); n != 1 {
		t.Error("the audit log does not say what the deletion of the extra stream removes")
	}
}

// The confirmation tells the recordings of each extra stream, and that copies
// are kept when only an extra stream has any.
func TestStationDeleteDialogCountsTheExtraStreams(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const script = `
const source = require("node:fs").readFileSync("web/app.js", "utf8");
const body = source.match(/async function deleteStation\(station\) \{[\s\S]*?\n\}\n/)[0];
let shown;
const preview = { name: "Radio", slug: "radio", segments: 1, segment_bytes: 1000, clips: 0, daily_days: 0, metadata_rows: 0,
  published_segments: 0, remote_copies: 0, offloaded_segments: 0, extra_streams: [
    { id: 2, name: "Beta", segments: 2, segment_bytes: 2000, clips: 3, daily_days: 4, metadata_rows: 5, published_segments: 0, remote_copies: 6, offloaded_segments: 0 }] };
const t = (text, values) => text.replace(/\{(\w+)\}/g, (all, key) => values && key in values ? values[key] : all);
const run = new Function("request", "t", "formatBytes", "confirmDestructive", body + "return deleteStation;")(
  async () => preview, t, (n) => n + " bytes", async (options) => { shown = options.message; return null; });
run({ id: 1 }).then(() => console.log(shown));
`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Beta with 2 recordings (2000 bytes), 3 clips, 4 daily archive days and 5 track history rows",
		"Copies on Archive.org and in private storage are kept."} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the dialog does not say %q:\n%s", want, out)
		}
	}
}

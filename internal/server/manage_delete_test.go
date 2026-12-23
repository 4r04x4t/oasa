package server

import (
	"context"
	"net/http"
	"testing"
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

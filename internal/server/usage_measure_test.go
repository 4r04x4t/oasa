package server

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/usage"
)

// Segments that a re-index adds are only at the destination: they take no
// local space and must not trip the storage cap and stop the recorders.
func TestReindexedSegmentsDoNotCountAsLocalStorage(t *testing.T) {
	ctx := context.Background()
	f := offloadServer(t, "s3")
	s := f.s
	s.Storage = filepath.Dir(s.Recordings)
	restored := t.TempDir()
	if err := SnapshotDatabase(ctx, s.DB, filepath.Join(restored, "data.db")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		addOffloadSegment(t, s, f.now.Add(time.Duration(-120+5*i)*time.Minute), bytes.Repeat([]byte{byte('a' + i)}, 100000), false)
	}
	passOffload(t, s)
	if err := RestoreFixup(ctx, restored, restored, "s3", "backups/oasa-20260302T100000Z.sqlite.gz.enc"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	n := New(db, filepath.Join(restored, "recordings"), filepath.Join(restored, "exports"), false)
	n.Storage, n.Destinations, n.Offload = restored, s.Destinations, s.Offload
	at := *f.now
	n.Now = func() time.Time { return at }
	recorders := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	n.Recorders = recorders
	n.Usage = usageMeterAt(db, usage.Config{StorageCap: 1 << 40, StorageAction: usage.ActionStop, ResetDay: 1}, &at)
	if err := n.PrepareUsage(ctx); err != nil {
		t.Fatal(err)
	}
	// Less than the 1 MB that is re-indexed, far more than is written here.
	limit := n.Usage.Local().Total + 700000
	n.Usage.SetConfig(usage.Config{StorageCap: limit, StorageAction: usage.ActionStop, ResetDay: 1})
	if err := n.OffloadPass(ctx); err != nil {
		t.Fatal(err)
	}
	var segments int
	if err := db.QueryRow(`SELECT count(*) FROM go_segment_offloads WHERE local_state='removed'`).Scan(&segments); err != nil || segments != 10 {
		t.Fatalf("%d segments re-indexed: %v", segments, err)
	}
	at = at.Add(time.Minute)
	if err := n.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if used := n.Usage.Local().Categories["recordings"]; used != 0 {
		t.Errorf("%d bytes of recordings are counted, but none is on this disk", used)
	}
	if len(recorders.stopped) != 0 {
		t.Errorf("the storage cap stopped the recorders of %v", recorders.stopped)
	}
}

// The walk of the data directory counts the file being recorded. When that
// file is indexed it must not be counted a second time: the station would
// be stopped below its storage cap.
func TestStorageCapDoesNotCountTheOpenSegmentTwice(t *testing.T) {
	f := newRetentionFixture(t)
	now := f.now
	for i := 0; i < 8; i++ {
		usageSegment(t, f, string(rune('a'+i))+".mp3", time.Date(2026, 12, 10, 8, 5*i, 0, 0, time.UTC))
	}
	recorder := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	f.s.Recorders = recorder
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1, StorageAction: usage.ActionStop}, &now)
	if _, err := f.s.DB.Exec(`INSERT INTO go_station_options(station_id,storage_cap_bytes,updated_at) VALUES(1,10000,'x')`); err != nil {
		t.Fatal(err)
	}
	alerts := &usageNotifier{}
	pass := func() {
		t.Helper()
		if err := f.s.UsagePass(context.Background(), alerts); err != nil {
			t.Fatal(err)
		}
	}
	// The ninth segment is nearly finished when the directory is walked.
	if err := os.WriteFile(filepath.Join(f.dir, "open.mp3"), bytes.Repeat([]byte("a"), 1000), 0600); err != nil {
		t.Fatal(err)
	}
	pass()
	if used := f.s.Usage.Local().Stations[1]; used != 9000 {
		t.Fatalf("first check: %d bytes", used)
	}
	// A minute later it is finished and indexed.
	usageSegment(t, f, "open.mp3", time.Date(2026, 12, 10, 8, 40, 0, 0, time.UTC))
	now = now.Add(time.Minute)
	pass()
	if len(recorder.stopped) != 0 || f.s.Usage.Blocked("storage", 1) {
		t.Errorf("the recorder was stopped (%v) with 9000 of 10000 bytes in use; %d were measured", recorder.stopped, f.s.Usage.Local().Stations[1])
	}
	if alerts.count() != 1 {
		t.Errorf("alerts: %q, want only the one for 80%%", alerts.messages)
	}
	// Really full: the next segment stops it at once.
	usageSegment(t, f, "last.mp3", time.Date(2026, 12, 10, 8, 45, 0, 0, time.UTC))
	now = now.Add(time.Minute)
	pass()
	if len(recorder.stopped) != 1 || !f.s.Usage.Blocked("storage", 1) {
		t.Errorf("a full cap did not stop the recorder: %v", recorder.stopped)
	}
}

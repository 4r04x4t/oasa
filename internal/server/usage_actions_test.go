package server

import (
	"context"
	"io"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/usage"
)

// readbackCounter counts the objects downloaded from an offload destination.
type readbackCounter struct {
	Destination
	gets int
}

func (r *readbackCounter) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	r.gets++
	return r.Destination.Get(ctx, key, w)
}

// PrepareUsage runs before any recorder and the web server start, so it may
// not download remote copies: freeing space is left to the regular check.
func TestPrepareUsageLeavesCapRemovalsToTheRegularCheck(t *testing.T) {
	for _, action := range []string{usage.ActionDeleteOldest, usage.ActionOffload} {
		t.Run(action, func(t *testing.T) {
			f := newRetentionFixture(t)
			ctx := context.Background()
			f.s.RetentionDelete = true
			for i := 0; i < 6; i++ {
				id, path := usageSegment(t, f, string(rune('a'+i))+".mp3", time.Date(2026, 12, 1, i, 0, 0, 0, time.UTC))
				f.verifiedOffload(t, id, path)
			}
			store := &readbackCounter{Destination: f.s.Destinations["s3"]}
			f.s.Offload.Store = store
			now := f.now
			f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 4000, StorageAction: action, ResetDay: 1}, &now)
			if err := f.s.PrepareUsage(ctx); err != nil {
				t.Fatal(err)
			}
			if store.gets != 0 {
				t.Errorf("startup downloaded %d remote copies before any recorder and the web server started", store.gets)
			}
			if f.s.Usage.Blocked("storage", 1) {
				t.Error("recording is refused at startup although the regular check can free the space")
			}
			if err := f.s.UsagePass(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE local_state='removed'`); n != 3 {
				t.Errorf("removed local copies: %d", n)
			}
			if f.s.Usage.Blocked("storage", 1) {
				t.Error("recording is refused although the space was freed")
			}
		})
	}
	// An action that cannot run refuses new recordings from the start.
	t.Run("not configured", func(t *testing.T) {
		f := newRetentionFixture(t)
		usageSegment(t, f, "a.mp3", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
		now := f.now
		for _, action := range []string{usage.ActionStop, usage.ActionDeleteOldest, usage.ActionOffload} {
			f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: 900, StorageAction: action, ResetDay: 1}, &now)
			if err := f.s.PrepareUsage(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !f.s.Usage.Blocked("storage", 1) {
				t.Errorf("%s: a full station may start", action)
			}
		}
	})
}

// offloadCapFixture has segments that the offload worker queued and whose
// uploads take a while, with a storage cap and the offload action.
func offloadCapFixture(t *testing.T, segments int, limit int64) (*retentionFixture, *inboundRecorder, *time.Time) {
	t.Helper()
	f := newRetentionFixture(t)
	scratch := &Server{}
	_, _ = fakeDestinations(t, scratch, "size")
	f.s.Offload = &OffloadConfig{Store: scratch.Destinations["s3"], Destination: "s3", Backfill: true}
	f.s.Destinations = scratch.Destinations
	for i := 0; i < segments; i++ {
		usageSegment(t, f, string(rune('a'+i))+".mp3", time.Date(2026, 12, 1, i, 0, 0, 0, time.UTC))
	}
	rec := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	f.s.Recorders = rec
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{StorageCap: limit, StorageAction: usage.ActionOffload, ResetDay: 1}, &now)
	if err := f.s.enqueueOffloads(context.Background(), 200); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE status='pending'`); n != segments {
		t.Fatalf("%d of %d segments are queued", n, segments)
	}
	return f, rec, &now
}

// With the offload action recording continues while copies that will free
// enough space are still uploading, also when the offload worker queued them
// (it queues every new segment) or an earlier check did.
func TestOffloadCapActionRecordsWhileCopiesAreUploading(t *testing.T) {
	ctx := context.Background()
	f, rec, now := offloadCapFixture(t, 4, 4900)
	usageSegment(t, f, "new.mp3", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	for minute := 0; minute < 3; minute++ {
		if err := f.s.UsagePass(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if len(rec.stopped) != 0 || f.s.Usage.Blocked("storage", 1) {
			t.Fatalf("minute %d: the recorder was stopped (%v) while %d copies were still uploading", minute, rec.stopped,
				rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE status='pending'`))
		}
		*now = now.Add(time.Minute)
	}
	// They free enough, so nothing more was queued.
	if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads`); n != 4 {
		t.Errorf("%d segments are queued, want the first 4", n)
	}
	// Once they are verified, the oldest local copy goes.
	if err := f.s.uploadPending(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, f, `SELECT count(*) FROM go_segment_offloads WHERE local_state='removed'`); n != 1 || len(rec.stopped) != 0 {
		t.Fatalf("after the uploads: %d local copies removed, stopped %v", n, rec.stopped)
	}
}

// Uploads that will not free the space soon do not keep recording: the cap
// stays a cap.
func TestOffloadCapActionStopsWhenUploadsDoNotHelp(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, query string
		limit       int64
	}{
		{"held by a destination cap", `UPDATE go_segment_offloads SET error='` + msgCapHeld + `'`, 3900},
		{"failing again and again", `UPDATE go_segment_offloads SET error='x',attempts=3`, 3900},
		{"their destination is gone", `UPDATE go_segment_offloads SET destination='ftp'`, 3900},
		{"far over the cap", `UPDATE go_segment_offloads SET error=''`, 3500},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, rec, _ := offloadCapFixture(t, 4, c.limit)
			delete(f.s.Destinations, "ftp")
			if _, err := f.s.DB.Exec(c.query); err != nil {
				t.Fatal(err)
			}
			if err := f.s.UsagePass(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if len(rec.stopped) != 1 || !f.s.Usage.Blocked("storage", 1) {
				t.Fatalf("stopped %v, blocked %v", rec.stopped, f.s.Usage.Blocked("storage", 1))
			}
		})
	}
}

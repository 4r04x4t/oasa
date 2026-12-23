package server

import (
	"context"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/usage"
)

// gateRecorder notes whether a station could be started again at the moment
// it was stopped.
type gateRecorder struct {
	inboundRecorder
	gate func(int64) error
	open bool
}

func (r *gateRecorder) Stop(ctx context.Context, id int64) error {
	r.open = r.open || r.gate(id) == nil
	return r.inboundRecorder.Stop(ctx, id)
}

// A station started by "Start when the server starts" has no saved start
// request. After a cap stopped it, it must start again once the cap allows
// it, like a station started by hand, and liveness must expect it.
func TestAutostartedStationRecordsAgainAfterACapStop(t *testing.T) {
	for _, c := range []struct {
		name         string
		full, raised usage.Config
	}{
		{"storage cap", usage.Config{ResetDay: 1, StorageCap: 1500, StorageAction: usage.ActionStop},
			usage.Config{ResetDay: 1, StorageCap: 1 << 30, StorageAction: usage.ActionStop}},
		{"incoming data cap", usage.Config{ResetDay: 1, DataCapIn: 1000, Enforce: usage.EnforceStop},
			usage.Config{ResetDay: 1, DataCapIn: 1 << 30, Enforce: usage.EnforceStop}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRetentionFixture(t)
			ctx := context.Background()
			usageSegment(t, f, "a.mp3", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
			usageSegment(t, f, "b.mp3", time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
			if rows(t, f, `SELECT count(*) FROM stations WHERE auto_start=1`) != 1 || rows(t, f, `SELECT count(*) FROM go_station_intents`) != 0 {
				t.Fatal("the station must autostart and have no start request")
			}
			now := f.now
			f.s.Now = func() time.Time { return now }
			f.s.Usage = usageMeterAt(f.s.DB, c.full, &now)
			rec := &gateRecorder{inboundRecorder: inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"},
				inbound: map[int64]int64{1: 5000}}, gate: f.s.Usage.StartGate}
			f.s.Recorders = rec
			if err := f.s.UsagePass(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if len(rec.stopped) != 1 || rec.state != "stopped" {
				t.Fatalf("the cap did not stop the recorder: %v %s", rec.stopped, rec.state)
			}
			if rec.open {
				t.Error("the saved start request could start the station again while the cap was stopping it")
			}
			f.s.Usage.SetConfig(c.raised)
			if err := f.s.UsagePass(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := f.s.Usage.StartGate(1); err != nil {
				t.Fatalf("still blocked: %v", err)
			}
			if err := f.s.reconcileRecorderIntents(ctx); err != nil {
				t.Fatal(err)
			}
			if rec.state != "recording" {
				t.Errorf("the cap was raised, but the autostarted station stays %s", rec.state)
			}
			rec.state = "stopped"
			if _, err := f.s.RecordingLiveness(ctx); err != nil {
				t.Fatal(err)
			}
			now = now.Add(24 * time.Hour)
			live, err := f.s.RecordingLiveness(ctx)
			if err != nil || len(live) != 1 || live[0].State != "stale" {
				t.Errorf("a day without a recorder, liveness reports %+v: %v", live, err)
			}
		})
	}
}

// A station the user stopped stays stopped: a cap that stops its recorder
// meanwhile does not turn that into a start request.
func TestCapStopKeepsAStopRequest(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	usageSegment(t, f, "a.mp3", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	if err := recordIntent(ctx, f.s.DB, 1, false); err != nil {
		t.Fatal(err)
	}
	rec := &inboundRecorder{fakeRecorder: fakeRecorder{state: "recording"}}
	f.s.Recorders = rec
	now := f.now
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1, StorageCap: 900, StorageAction: usage.ActionStop}, &now)
	if err := f.s.UsagePass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(rec.stopped) != 1 || rows(t, f, `SELECT count(*) FROM go_station_intents WHERE desired=0`) != 1 {
		t.Fatalf("stopped %v, stop requests %d", rec.stopped, rows(t, f, `SELECT count(*) FROM go_station_intents WHERE desired=0`))
	}
}

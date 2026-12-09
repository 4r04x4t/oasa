package server

import (
	"context"
	"errors"
	"testing"

	"onlineaudiostreamarchiver/internal/metadata"
)

type fakeRecorder struct {
	state     string
	starts    int
	stops     int
	failStart bool
}

func (f *fakeRecorder) Start(int64) error {
	f.starts++
	if f.failStart {
		return errors.New("test failure")
	}
	f.state = "recording"
	return nil
}
func (f *fakeRecorder) Stop(context.Context, int64) error       { f.stops++; f.state = "stopped"; return nil }
func (f *fakeRecorder) Snapshot(int64) (string, string, string) { return f.state, "", "" }
func (f *fakeRecorder) CurrentTrack(int64) (string, *metadata.Track, string) {
	return "stopped", nil, ""
}
func (f *fakeRecorder) SetProfile(context.Context, int64, string) error { return nil }

func TestRecordingIntentsAreDurableAndIdempotent(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at)
		VALUES(1,'Test','test','https://invalid.example','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	recorder := &fakeRecorder{state: "stopped"}
	s.Recorders = recorder
	if err := s.setRecordingIntent(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if recorder.starts != 0 {
		t.Fatal("request started capture before reconciliation")
	}
	for i := 0; i < 2; i++ {
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if recorder.starts != 1 {
		t.Fatalf("replayed start %d times", recorder.starts)
	}
	if err := s.setRecordingIntent(ctx, 1, false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if recorder.stops != 1 {
		t.Fatalf("replayed stop %d times", recorder.stops)
	}
	var desired int
	if err := db.QueryRow("SELECT desired FROM go_station_intents WHERE station_id=1").Scan(&desired); err != nil || desired != 0 {
		t.Fatalf("durable desired=%d err=%v", desired, err)
	}
}

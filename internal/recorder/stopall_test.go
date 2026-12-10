package recorder

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// StopAll's error after the wait ran out names the stations still stopping,
// so a slow shutdown or in-process restart can be traced to a station; a
// second call keeps waiting for the same stops.
func TestStopAllNamesSlowStations(t *testing.T) {
	m := &Manager{runs: map[int64]*runningStation{}}
	finished := make(chan struct{})
	close(finished)
	stuck := make(chan struct{})
	m.runs[3] = &runningStation{cancel: func() {}, done: finished}
	m.runs[12] = &runningStation{cancel: func() {}, done: stuck}
	m.runs[7] = &runningStation{cancel: func() {}, done: stuck}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := m.StopAll(ctx)
	if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "stations still stopping: 7, 12") || strings.Contains(err.Error(), "3") {
		t.Fatalf("StopAll: %v", err)
	}
	close(stuck)
	if err := m.StopAll(context.Background()); err != nil {
		t.Fatalf("StopAll after the stops: %v", err)
	}
}

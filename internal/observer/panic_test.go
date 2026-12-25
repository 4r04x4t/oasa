package observer

import (
	"context"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
)

type panickingGetter struct{}

func (panickingGetter) GetStatus(context.Context, streamfind.StatusRequest) (*streamfind.StatusResponse, error) {
	panic("broken status page")
}

// A panic would end the process and with it every recording. While one
// server is polled it ends that poll only, and the server waits its turn.
func TestPollGoesOnAfterAPanic(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	id := addServer(t, db, "http://radio.example:8000")
	now := time.Now()
	svc := &Service{DB: db, Getter: panickingGetter{}, Now: func() time.Time { return now }}
	svc.init()
	targets, err := svc.due(ctx, now)
	if err != nil || len(targets) != 1 {
		t.Fatalf("due %v, %v", targets, err)
	}
	svc.poll(ctx, targets[0])
	if svc.running[id] || !svc.next[id].After(now) {
		t.Fatalf("running %v, next poll %v", svc.running[id], svc.next[id].Sub(now))
	}
}

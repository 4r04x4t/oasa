package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// awaitWorkers names the workers that have not ended when the wait runs
// out, so a slow in-process restart can be traced to a worker, and keeps
// the errors of the ended ones (not a cancellation).
func TestAwaitWorkersReportsSlowWorkers(t *testing.T) {
	exits := make(chan workerExit, 4)
	pending := map[string]bool{"exports": true, "programme guide": true, "backups": true, "usage": true}
	exits <- workerExit{name: "usage", err: context.Canceled}
	exits <- workerExit{name: "exports", err: errors.New("exports: disk full")}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	slow, err := awaitWorkers(ctx, exits, pending)
	if strings.Join(slow, ",") != "backups,programme guide" {
		t.Fatalf("slow workers %v", slow)
	}
	if err == nil || !strings.Contains(err.Error(), "disk full") || strings.Contains(err.Error(), "canceled") {
		t.Fatalf("errors: %v", err)
	}
	if len(pending) != 2 || !pending["backups"] || !pending["programme guide"] {
		t.Fatalf("pending after the wait: %v", pending)
	}
	// A later wait continues with the remaining workers only.
	exits <- workerExit{name: "backups"}
	exits <- workerExit{name: "programme guide"}
	slow, err = awaitWorkers(context.Background(), exits, pending)
	if len(slow) != 0 || err != nil || len(pending) != 0 {
		t.Fatalf("after all exits: slow %v, err %v, pending %v", slow, err, pending)
	}
}

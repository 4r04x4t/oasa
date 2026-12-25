package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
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

// A worker that returns before the run ends is started again, whether it
// failed or not; its error at the end of the run is passed on.
func TestKeepRunningRestartsAWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runs := 0
	err := keepRunning(ctx, worker{name: "test", run: func() error {
		if runs++; runs == 1 {
			return errors.New("first write failed")
		}
		cancel()
		return errors.New("last error")
	}})
	if runs != 2 || err == nil || err.Error() != "last error" {
		t.Fatalf("%d runs, error %v", runs, err)
	}
}

// A panic would end the process and with it every recording. A worker that
// panics is logged with its stack and started again instead.
func TestKeepRunningRestartsAWorkerThatPanics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	runs := 0
	err := keepRunning(ctx, worker{name: "test", run: func() error {
		if runs++; runs == 1 {
			panic("broken worker")
		}
		cancel()
		return nil
	}})
	if runs != 2 || err != nil {
		t.Fatalf("%d runs, error %v", runs, err)
	}
	for _, want := range []string{"background worker test", "broken worker", "shutdown_test.go"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log lacks %q: %s", want, logged.String())
		}
	}
}

// A worker that already reported its end is never called slow, even when
// the time to wait is over.
func TestAwaitWorkersCountsReportedExitsAfterTheDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 50 {
		exits := make(chan workerExit, 2)
		exits <- workerExit{name: "usage"}
		exits <- workerExit{name: "exports"}
		if slow, err := awaitWorkers(ctx, exits, map[string]bool{"usage": true, "exports": true}); len(slow) != 0 || err != nil {
			t.Fatalf("slow workers %v, error %v", slow, err)
		}
	}
}

// One client that has stopped reading a recording, such as a paused player
// or a slow download, delays neither the restart after Apply, during which
// no station records, nor uses up the time for the backup at shutdown.
func TestStalledDownloadDelaysNeitherApplyNorShutdown(t *testing.T) {
	const acceptable = 25 * time.Second // shutdownGrace is 30 s
	fake, _, storage := restoreEnv(t)
	path := filepath.Join(storage, "recordings", "radio", "a.mp3")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Sparse, and larger than all socket buffers together.
	if err := os.Truncate(path, 256<<20); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	prepareDatabase(t, storage,
		`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'R','radio','https://r.example/',0,'x')`,
		`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(1,1,'a.mp3','`+path+`','2026-01-01T00:00:00Z','2026-01-01T00:05:00Z',300,268435456,'mp3','completed','x')`,
		`INSERT INTO go_backups(destination,object_key,status,requested_by,created_at,updated_at)
			VALUES('s3','backups/earlier','verified','schedule','`+stamp+`','`+stamp+`')`)
	w := startWorker(t, storage, map[string]string{"OASA_RESTORE_FROM": "", "OASA_BACKUP_DESTINATION": "s3", "OASA_BACKUP_INTERVAL": "168h"})
	stall := func() {
		t.Helper()
		resp, err := (&http.Client{Jar: w.client.Jar, Transport: &http.Transport{}}).Get("http://" + w.address + "/api/timeshift/segment/1")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("download: %v %v", resp, err)
		}
		t.Cleanup(func() { resp.Body.Close() }) // open, but never read
	}
	stall()
	if code, out := w.call(http.MethodPost, "/api/settings", `{"values":{"OASA_MAX_RECORDERS":"3"}}`); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	applied := time.Now()
	if code, _ := w.call(http.MethodPost, "/api/settings/apply", `{}`); code != http.StatusAccepted {
		t.Fatalf("apply: %d", code)
	}
	for w.maxRecorders() != float64(3) {
		if time.Since(applied) > 2*time.Minute {
			t.Fatal("the worker did not come back")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if took := time.Since(applied); took > acceptable {
		t.Errorf("one stalled download stopped all recording for %s after Apply", took.Round(time.Second))
	}
	stall()
	backups := func() (n int) {
		for _, request := range fake.Requests() {
			if strings.HasPrefix(request, "PUT") && strings.Contains(request, "backups/oasa-") {
				n++
			}
		}
		return n
	}
	before, stopped := backups(), time.Now()
	w.cancel()
	err := <-w.done
	if took := time.Since(stopped); took > acceptable || err != nil || backups() == before {
		t.Errorf("shutdown with one stalled download: %s, error %v, %d shutdown backups", took.Round(time.Second), err, backups()-before)
	}
}

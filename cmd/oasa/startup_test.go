package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"os/exec"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/server"
)

// needMediaTools skips a test that runs the whole worker without FFmpeg.
func needMediaTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
}

// prepareDatabase runs statements on the database of storage before the
// worker starts.
func prepareDatabase(t *testing.T, storage string, statements ...string) {
	t.Helper()
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// servedWorker is a worker that runs in the test process through serve.
type servedWorker struct {
	address string
	client  *http.Client
	cancel  context.CancelFunc
	done    chan error
}

// startWorker starts the worker on storage with env added to the environment
// and signs in as the administrator.
func startWorker(t *testing.T, storage string, env map[string]string) *servedWorker {
	t.Helper()
	needMediaTools(t)
	w := &servedWorker{address: freePort(t), done: make(chan error, 1)}
	for key, value := range map[string]string{"OASA_STORAGE": storage, "OASA_LISTEN": w.address, "OASA_ADMIN_ID": "TEST-IDENTITY-01",
		"OASA_ADMIN_PASSWORD": "test-passphrase-long", "OASA_ENCODER_EFFORT": "5"} {
		t.Setenv(key, value)
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	ended := make(chan struct{})
	go func() { defer close(ended); w.done <- serve(ctx, envCfg) }()
	t.Cleanup(func() { cancel(); <-ended })
	jar, _ := cookiejar.New(nil)
	w.client = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if code, _ := w.call(http.MethodPost, "/api/auth/login", `{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`); code == http.StatusOK {
			return w
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not start")
		}
	}
}

// call sends one API request; the status is 0 when the worker did not answer.
func (w *servedWorker) call(method, path, body string) (int, map[string]any) {
	req, _ := http.NewRequest(method, "http://"+w.address+path, strings.NewReader(body))
	req.Header.Set("Origin", "http://"+w.address)
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// maxRecorders is the recorder limit in effect, or nil without an answer.
func (w *servedWorker) maxRecorders() any {
	_, out := w.call(http.MethodGet, "/api/capacity", "")
	limits, _ := out["limits"].(map[string]any)
	return limits["max_recorders"]
}

// A background queue that fails, here at its first write, is started again.
// It must not end the worker and with it every recording.
func TestFailingBackgroundQueueDoesNotStopTheWorker(t *testing.T) {
	storage := t.TempDir()
	prepareDatabase(t, storage,
		`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01T00:00:00Z')`,
		`INSERT INTO go_manage_ops(id,kind,station_id,status,actor_kind,actor,created_at,updated_at)
			VALUES('op-left','station-rename',1,'running','system','','x','x')`,
		`CREATE TRIGGER test_failure BEFORE UPDATE ON go_manage_ops BEGIN SELECT RAISE(ABORT,'test failure'); END`)
	w := startWorker(t, storage, nil)
	select {
	case err := <-w.done:
		t.Fatalf("one failing queue ended the worker: %v", err)
	case <-time.After(2 * time.Second):
	}
	if code, _ := w.call(http.MethodGet, "/api/auth/me", ""); code != http.StatusOK {
		t.Fatalf("the worker does not answer: %d", code)
	}
	prepareDatabase(t, storage, `DROP TRIGGER test_failure`)
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		var status string
		if err := db.QueryRow(`SELECT status FROM go_manage_ops WHERE id='op-left'`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != "running" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the queue was not started again")
		}
	}
}

package main

import (
	"net/http"
	"testing"
	"time"
)

// settingsState is GET /api/settings: the waiting settings and the answer.
func settingsState(t *testing.T, w *servedWorker) (map[string]bool, map[string]any) {
	t.Helper()
	code, out := w.call(http.MethodGet, "/api/settings", "")
	if code != http.StatusOK {
		return nil, nil
	}
	pending := map[string]bool{}
	for _, raw := range out["settings"].([]any) {
		if view := raw.(map[string]any); view["pending"] == true {
			pending[view["key"].(string)] = true
		}
	}
	return pending, out
}

// A setting waits until the program was started with it: not after Apply, and
// still after a start that could not use the saved settings.
func TestPendingComparesWithTheRunningProgram(t *testing.T) {
	storage := t.TempDir()
	prepareDatabase(t, storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_MAX_RECORDERS','7','x')`)
	w := startWorker(t, storage, nil)
	pending, out := settingsState(t, w)
	if len(pending) != 0 || out["restart_pending"] != false {
		t.Errorf("after the start: %v", pending)
	}
	if code, out := w.call(http.MethodPost, "/api/settings", `{"values":{"OASA_MAX_RECORDERS":"8","OASA_TRACK_STATS":"true"}}`); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	if pending, _ = settingsState(t, w); len(pending) != 1 || !pending["OASA_MAX_RECORDERS"] {
		t.Errorf("after saving: %v", pending)
	}
	apply := func() {
		t.Helper()
		_, out := settingsState(t, w)
		started := out["started_at"]
		if code, _ := w.call(http.MethodPost, "/api/settings/apply", `{}`); code != http.StatusAccepted {
			t.Fatal("apply refused")
		}
		for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
			if pending, out = settingsState(t, w); out != nil && out["started_at"] != started {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the worker did not come back")
			}
		}
	}
	apply()
	if len(pending) != 0 || w.maxRecorders() != 8.0 {
		t.Errorf("after Apply: %v waiting, %v recorders", pending, w.maxRecorders())
	}
	// A value that another version accepted makes the next start use the
	// environment alone.
	prepareDatabase(t, storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_EPG_DAYS_AHEAD','99','x')`)
	apply()
	if _, out := settingsState(t, w); out["load_error"] == "" || len(pending) != 2 || !pending["OASA_MAX_RECORDERS"] || !pending["OASA_EPG_DAYS_AHEAD"] {
		t.Errorf("after a start without the saved settings: %v waiting, load error %v", pending, out["load_error"])
	}
}

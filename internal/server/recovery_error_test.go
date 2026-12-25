package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// incompleteRecorder is a recording station whose recovery found recordings
// it could not index, with the text the recorder manager reports.
type incompleteRecorder struct{ fakeRecorder }

const recoveryProblem = "Incomplete recordings need review; details in the server log"

func (r *incompleteRecorder) Snapshot(int64) (string, string, string) {
	return "recording", "", recoveryProblem
}

// The guide sends operators to the interface status when recovery is
// incomplete: the stations table and the bot's station list show it, in both
// languages.
func TestRecoveryProblemIsShown(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at)
		VALUES(1,'Test','test','https://invalid.example','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	translated := i18n.T(i18n.Hungarian, recoveryProblem)
	if translated == recoveryProblem {
		t.Error("no Hungarian translation")
	}

	s := New(db, "", "", false)
	s.Recorders = &incompleteRecorder{}
	w := httptest.NewRecorder()
	s.stations(w, httptest.NewRequest(http.MethodGet, "/api/stations", nil), User{Role: "admin"})
	var list struct {
		Stations []struct {
			RecoveryError string `json:"recovery_error"`
		} `json:"stations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Stations) != 1 || list.Stations[0].RecoveryError != recoveryProblem {
		t.Fatalf("/api/stations: %v %s", err, w.Body)
	}
	script, err := webFiles.ReadFile("web/stations.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), "[station.recorder_error, station.recovery_error]) if (problem) state.append(\" \", element(\"span\", \"bad\", t(problem)))") {
		t.Error("the station list does not show recovery_error")
	}

	for language, want := range map[string]string{"en": recoveryProblem, "hu": translated} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		h := &TelegramCommands{Language: language, Recorders: s.Recorders}
		reply, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: "stations"})
		tx.Rollback()
		if err != nil || !strings.Contains(reply, "1: Test (recording) – "+want) {
			t.Errorf("/stations (%s): %v %q", language, err, reply)
		}
	}
}

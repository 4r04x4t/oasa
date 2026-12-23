package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const uiCheckPassword = "synthetic-password-1"

// uiCheckServer is a server with two synthetic stations, Alpha and Beta, on
// a fresh database, without any provider or destination configured. It skips
// the test unless browser checks are asked for.
func uiCheckServer(t *testing.T) (*Server, *sql.DB) {
	t.Helper()
	if os.Getenv("OASA_BROWSER_TEST") != "1" {
		t.Skip("set OASA_BROWSER_TEST=1 to run the browser checks")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	recordings := filepath.Join(dir, "recordings")
	if err := os.MkdirAll(recordings, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(t.Context(), db, "TEST-IDENTITY-01", uiCheckPassword); err != nil {
		t.Fatal(err)
	}
	uiCheckExec(t, db, `INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'Alpha','alpha','https://invalid.example/a',0,'2026-01-01'),(2,'Beta','beta','https://invalid.example/b',0,'2026-01-01')`)
	return New(db, recordings, filepath.Join(dir, "exports"), false), db
}

func uiCheckExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%v: %s", err, query)
	}
}

// runUICheck logs in with a headless browser and runs one check of
// testdata/ui_checks.js.
func runUICheck(t *testing.T, handler http.Handler, check string) {
	t.Helper()
	web := httptest.NewServer(handler)
	defer web.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "testdata/ui_checks.js", web.URL, uiCheckPassword, check)
	cmd.Env = append(os.Environ(), "TZ=UTC")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("%v\n%s", err, output)
	}
}

// Changing the login details must end on the login page with the message that
// says so, and a mistyped current password must not end a valid session.
func TestBrowserLoginDetailsFormReportsSuccessAndSurvivesATypo(t *testing.T) {
	app, _ := uiCheckServer(t)
	runUICheck(t, app, "loginDetails")
}

// A rule whose Archive.org keys or S3 destination are gone must still be
// possible to switch off in the daily archive form.
func TestBrowserDailyRuleWithUnconfiguredTargetsCanBeSwitchedOff(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,destinations,updated_at)
		VALUES(1,1,1,'alpha-radio','auto','2026-01-01','2026-01-01','','2026-01-01'),(2,1,0,'','auto','2026-01-01','','s3','2026-01-01')`)
	runUICheck(t, app, "dailyRuleWithoutTargets")
}

// Using a button of the station list or of the settings must show its result
// in that row, although the button still has the focus; a redraw keeps the
// focus on its control and a profile that is chosen but not saved.
func TestBrowserTablesAreRedrawnAfterTheirOwnButtonIsUsed(t *testing.T) {
	app, db := uiCheckServer(t)
	app.Recorders = &fakeRecorder{state: "stopped"}
	app.Settings = &SettingsHooks{Env: func(string) string { return "" }, Validate: func(func(string) string) error { return nil }, Restart: func() {}}
	uiCheckExec(t, db, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_MAX_RECORDERS','7','2026-01-01')`)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = app.reconcileRecorderIntents(ctx)
			time.Sleep(100 * time.Millisecond)
		}
	}()
	defer func() { cancel(); <-done }()
	runUICheck(t, app, "tableRedraw")
}

// Unsaved input must survive the 10-second poll when the focus is elsewhere.
func TestBrowserPollKeepsUnsavedFormInput(t *testing.T) {
	app, _ := uiCheckServer(t)
	runUICheck(t, app, "unsavedInput")
}

// uiCheckTranscript stores two recorded seconds of Alpha on 2026-01-01 with
// their transcript.
func uiCheckTranscript(t *testing.T, db *sql.DB) {
	t.Helper()
	uiCheckExec(t, db, `INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,status,created_at)
		VALUES(1,'a.wav','/nonexistent/a.wav','2026-01-01T00:00:00Z','2026-01-01T00:00:02Z',2,'completed','2026-01-01T00:00:00Z')`)
	uiCheckExec(t, db, `INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
		VALUES('tj1',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:02Z','en','local','completed',1,1,'2026-01-01','2026-01-01')`)
	uiCheckExec(t, db, `INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES('tj1',0,1767225600,1767225602,'Alpha spoken words')`)
}

// After choosing another station the archive section must not keep links, the
// transcript or language model actions of the station chosen before.
func TestBrowserSwitchingTheStationDropsThePreviousStationsData(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckTranscript(t, db)
	runUICheck(t, app, "stationSwitch")
}

// "The original language" must show the transcript itself, also after the
// summary language changed or a language without a translation was chosen.
func TestBrowserTranscriptReturnsToTheOriginalLanguage(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckTranscript(t, db)
	runUICheck(t, app, "translationToggle")
}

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

package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/settings"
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

// Turning uploading off gives up the days that still wait for it, so the form
// asks first.
func TestBrowserTurningUploadsOffAsksAboutWaitingDays(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		SELECT id,0,1,slug||'-radio','auto','2026-01-01','2026-01-01','2026-01-01' FROM stations`)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,'2026-01-02','uploading','alpha-radio-20260102','x','x')`)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,title,description,status,created_at,updated_at)
		VALUES('f1',1,'2026-01-02','audio','alpha-radio-20260102','a.mp3','a.mp3','aa',1,'t','d','pending','x','x')`)
	runUICheck(t, app, "dailyWithdraw")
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

// After a save with Enter the focus stays in the caps form, which is then
// not filled again. What was saved must still be the new starting point, so
// that a cap can be set back.
func TestBrowserSavedCapCanBeSetBack(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckExec(t, db, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_STORAGE_CAP','50GiB','2026-01-01')`)
	runUICheck(t, app, "capsSavedAgain")
}

// What is typed into a setting while a save is running is not part of that
// save. It must stay in its field.
func TestBrowserTypingDuringASettingsSaveIsKept(t *testing.T) {
	app, _ := uiCheckServer(t)
	app.Settings = &SettingsHooks{Env: func(string) string { return "" }, Validate: func(func(string) string) error { return nil }, Restart: func() {}}
	runUICheck(t, app, "typingDuringASave")
}

// uiCheckSettings is a server for the checks of the settings page, with the
// given saved settings. Its Validate refuses one value by name and one
// without a name.
func uiCheckSettings(t *testing.T, saved map[string]string) *Server {
	t.Helper()
	app, db := uiCheckServer(t)
	app.Settings = &SettingsHooks{Env: func(string) string { return "" }, Restart: func() {}, Validate: func(get func(string) string) error {
		switch get("OASA_S3_REGION") {
		case "refused":
			return errors.New("OASA_S3_REGION is refused")
		case "alone":
			return errors.New("These settings do not fit together")
		}
		return nil
	}}
	for key, value := range saved {
		uiCheckExec(t, db, `INSERT INTO go_settings(key,value,updated_at) VALUES(?,?,'2026-01-01')`, key, value)
	}
	return app
}

// What is typed into the settings must survive a visit to another group or
// page, and "Use default" is a change that only Save sends.
func TestBrowserUnsavedSettingsSurviveLeavingTheGroup(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_MAX_RECORDERS": "7", "OASA_TELEGRAM_TOKEN": "123456:saved"}), "settingsKept")
}

// "Use default" on an edited field must remove the saved value, not store an
// empty one, and must leave the edits of other groups alone.
func TestBrowserUseDefaultSendsOnlyAReset(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_MAX_RECORDERS": "7"}), "settingsReset")
}

// A typed secret and a ticked "clear" box exclude each other, so that no
// typed secret is dropped.
func TestBrowserSecretIsTypedOrCleared(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_TELEGRAM_TOKEN": "123456:saved"}), "settingsSecret")
}

// When the server asks for the password, the page must show its field, also
// for a setting without a lock.
func TestBrowserSettingsAskForThePasswordTheServerWants(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsPassword")
}

// The list of the settings must show what the form with the caps saved, and
// leave the editing to it.
func TestBrowserCapsHaveOneEditor(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_STORAGE_CAP": "50GiB"}), "settingsCaps")
}

// A group whose settings are not next to each other must still be drawn once.
func TestBrowserSettingGroupsAreDrawnOnce(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsGroups")
}

// The next user of the tab must not find the administrator's settings,
// typed secrets or password in the page.
func TestBrowserLogoutEmptiesTheSettings(t *testing.T) {
	app := uiCheckSettings(t, map[string]string{"OASA_TELEGRAM_TOKEN": "123456:saved"})
	if err := AddViewer(t.Context(), app.DB, "VIEWER-IDENTITY1", uiCheckPassword); err != nil {
		t.Fatal(err)
	}
	runUICheck(t, app, "settingsLogout")
}

// The controls of the save bar disappear when they are used. The keyboard
// focus must go on to something that is still there.
func TestBrowserSaveBarKeepsTheKeyboardFocus(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsFocus")
}

// Until the restarted worker answers, "Apply now" must not look ready, and
// the page must say what it waits for.
func TestBrowserApplyShowsThatItIsRunning(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_MAX_RECORDERS": "7"}), "settingsApplying")
}

func TestBrowserSaveBarShowsOneState(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsBar")
}

func TestBrowserRefusedSettingsAreShownAtTheirFields(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsErrors")
}

func TestBrowserSettingFieldsSaveTheirValues(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsFields")
}

func TestBrowserSettingsDoNotMisreadWhatIsTyped(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_TELEGRAM_TOKEN": "123456:saved"}), "settingsReview")
}

func TestBrowserApplyKeepsTypedForms(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, map[string]string{"OASA_MAX_RECORDERS": "7"}), "applyKeepsForms")
}

// uiCheckSettingSources is a settings page with values of every origin. The
// running program does not use the saved OASA_MAX_RECORDERS yet.
func uiCheckSettingSources(t *testing.T) *Server {
	t.Helper()
	app := uiCheckSettings(t, map[string]string{"OASA_MAX_RECORDERS": "7", "OASA_S3_BUCKET": "my-bucket", "OASA_EPG_ALLOW_PRIVATE": "true"})
	app.Settings.Env = func(key string) string {
		return map[string]string{"OASA_MAX_RECORDER_CPU": "60", "OASA_STORAGE": "/srv/oasa", "OASA_FFMPEG": "/usr/bin/ffmpeg", "OASA_LOCKED_SETTINGS": "OASA_FFMPEG"}[key]
	}
	app.Settings.Running = settings.Lookup(map[string]string{"OASA_S3_BUCKET": "my-bucket", "OASA_EPG_ALLOW_PRIVATE": "true"}, app.Settings.Env)
	return app
}

func TestBrowserSettingRowsNameRangeDefaultAndOrigin(t *testing.T) {
	runUICheck(t, uiCheckSettingSources(t), "settingsRows")
}

// The page draws and checks every setting from its definition. Both must fit
// the server for each of them, also for one that is added later.
func TestBrowserEverySettingFitsThePage(t *testing.T) {
	type answer struct {
		Value  string `json:"value"`
		Detail string `json:"detail"`
	}
	answers := map[string][]answer{}
	for _, d := range settings.Definitions {
		values := []string{"", d.Default, d.Example, d.Min, d.Max}
		switch d.Kind {
		case settings.Number:
			low, _ := strconv.ParseFloat(d.Min, 64)
			high, _ := strconv.ParseFloat(d.Max, 64)
			for _, number := range []float64{low - 1, low + 0.5, high - 0.5, high + 1} {
				values = append(values, strconv.FormatFloat(number, 'f', -1, 64))
			}
			values = append(values, "many", "NaN", "Infinity", "0x10", "+"+d.Max)
		case settings.Duration:
			low, _ := time.ParseDuration(d.Min)
			high, _ := time.ParseDuration(d.Max)
			values = append(values, (low - time.Second).String(), (low + time.Second).String(), (high - time.Second).String(), (high + time.Second).String(), "5", "2 h", "1d", "1.5h")
		case settings.Size:
			values = append(values, "0", "1KiB", "1MiB", "63MiB", "50 GiB", "1.5TB", "-1GB", "lots", "1gib", "2097152TiB")
		case settings.Choice:
			values = d.Choices
		case settings.Order, settings.List:
			if d.Choices != nil {
				values = append(values, d.Choices[len(d.Choices)-1], strings.Join(d.Choices, ","))
			}
		}
		for _, value := range values {
			detail := ""
			if err := settings.Check(d, value); err != nil {
				detail = err.Error()
			}
			answers[d.Key] = append(answers[d.Key], answer{value, detail})
		}
	}
	app := uiCheckSettings(t, nil)
	runUICheck(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/test/setting-values" {
			jsonResponse(w, http.StatusOK, answers)
			return
		}
		app.ServeHTTP(w, r)
	}), "settingsAll")
}

func TestBrowserAddressOpensASetting(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsAddress")
}

// Settings for tuning are folded away, but never one that was changed or that
// Save complains about.
func TestBrowserTuningSettingsAreFolded(t *testing.T) {
	runUICheck(t, uiCheckSettingSources(t), "settingsMore")
}

func TestBrowserSettingRowsFitEveryWidth(t *testing.T) {
	runUICheck(t, uiCheckSettingSources(t), "settingsWidths")
}

func TestBrowserSearchFindsSettingsOfAllGroups(t *testing.T) {
	runUICheck(t, uiCheckSettingSources(t), "settingsSearch")
}

func TestBrowserSettingGroupsAreEasyToMoveIn(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "settingsNavigation")
}

func TestBrowserRemembersItsPreferences(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T10:00:00Z", "2026-03-01T13:00:00Z"})
	runUICheck(t, app, "preferences")
}

// A bot token, users and chats alone are refused: webhook mode, the default,
// also needs a secret.
func TestBrowserTelegramPanelNamesTheWebhookSecret(t *testing.T) {
	runUICheck(t, uiCheckSettings(t, nil), "telegramHint")
}

func TestBrowserHiddenTabDoesNotPoll(t *testing.T) {
	app, _ := uiCheckServer(t)
	runUICheck(t, app, "hiddenTab")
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

// uiCheckDay stores a finished archived day of Alpha with its audio file f1.
func uiCheckDay(t *testing.T, db *sql.DB, recorded float64) {
	t.Helper()
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at) VALUES(1,1,0,'auto','2026-01-01','2026-01-01')`)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_days(station_id,day,status,recorded_seconds,gap_count,gap_seconds,created_at,updated_at)
		VALUES(1,'2026-01-02','local',?,0,0,'2026-01-03','2026-01-03')`, recorded)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
		VALUES('f1',1,'2026-01-02','audio','alpha-20260102.mp3','alpha-20260102.mp3','x',10,'local','2026-01-03','2026-01-03')`)
}

// A completely recorded day must not read 00:00:00, and the links of its
// notes, summary and translation must be told apart.
func TestBrowserArchivedDaysShowAFullDayAndNameSummaryAndTranslation(t *testing.T) {
	app, db := uiCheckServer(t)
	// What renderDay stores for contiguous 7-minute segments over both midnights.
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	var segments []archive.Segment
	for at := start.Add(-3 * time.Minute); at.Before(start.Add(24 * time.Hour)); at = at.Add(7 * time.Minute) {
		segments = append(segments, archive.Segment{Start: at, End: at.Add(7 * time.Minute)})
	}
	spans, gaps := archive.DaySpans(segments, start, start.AddDate(0, 0, 1))
	var recorded time.Duration
	for _, span := range spans {
		recorded += span.Length
	}
	if recorded != 24*time.Hour || len(gaps) != 0 {
		t.Fatalf("fixture: %v recorded, %d gaps", recorded, len(gaps))
	}
	uiCheckDay(t, db, recorded.Seconds())
	for id, file := range map[string][2]string{"f2": {"notes", "alpha-20260102.txt"},
		"f3": {"summary", "alpha-20260102-summary.txt"}, "f4": {"translation", "alpha-20260102-transcript.hu.txt"}} {
		uiCheckExec(t, db, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES(?,1,'2026-01-02',?,?,?,'x',10,'local','2026-01-03','2026-01-03')`, id, file[0], file[1], file[1])
	}
	runUICheck(t, app, "archivedDays")
}

// Editing only the description must be possible for every stored station.
func TestBrowserStationFormSavesLongRetentionAndRE2Patterns(t *testing.T) {
	app, db := uiCheckServer(t)
	declareStations(t, db)
	runUICheck(t, app, "stationForm")
}

// While Apply stops the recorders, the old worker still answers for a few
// seconds. The page must wait for the restarted worker: otherwise it reloads
// from the old one and then keeps asking for the changes to be applied.
func TestBrowserApplyWaitsForTheRestartedWorker(t *testing.T) {
	old, db := uiCheckServer(t)
	next := New(db, old.Recordings, old.Exports, false)
	accept := func(func(string) string) error { return nil }
	env := func(string) string { return "" }
	var serving atomic.Pointer[Server]
	var applied atomic.Int32
	serving.Store(old)
	next.Settings = &SettingsHooks{Env: env, Validate: accept, Restart: func() { applied.Add(1) }}
	old.Settings = &SettingsHooks{Env: env, Validate: accept, Restart: func() {
		applied.Add(1)
		time.Sleep(4 * time.Second) // the recorders stop
		next.AdoptSessions(old)
		saved, err := storedSettings(context.Background(), db)
		if err != nil {
			t.Error(err)
		}
		next.Settings.Running = settings.Lookup(saved, env)
		serving.Store(nil) // the port is closed
		time.Sleep(time.Second)
		serving.Store(next)
	}}
	runUICheck(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := serving.Load()
		if s == nil {
			panic(http.ErrAbortHandler)
		}
		s.ServeHTTP(w, r)
	}), "applySettings")
	if n := applied.Load(); n != 1 {
		t.Errorf("restarts: %d, want 1", n)
	}
}

// The preview of an import must say which settings are left out because this
// server takes them from the environment, without showing a secret.
func TestBrowserImportNamesLockedSettings(t *testing.T) {
	app, _ := uiCheckServer(t)
	app.Settings = &SettingsHooks{Validate: func(func(string) string) error { return nil }, Env: func(key string) string {
		return map[string]string{"OASA_LOCKED_SETTINGS": "OASA_LISTEN,OASA_BACKEND_SECRET"}[key]
	}}
	runUICheck(t, app, "importNamesLockedSettings")
}

// uiCheckProgramme stores a programme of Alpha from 10:00 to 10:30 on
// 2026-03-01 and the given recordings.
func uiCheckProgramme(t *testing.T, db *sql.DB, segments ...[2]string) {
	t.Helper()
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Minute)
	uiCheckExec(t, db, `INSERT INTO go_epg_programmes(station_id,source_kind,external_id,title,start_epoch,end_epoch,start_time,end_time,first_seen,updated_at)
		VALUES(1,'ics','p1','Morning show',?,?,?,?,'2026-03-01T00:00:00Z','2026-03-01T00:00:00Z')`,
		start.Unix(), end.Unix(), start.Format(time.RFC3339), end.Format(time.RFC3339))
	for i, segment := range segments {
		from, err := time.Parse(time.RFC3339Nano, segment[0])
		if err != nil {
			t.Fatal(err)
		}
		to, err := time.Parse(time.RFC3339Nano, segment[1])
		if err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("%d.mp3", i)
		uiCheckExec(t, db, `INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
			VALUES(1,?,?,?,?,?,1000,'completed',?)`, name, "/nonexistent/"+name, segment[0], segment[1], to.Sub(from).Seconds(), segment[0])
	}
}

// Recorded times have fractions of a millisecond. The clip form must still
// get a valid start and end inside the recorded part, so that it can be sent.
func TestBrowserCreateClipOfAPartlyRecordedProgrammeFillsAUsableForm(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T10:00:05.904532724Z", "2026-03-01T10:01:05.907797989Z"})
	runUICheck(t, app, "partlyRecordedProgramme")
	var clips int
	if err := db.QueryRow(`SELECT count(*) FROM export_jobs`).Scan(&clips); err != nil || clips != 1 {
		t.Errorf("clips queued: %d %v, want 1", clips, err)
	}
}

// With a gap in the programme, the form must hold the first recorded part,
// as the notice says, and not run past the gap.
func TestBrowserCreateClipOfAProgrammeWithAGapFillsTheFirstPart(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T09:59:00Z", "2026-03-01T10:05:00Z"}, [2]string{"2026-03-01T10:10:00Z", "2026-03-01T10:20:00Z"})
	runUICheck(t, app, "programmeWithGap")
}

// Dragging over the timeline must fill the clip times: a pixel is rarely a
// whole number of milliseconds.
func TestBrowserDraggingOverTheTimelineFillsTheClipTimes(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T06:00:00Z", "2026-03-01T18:00:00Z"})
	runUICheck(t, app, "timelineDrag")
}

// The web page lists the active links, also one made by the bot, and revokes
// them. A new link works for as long as the settings say, which the button
// tells.
func TestBrowserListsAndRevokesShareLinks(t *testing.T) {
	app, db := uiCheckServer(t)
	app.ShareLinkLength = 3 * time.Hour
	uiCheckDay(t, db, 60)
	uiCheckExec(t, db, `INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		VALUES('go-clip1',1,'Shared clip','2026-01-02T10:00:00Z','2026-01-02T10:05:00Z','mp3','/nonexistent/go-clip1.mp3','go-clip1.mp3',10,'completed','2026-01-02T11:00:00Z')`)
	if _, _, _, err := insertShare(t.Context(), db, "go_daily_share_tokens", "f1", 24*time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	runUICheck(t, app, "shareLinks")
}

// Turning a page of the clip table must not change the clip chosen for
// publishing: another one would be made public.
func TestBrowserPublishesTheChosenClipOfAnotherPage(t *testing.T) {
	app, db := uiCheckServer(t)
	app.Archive = newUpdatingArchive()
	fakeDestinations(t, app, "download")
	uiCheckExec(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<205)
		INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		SELECT 'job-'||i,1,'Clip'||i,'2026-01-02T10:00:00Z','2026-01-02T10:05:00Z','mp3','/nonexistent/job-'||i||'.mp3','job-'||i||'.mp3',10,'completed',
			strftime('%Y-%m-%dT%H:%M:%SZ','2026-01-02',i||' minutes') FROM n`)
	runUICheck(t, app, "clipChoice")
}

// The timeline of the running day must go on reloading after the tab was in
// the background and after a reload that failed.
func TestBrowserLiveTimelineReloadsAgainAfterAHiddenTabAndAFailure(t *testing.T) {
	app, _ := uiCheckServer(t)
	runUICheck(t, app, "liveReload")
}

// The answer to a button in the lower sections must appear where the user is
// looking, not only at the top of a page many screens high, and again when it
// is the same as the last one.
func TestBrowserAnswersToAnActionAreVisibleWhereItWasStarted(t *testing.T) {
	app, _ := uiCheckServer(t)
	runUICheck(t, app, "noticeInView")
}

// Recordings start at nanosecond instants, but browsers keep milliseconds.
// Playing, clipping and transcribing from the very start of a recording must
// not ask for a moment before its audio.
func TestBrowserPlaysAndClipsFromTheStartOfARecording(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T10:00:20.123456789Z", "2026-03-01T13:00:40.987654321Z"})
	runUICheck(t, app, "recordingStart")
}

// uiCheckLLM gives the server a fake local language model.
func uiCheckLLM(app *Server, targets ...string) {
	app.LLM = &LLMConfig{Providers: map[string]llm.Provider{llm.Local: &fakeLLM{name: llm.Local}}, Order: []string{llm.Local}, Targets: targets}
}

// uiCheckLLMJobs is the server for checks that decide themselves when the
// language model answers or fails.
func uiCheckLLMJobs(t *testing.T, app *Server, db *sql.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/run-llm-jobs":
			runLLMJobs(t, app)
		case "/test/fail-llm-jobs":
			uiCheckExec(t, db, `UPDATE go_llm_jobs SET status='failed',error='The provider did not answer' WHERE status='pending'`)
		default:
			app.ServeHTTP(w, r)
		}
	})
}

// After "Summary queued." and "Translation queued." the pane must show the
// finished results by itself: a finished day has no 60-second reload.
func TestBrowserQueuedSummaryAndTranslationAppearWhenTheyAreFinished(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckTranscript(t, db)
	app.Language = "en"
	uiCheckLLM(app, "en", "hu")
	runUICheck(t, uiCheckLLMJobs(t, app, db), "pendingResults")
}

// The day pane must show what the automatic options made: the translations of
// single transcripts, also when a translation of the whole day failed, and
// the summary in the language it is written in.
func TestBrowserDayPaneShowsAutomaticSummariesAndTranslations(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckTranscript(t, db)
	app.Language = "hu"
	uiCheckLLM(app, "en")
	uiCheckExec(t, db, `INSERT INTO go_llm_auto(station_id,summarize_day,summary_language,updated_at) VALUES(2,1,'de','2026-01-01')`)
	uiCheckExec(t, db, `INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
		VALUES('translation','job:tj1',1,'en','local','fake-1','1','[{"start":"2026-01-01T00:00:00Z","end":"2026-01-01T00:00:02Z","text":"Automatic English words"}]','2026-01-01T01:00:00Z')`)
	runUICheck(t, uiCheckLLMJobs(t, app, db), "automaticResults")
}

// The language model status can arrive after a day was loaded. The summary
// and translation controls must then still be usable for that day.
func TestBrowserLateLanguageModelStatusEnablesTheLoadedDay(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckTranscript(t, db)
	app.Language = "en"
	uiCheckLLM(app, "en")
	uiCheckExec(t, db, `INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,created_at)
		VALUES('summary','day:1:2026-01-01',1,'en','local','fake-1','1','Stored summary','2026-01-02T01:00:00Z')`)
	runUICheck(t, app, "lateLanguageModelStatus")
}

// stationRecorder is a recorder with a state of its own for every station.
type stationRecorder struct {
	fakeRecorder
	mu            sync.Mutex
	running       map[int64]bool
	starts, stops int
}

func (r *stationRecorder) Start(id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running[id] = true
	r.starts++
	return nil
}

func (r *stationRecorder) Stop(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.running, id)
	r.stops++
	return nil
}

func (r *stationRecorder) Snapshot(id int64) (string, string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[id] {
		return "recording", "", ""
	}
	return "stopped", "", ""
}

// uiCheckRecorder runs the start loop of the server until the test ends.
func uiCheckRecorder(t *testing.T, app *Server) *stationRecorder {
	rec := &stationRecorder{running: map[int64]bool{}}
	app.Recorders = rec
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = app.reconcileRecorderIntents(ctx)
			time.Sleep(100 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return rec
}

// The station panel has the settings of every source: typed bit rates, two
// sources edited at once, one of them refused, and a recording that goes on
// until its new settings are to be used.
func TestBrowserStationPanelSavesEverySourceWithItsOwnSettings(t *testing.T) {
	app, _ := uiCheckServer(t)
	rec := uiCheckRecorder(t, app)
	runUICheck(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/test/recorder" {
			app.ServeHTTP(w, r)
			return
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		jsonResponse(w, http.StatusOK, map[string]int{"starts": rec.starts, "stops": rec.stops})
	}), "sourceSettings")
}

// Whether something uploads is in view on every page, an automatic upload is
// switched on in one step, and a chosen part is uploaded from the timeline.
func TestBrowserUploadStatusFollowsAChosenPart(t *testing.T) {
	app, db := uiCheckServer(t)
	app.Archive = &fakeArchive{}
	uiCheckRecorder(t, app)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,upload_clips,updated_at)
		SELECT id,id=2,1,slug||'-radio','auto','2026-01-05','2026-01-01',1,'2026-01-01' FROM stations`)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T10:00:00Z", "2026-03-01T13:00:00Z"})
	set := func(current *currentUpload) {
		app.archiveState.mu.Lock()
		app.archiveState.current = current
		app.archiveState.mu.Unlock()
	}
	runUICheck(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/uploading":
			current := &currentUpload{name: "a.opus", item: "alpha-20260301-1001", station: 1, size: 1000, since: time.Now()}
			current.sent.Store(289)
			set(current)
		case "/test/uploaded":
			uiCheckExec(t, db, `DELETE FROM go_export_publish`)
			set(nil)
		default:
			app.ServeHTTP(w, r)
		}
	}), "uploadStatus")
}

// Users who are not administrators have the same pages, without the settings
// and actions that are refused to them.
func TestBrowserPagesWorkForOtherUsers(t *testing.T) {
	app, db := uiCheckServer(t)
	uiCheckRecorder(t, app)
	if err := AddViewer(t.Context(), db, "VIEWER-IDENTITY1", uiCheckPassword); err != nil {
		t.Fatal(err)
	}
	runUICheck(t, app, "viewerPages")
}

// Every page has room for its texts in every language, on a computer and on
// a phone, and shows no English text that has a translation.
func TestBrowserEveryLanguageFitsItsPlace(t *testing.T) {
	app, db := uiCheckServer(t)
	app.Archive = &fakeArchive{}
	uiCheckRecorder(t, app)
	uiCheckExec(t, db, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,upload_clips,updated_at)
		SELECT id,id=2,1,slug||'-radio','auto','2026-01-05','2026-01-01',1,'2026-01-01' FROM stations`)
	uiCheckProgramme(t, db, [2]string{"2026-03-01T10:00:00Z", "2026-03-01T13:00:00Z"})
	runUICheck(t, app, "everyLanguage")
}

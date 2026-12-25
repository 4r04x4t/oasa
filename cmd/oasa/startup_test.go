package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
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

// writerFunc is a log output.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The environment alone is only for saved settings that do not work. A
// database that another program keeps locked for longer than the 15 s busy
// timeout says nothing about them: startup waits and uses them.
func TestLockedDatabaseAtStartupKeepsTheSavedSettings(t *testing.T) {
	needMediaTools(t)
	for name, lockAt := range map[string]string{"while the settings are read": "", "while the run starts": "encoder effort:"} {
		t.Run(name, func(t *testing.T) {
			storage := t.TempDir()
			prepareDatabase(t, storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_MAX_RECORDERS','3','x')`)
			other, err := sql.Open("sqlite3", "file:"+filepath.Join(storage, "data.db")+"?_txlock=immediate&_busy_timeout=5000")
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			lock := sync.OnceFunc(func() {
				tx, err := other.Begin()
				if err != nil {
					t.Error(err)
					return
				}
				time.AfterFunc(16*time.Second, func() { _ = tx.Rollback() })
			})
			if lockAt == "" {
				lock()
			} else {
				old := log.Writer()
				defer log.SetOutput(old)
				log.SetOutput(writerFunc(func(line []byte) (int, error) {
					if strings.Contains(string(line), lockAt) {
						lock()
					}
					return old.Write(line)
				}))
			}
			w := startWorker(t, storage, nil)
			if got := w.maxRecorders(); got != float64(3) {
				_, out := w.call(http.MethodGet, "/api/settings", "")
				t.Fatalf("max_recorders is %v, the saved value is 3; load error: %v", got, out["load_error"])
			}
		})
	}
}

// Another worker keeps the data directory for as long as it runs, so a second
// one ends with an error. It must not wait like for a locked database: it
// would look active without serving, and take the directory over later.
func TestSecondWorkerOnTheSameStorageEnds(t *testing.T) {
	w := startWorker(t, t.TempDir(), nil)
	t.Setenv("OASA_LISTEN", freePort(t))
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, envCfg) }()
	select {
	case err := <-done:
		cancel()
		if !errors.Is(err, server.ErrStorageInUse) {
			t.Errorf("the second worker ended with %v", err)
		}
	case <-time.After(30 * time.Second):
		cancel()
		<-done
		t.Error("the second worker waits for the data directory of the first")
	}
	if code, _ := w.call(http.MethodGet, "/api/auth/me", ""); code != http.StatusOK {
		t.Errorf("the first worker does not answer: %d", code)
	}
}

// Saving checks the configuration with the same rules as startup: a value
// that the next run would refuse makes that run ignore every saved setting,
// so it is refused when it is saved.
func TestSavingRefusesSettingsThatStartupRefuses(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	w := startWorker(t, t.TempDir(), nil)
	for name, values := range map[string]map[string]string{
		"OASA_FFMPEG":  {"OASA_FFMPEG": missing},
		"OASA_FFPROBE": {"OASA_FFPROBE": missing},
		"OASA_WHISPER": {"OASA_WHISPER_CLI": missing, "OASA_WHISPER_MODEL": missing},
		"OASA_TRANSCRIBE_API_URL": {"OASA_TRANSCRIBE_API_URL": "http://127.0.0.1:9/v1/audio/transcriptions",
			"OASA_TRANSCRIBE_API_KEY": "0123456789", "OASA_TRANSCRIBE_API_MODEL": "whisper-1"},
		"OASA_LLM_MODEL_WORKERS_AI": {"OASA_WORKERS_AI_ACCOUNT": strings.Repeat("a", 32), "OASA_WORKERS_AI_TOKEN": "workers-ai-token-0123456789",
			"OASA_LLM_MODEL_WORKERS_AI": "cf/google/gemma-4-26b-a4b-it"},
		"OASA_LLM_TRANSLATE_MODEL_WORKERS_AI": {"OASA_WORKERS_AI_ACCOUNT": strings.Repeat("a", 32), "OASA_WORKERS_AI_TOKEN": "workers-ai-token-0123456789",
			"OASA_LLM_TRANSLATE_MODEL_WORKERS_AI": "cf/meta/m2m100-1.2b"},
		"OASA_BACKEND_SECRET":     {"OASA_BACKEND_SECRET": "short", "OASA_SECURE_COOKIES": "true"},
		"OASA_ARCHIVE_ACCESS_KEY": {"OASA_ARCHIVE_ACCESS_KEY": "ab:cd", "OASA_ARCHIVE_SECRET_KEY": "0123456789"},
		"OASA_TELEGRAM_WORKER_SECRET": {"OASA_TELEGRAM_TOKEN": "123456:abcdefghijklmnopqrstuvwxyzABCDEFGHI", "OASA_TELEGRAM_SECRET": "webhook-secret-0123456789",
			"OASA_TELEGRAM_USERS": "1001", "OASA_TELEGRAM_CHATS": "1001", "OASA_TELEGRAM_WORKER_SECRET": strings.Repeat("w", 300)},
	} {
		body, _ := json.Marshal(map[string]any{"values": values, "password": "test-passphrase-long"})
		code, out := w.call(http.MethodPost, "/api/settings", string(body))
		detail, _ := out["detail"].(string)
		if code != http.StatusBadRequest || !strings.Contains(detail, name) {
			t.Errorf("%s: startup refuses this value, saving it answers %d %v", name, code, out)
		}
		if _, ok := i18n.Dictionary(i18n.Hungarian)[strings.Replace(detail, name+": ", "{0}: ", 1)]; !ok {
			t.Errorf("no Hungarian translation for %q", detail)
		}
	}
}

// A configuration made on another machine can name programs and files that
// this one does not have. Startup would refuse them, so the import in the web
// interface leaves them out and lists them; everything else is imported.
func TestImportLeavesOutProgramsOfAnotherMachine(t *testing.T) {
	storage, missing := t.TempDir(), filepath.Join(t.TempDir(), "missing")
	program, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no program to stand in for whisper-cli")
	}
	w := startWorker(t, storage, nil)
	values := map[string]string{"OASA_FFMPEG": missing, "OASA_FFPROBE": "ffprobe", "OASA_WHISPER_CLI": program, "OASA_WHISPER_MODEL": missing,
		"OASA_MAX_RECORDERS": "3"}
	body, _ := json.Marshal(map[string]any{"password": "test-passphrase-long", "document": map[string]any{"oasa_config": 1, "settings": values,
		"stations": []map[string]any{{"slug": "a", "name": "A", "url": "https://a.example/", "record": false}}}})
	code, out := w.call(http.MethodPost, "/api/config/import", string(body))
	if code != http.StatusOK {
		t.Fatalf("the import is refused: %d %v", code, out)
	}
	diff, _ := out["diff"].(map[string]any)
	changes, _ := diff["settings"].([]any)
	skipped := map[string]any{}
	for _, change := range changes {
		if change := change.(map[string]any); change["action"] == "skip" && change["reason"] == "file" {
			skipped[change["key"].(string)] = change["to"]
		}
	}
	saved, err := server.ReadSettings(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range values {
		// whisper.cpp needs its program and its model together.
		if leave := value == missing || key == "OASA_WHISPER_CLI"; leave && (skipped[key] != value || saved[key] != "") {
			t.Errorf("%s is not left out and listed: saved %q, listed %v", key, saved[key], skipped[key])
		} else if !leave && saved[key] != value {
			t.Errorf("%s is not imported: %q", key, saved[key])
		}
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var stations int
	if err := db.QueryRow(`SELECT count(*) FROM stations WHERE slug='a'`).Scan(&stations); err != nil || stations != 1 {
		t.Errorf("the station is not imported: %d %v", stations, err)
	}
}

// When the saved settings fail at startup, the settings page says why, not
// only that they did.
func TestSettingsPageNamesTheStartupFailure(t *testing.T) {
	storage := t.TempDir()
	missing := filepath.Join(t.TempDir(), "missing-ffmpeg")
	prepareDatabase(t, storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_FFMPEG','`+missing+`','x')`)
	w := startWorker(t, storage, nil)
	_, out := w.call(http.MethodGet, "/api/settings", "")
	if message, _ := out["load_error"].(string); !strings.HasPrefix(message, "The saved settings failed at startup; the environment settings are used. The reason given: ") ||
		!strings.Contains(message, missing) {
		t.Fatalf("load_error does not name the failure: %q", message)
	}
}

// A kill leaves jobs 'running' or 'uploading'. When the worker starts again
// without the transcription engines or the Archive.org keys, no queue resets
// them, but they must not count as busy: that blocks deleting the transcript
// and makes a rename or deletion of the station wait for 6 hours.
func TestInterruptedJobsAreReleasedWithoutTheirService(t *testing.T) {
	const transcript = "tr-aaaaaaaaaaaaaaaaaaaaaaaa"
	storage := t.TempDir()
	prepareDatabase(t, storage,
		`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'a','a','http://127.0.0.1:9/',0,'2026-01-01T00:00:00Z')`,
		`INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_total,created_at,updated_at)
			VALUES('`+transcript+`',1,'2026-10-01T10:00:00Z','2026-10-01T11:00:00Z','auto','local','running',6,'x','x')`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-10-01','uploading','x','x')`,
		`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES('left',1,'2026-10-01','audio','a.mp3','a.mp3','',1,'uploading','x','x')`)
	w := startWorker(t, storage, nil)
	if code, out := w.call(http.MethodDelete, "/api/transcripts/"+transcript, ""); code != http.StatusOK {
		t.Errorf("deleting the interrupted transcript: %d %v", code, out)
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRow(`SELECT status FROM go_daily_archive_files WHERE id='left'`).Scan(&status); err != nil || status != "uncertain" {
		t.Errorf("interrupted Archive.org upload: %q %v", status, err)
	}
}

// "Without a token the bot is off": clearing only the token on the settings
// page turns the bot off, although the user and chat lists are still set and
// the cloud image locks the relay secret. Other settings can still be saved
// afterwards. Webhook mode sends nothing to Telegram by itself, so the test
// makes no outside connection.
func TestClearingTheTokenTurnsTheBotOff(t *testing.T) {
	w := startWorker(t, t.TempDir(), map[string]string{
		"OASA_TELEGRAM_TOKEN": "123456:abcdefghijklmnopqrstuvwxyzABCDEFGHI", "OASA_TELEGRAM_MODE": "webhook",
		"OASA_TELEGRAM_SECRET": "webhook-secret-0123456789", "OASA_TELEGRAM_USERS": "1001", "OASA_TELEGRAM_CHATS": "1001",
		"OASA_TELEGRAM_WORKER_SECRET": strings.Repeat("w", 48),
		"OASA_LOCKED_SETTINGS":        "OASA_LISTEN,OASA_SECURE_COOKIES,OASA_BACKEND_SECRET,OASA_TELEGRAM_WORKER_SECRET"})
	if code, out := w.call(http.MethodPost, "/api/settings", `{"values":{"OASA_TELEGRAM_TOKEN":""},"password":"test-passphrase-long"}`); code != http.StatusOK {
		t.Fatalf("the bot cannot be turned off by clearing its token: %d %v", code, out)
	}
	if code, out := w.call(http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_DATA_CAP_IN":"5GiB"},"password":"test-passphrase-long"}`); code != http.StatusOK {
		t.Errorf("a data cap cannot be saved with the bot turned off: %d %v", code, out)
	}
	if code, _ := w.call(http.MethodPost, "/api/settings/apply", `{}`); code != http.StatusAccepted {
		t.Fatal("apply refused")
	}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		code, out := w.call(http.MethodGet, "/api/settings", "")
		if code != http.StatusOK || out["restart_pending"] != false {
			if time.Now().After(deadline) {
				t.Fatalf("the worker did not come back: %d %v", code, out["restart_pending"])
			}
			continue
		}
		if out["load_error"] != "" {
			t.Fatalf("the cleared token is refused at the next start: %v", out["load_error"])
		}
		// The page still shows the stored lists.
		for _, view := range out["settings"].([]any) {
			if view := view.(map[string]any); view["key"] == "OASA_TELEGRAM_USERS" && view["value"] != "1001" {
				t.Fatalf("the user list is lost: %v", view)
			}
		}
		break
	}
}

// The effective value of a setting is the saved one, then the environment.
// The worker starts when these together are valid, even if the environment
// alone is incomplete (here: secure cookies are on only on the settings
// page). The test runs main in a child process.
func TestMainStartsWhenSavedSettingsCompleteTheEnvironment(t *testing.T) {
	if os.Getenv("OASA_TEST_RUN_MAIN") == "1" {
		os.Args = []string{"oasa"}
		main()
		return
	}
	needMediaTools(t)
	storage, address := t.TempDir(), freePort(t)
	prepareDatabase(t, storage, `INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_SECURE_COOKIES','true','x')`)
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainStartsWhenSavedSettingsCompleteTheEnvironment$")
	cmd.Env = append(os.Environ(), "OASA_TEST_RUN_MAIN=1", "OASA_STORAGE="+storage, "OASA_LISTEN="+address, "OASA_ADMIN_ID=TEST-IDENTITY-01",
		"OASA_ADMIN_PASSWORD=test-passphrase-long", "OASA_ENCODER_EFFORT=5", "OASA_BACKEND_SECRET="+strings.Repeat("b", 40))
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	client := &http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if resp, err := client.Get("http://" + address + "/api/auth/me"); err == nil {
			resp.Body.Close()
			break
		}
		select {
		case err := <-exited:
			t.Fatalf("the worker exits instead of starting: %v\n%s", err, output.String())
		default:
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			<-exited
			t.Fatalf("the worker did not start\n%s", output.String())
		}
	}
	cmd.Process.Signal(os.Interrupt)
	<-exited
}

// A second worker on a storage in use, for example a newer version started
// too early, must end before it changes the database of the running one.
func TestSecondWorkerDoesNotMigrateTheDatabase(t *testing.T) {
	storage := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(storage, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE go_settings(key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	lock, err := server.AcquireLock(storage)
	if err != nil {
		t.Fatal(err)
	}
	defer server.ReleaseLock(lock)
	t.Setenv("OASA_STORAGE", storage)
	t.Setenv("OASA_LISTEN", freePort(t))
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(context.Background(), envCfg); !errors.Is(err, server.ErrStorageInUse) {
		t.Errorf("the second worker ended with %v", err)
	}
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil || tables != 1 {
		t.Errorf("tables: %d %v, want the 1 that was there", tables, err)
	}
}

// A data directory whose content was moved away must not get a new, empty
// database when the worker is started on it.
func TestMovedStorageGetsNoNewDatabase(t *testing.T) {
	needMediaTools(t)
	storage := t.TempDir()
	if err := os.WriteFile(filepath.Join(storage, ".oasa-moved-to.json"), []byte(`{"to":"/new/place","at":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OASA_STORAGE", storage)
	t.Setenv("OASA_LISTEN", freePort(t))
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(context.Background(), envCfg); err == nil || !strings.Contains(err.Error(), "/new/place") {
		t.Errorf("the worker ended with %v", err)
	}
	if _, err := os.Stat(filepath.Join(storage, "data.db")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a database was created: %v", err)
	}
}

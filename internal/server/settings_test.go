package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func settingsServer(t *testing.T) (*Server, *atomic.Int32) {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Bootstrap(context.Background(), db, "settingsadmin001", "correct-horse-battery"); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	var user User
	if err := db.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&user.ID, &user.Identifier, &user.Role); err != nil {
		t.Fatal(err)
	}
	s.sessions["admin"] = session{user: user, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 99, Identifier: "viewer", Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	restarts := &atomic.Int32{}
	env := map[string]string{"OASA_STORAGE": "/data", "OASA_LANGUAGE": "hu", "OASA_TELEGRAM_TOKEN": "123:from-environment"}
	s.Settings = &SettingsHooks{Env: func(key string) string { return env[key] }, Restart: func() { restarts.Add(1) },
		Validate: func(get func(string) string) error {
			if get("OASA_MAX_RECORDERS") == "-1" {
				return errors.New("OASA_MAX_RECORDERS must be a whole number from 0 (no limit) to 1000000")
			}
			return nil
		}}
	return s, restarts
}

func TestSettingsPage(t *testing.T) {
	s, restarts := settingsServer(t)
	if code, _ := adminCallAs(t, s, "viewer", http.MethodGet, "/api/settings", ""); code != http.StatusForbidden {
		t.Fatalf("viewer can read settings: %d", code)
	}
	code, out := adminCall(t, s, http.MethodGet, "/api/settings", "")
	if code != http.StatusOK {
		t.Fatalf("read: %d %v", code, out)
	}
	byKey := map[string]map[string]any{}
	for _, raw := range out["settings"].([]any) {
		setting := raw.(map[string]any)
		byKey[setting["key"].(string)] = setting
	}
	if s := byKey["OASA_LANGUAGE"]; s["value"] != "hu" || s["source"] != "environment" {
		t.Errorf("environment value: %v", s)
	}
	if s := byKey["OASA_MAX_RECORDER_CPU"]; s["value"] != "80" || s["source"] != "default" {
		t.Errorf("default value: %v", s)
	}
	if s := byKey["OASA_TELEGRAM_TOKEN"]; s["value"] != nil || s["is_set"] != true {
		t.Errorf("a secret must never be returned: %v", s)
	}
	if s := byKey["OASA_STORAGE"]; s["bootstrap"] != true {
		t.Errorf("storage must be bootstrap-only: %v", s)
	}
	// An ordinary setting needs no password; the saved value wins over the
	// environment.
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_LANGUAGE":"en","OASA_MAX_RECORDERS":"4"}}`); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	_, out = adminCall(t, s, http.MethodGet, "/api/settings", "")
	if out["restart_pending"] != true {
		t.Error("saving should mark a restart as pending")
	}
	for _, raw := range out["settings"].([]any) {
		setting := raw.(map[string]any)
		if setting["key"] == "OASA_LANGUAGE" && (setting["value"] != "en" || setting["source"] != "web") {
			t.Errorf("saved value: %v", setting)
		}
	}
	// Protected settings and secrets need the current password.
	for _, body := range []string{`{"values":{"OASA_RETENTION_DELETE":"true"}}`, `{"values":{"OASA_TELEGRAM_TOKEN":"456:x"}}`,
		`{"values":{"OASA_RETENTION_DELETE":"true"},"password":"wrong"}`} {
		if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", body); code != http.StatusForbidden {
			t.Errorf("%s without the right password: %d", body, code)
		}
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_RETENTION_DELETE":"true"},"password":"correct-horse-battery"}`); code != http.StatusOK {
		t.Fatalf("protected setting with password: %d", code)
	}
	// Unchanged protected values need no password (saving the form again).
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_RETENTION_DELETE":"true","OASA_LANGUAGE":"hu"}}`); code != http.StatusOK {
		t.Fatalf("unchanged protected value: %d", code)
	}
	// Validation uses the same rules as startup.
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_MAX_RECORDERS":"-1"}}`); code != http.StatusBadRequest ||
		!strings.Contains(out["detail"].(string), "OASA_MAX_RECORDERS") {
		t.Fatalf("invalid value: %d %v", code, out)
	}
	for _, body := range []string{`{"values":{"OASA_STORAGE":"/elsewhere"}}`, `{"values":{"OASA_UNKNOWN":"x"}}`,
		`{"values":{"OASA_LANGUAGE":"en\nOASA_X=1"}}`, `{}`} {
		if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", body); code != http.StatusBadRequest {
			t.Errorf("%s accepted: %d", body, code)
		}
	}
	// Reset falls back to the environment.
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"reset":["OASA_LANGUAGE"]}`); code != http.StatusOK {
		t.Fatal("reset")
	}
	saved, _ := storedSettings(context.Background(), s.DB)
	if _, ok := saved["OASA_LANGUAGE"]; ok || saved["OASA_RETENTION_DELETE"] != "true" || saved["OASA_MAX_RECORDERS"] != "4" {
		t.Fatalf("saved: %v", saved)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings/apply", `{}`); code != http.StatusAccepted {
		t.Fatal("apply")
	}
	time.Sleep(500 * time.Millisecond)
	if restarts.Load() != 1 {
		t.Fatalf("restart called %d times", restarts.Load())
	}
}

func adminCallAs(t *testing.T, s *Server, cookie, method, path, body string) (int, map[string]any) {
	t.Helper()
	previous := s.sessions["admin"]
	s.sessions["admin"] = s.sessions[cookie]
	defer func() { s.sessions["admin"] = previous }()
	return adminCall(t, s, method, path, body)
}

// The settings page shows a boolean as on only for "true". Startup also
// accepts 1, t, TRUE and True from the environment, so an enabled deletion
// must not be shown as off.
func TestSettingsPageShowsEverySpellingOfAnEnabledBoolean(t *testing.T) {
	for _, c := range []struct{ key, spelling, want string }{
		{"OASA_RETENTION_DELETE", "1", "true"},
		{"OASA_RETENTION_DELETE", "TRUE", "true"},
		{"OASA_STREAM_FINDER_ALLOW_PRIVATE", "True", "true"},
		{"OASA_ARCHIVE_REMOTE_DELETE", "t", "true"},
		{"OASA_AUTOSTART", "0", "false"},
		{"OASA_S3_RECONCILE", "yes", "true"},
	} {
		s, _ := settingsServer(t)
		s.Settings.Env = func(key string) string {
			if key == c.key {
				return c.spelling
			}
			return ""
		}
		_, out := adminCall(t, s, http.MethodGet, "/api/settings", "")
		found := false
		for _, raw := range out["settings"].([]any) {
			setting := raw.(map[string]any)
			if setting["key"] != c.key {
				continue
			}
			found = true
			if setting["value"] != c.want {
				t.Errorf("%s=%s is shown as %v, startup reads it as %s", c.key, c.spelling, setting["value"], c.want)
			}
		}
		if !found {
			t.Errorf("%s is not listed", c.key)
		}
	}
}

// The caps form ticks a box only for "true", but startup also reads yes, 1
// and TRUE from the environment as on.
func TestUsagePageShowsEverySpellingOfAnEnabledBoolean(t *testing.T) {
	for spelling, want := range map[string]string{"yes": "true", "1": "true", "TRUE": "true", "no": "false"} {
		s, _ := settingsServer(t)
		s.Settings.Env = func(key string) string {
			return map[string]string{"OASA_S3_RECONCILE": spelling, "OASA_DATA_CAP_RESET_DAY": "1"}[key]
		}
		_, out := adminCall(t, s, http.MethodGet, "/api/usage", "")
		shown, _ := out["settings"].(map[string]any)
		if shown["OASA_S3_RECONCILE"] != want || shown["OASA_DATA_CAP_RESET_DAY"] != "1" {
			t.Errorf("OASA_S3_RECONCILE=%s, reset day 1: shown as %v and %v", spelling, shown["OASA_S3_RECONCILE"], shown["OASA_DATA_CAP_RESET_DAY"])
		}
	}
}

// A list of 20 stations with archive rules is an ordinary OASA_STATIONS
// value. It works in the environment, so the settings page and a
// configuration import must take it too.
func TestSettingsAcceptLongStationList(t *testing.T) {
	var list []StationSpec
	for i := 0; i < 20; i++ {
		list = append(list, StationSpec{Slug: fmt.Sprintf("station-%d", i), Name: fmt.Sprintf("Station %d", i),
			URL: fmt.Sprintf("https://stream%d.example.org/live/station-%d.mp3", i, i), Profile: "copy", SegmentMinutes: 5, TimeZone: "Europe/Budapest",
			Archive: &ArchiveSpec{Upload: true, ItemPrefix: fmt.Sprintf("my-station-%d", i), RightsConfirmed: true}})
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseStationSpecs(string(raw)); err != nil {
		t.Fatalf("the list is valid in the environment: %v", err)
	}
	s, _ := settingsServer(t)
	s.Settings.Validate = func(get func(string) string) error { _, err := ParseStationSpecs(get("OASA_STATIONS")); return err }
	body, _ := json.Marshal(map[string]any{"values": map[string]string{"OASA_STATIONS": string(raw)}, "password": "correct-horse-battery"})
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", string(body)); code != http.StatusOK {
		t.Errorf("save %d stations (%d bytes): %d %v", len(list), len(raw), code, out)
	}
	doc, _ := json.Marshal(map[string]any{"oasa_config": 1, "settings": map[string]string{"OASA_STATIONS": string(raw)}, "stations": []any{}})
	if _, err := ParseConfig(doc); err != nil {
		t.Errorf("import %d stations (%d bytes): %v", len(list), len(raw), err)
	}
	// A value that is refused is named, and other settings keep the short limit.
	for key, value := range map[string]string{"OASA_STATIONS": strings.Repeat(" ", 256*1024+1), "OASA_SERVERS": "[\n]",
		"OASA_PUBLIC_URL": "https://" + strings.Repeat("a", 4096)} {
		body, _ := json.Marshal(map[string]any{"values": map[string]string{key: value}, "password": "correct-horse-battery"})
		code, out := adminCall(t, s, http.MethodPost, "/api/settings", string(body))
		if code != http.StatusBadRequest || out["setting"] != key || out["detail"] != "The value is too long or contains line breaks" {
			t.Errorf("%s: %d %v", key, code, out)
		}
		doc, _ := json.Marshal(map[string]any{"oasa_config": 1, "settings": map[string]string{key: value}, "stations": []any{}})
		if _, err := ParseConfig(doc); err == nil || !strings.HasPrefix(err.Error(), key+": the value is too long") {
			t.Errorf("import of %s: %v", key, err)
		}
	}
}

// ReadSettings runs before the storage lock proves that this program manages
// the storage, so it must leave the database as it is.
func TestReadSettingsChangesNothing(t *testing.T) {
	ctx, storage := context.Background(), t.TempDir()
	if saved, err := ReadSettings(ctx, storage); err != nil || len(saved) != 0 {
		t.Fatalf("no database: %v %v", saved, err)
	}
	path := filepath.Join(storage, "data.db")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a database was created: %v", err)
	}
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tables := func() (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct {
		statement string
		want      map[string]string
	}{
		{`CREATE TABLE other(x)`, map[string]string{}},
		{`CREATE TABLE go_settings(key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_at TEXT NOT NULL);
			INSERT INTO go_settings VALUES('OASA_LANGUAGE','hu','x'),('OASA_UNKNOWN','1','x')`, map[string]string{"OASA_LANGUAGE": "hu"}},
	} {
		if _, err := db.Exec(c.statement); err != nil {
			t.Fatal(err)
		}
		before := tables()
		if saved, err := ReadSettings(ctx, storage); err != nil || !reflect.DeepEqual(saved, c.want) {
			t.Errorf("read %v %v, want %v", saved, err, c.want)
		}
		if after := tables(); after != before {
			t.Errorf("the schema was changed: %d entries, before %d", after, before)
		}
	}
}

// The password protects sensitive settings from someone who only holds a
// session. The number of guesses must not grow without the password: neither
// by a higher limit nor by a restart, which any administrator can start.
func TestPasswordGuessesCannotBeMultiplied(t *testing.T) {
	s, _ := settingsServer(t)
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_LOGIN_RATE":"100"}}`); code != http.StatusForbidden {
		t.Errorf("the limit is raised without the password: %d %v", code, out)
	}
	guess := func(s *Server) int {
		code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_SECURE_COOKIES":"true"},"password":"wrong-password"}`)
		return code
	}
	for i := range 5 {
		if code := guess(s); code != http.StatusForbidden {
			t.Fatalf("guess %d: %d", i+1, code)
		}
	}
	next := New(s.DB, "", "", false)
	next.Settings = s.Settings
	next.AdoptSessions(s)
	if code := guess(next); code != http.StatusTooManyRequests {
		t.Errorf("a guess after the restart: %d", code)
	}
}

// A login holds authMu while it takes mu, so handing the sessions to the next
// run of the program must not hold the two the other way round.
func TestAdoptSessionsDoesNotDeadlockAgainstALogin(t *testing.T) {
	previous, next := New(nil, "", "", false), New(nil, "", "", false)
	previous.authMu.Lock() // the login
	adopted := make(chan struct{})
	go func() {
		defer close(adopted)
		next.AdoptSessions(previous)
	}()
	time.Sleep(100 * time.Millisecond) // it now waits for authMu
	locked := make(chan struct{})
	go func() {
		previous.mu.Lock()
		defer previous.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("the login cannot take mu: deadlock")
	}
	previous.authMu.Unlock()
	<-adopted
}

// A shorter session length counts for the logins that exist when it is applied.
func TestShorterSessionLengthEndsLongSessions(t *testing.T) {
	previous, next := New(nil, "", "", false), New(nil, "", "", false)
	next.SessionLength = time.Hour
	soon := time.Now().Add(time.Minute)
	previous.sessions["long"] = session{expires: time.Now().Add(700 * time.Hour)}
	previous.sessions["short"] = session{expires: soon}
	next.AdoptSessions(previous)
	if left := time.Until(next.sessions["long"].expires); left > time.Hour {
		t.Errorf("a long session still lasts %v", left)
	}
	if !next.sessions["short"].expires.Equal(soon) {
		t.Errorf("a short session was changed to %v", next.sessions["short"].expires)
	}
}

// An account that logs in again and again must not take the places of the
// others: its oldest login ends instead.
func TestOneAccountHoldsALimitedNumberOfSessions(t *testing.T) {
	s, _ := settingsServer(t)
	admin := s.sessions["admin"]
	for i := range maxSessionsPerUser - 1 {
		s.sessions[fmt.Sprint("old", i)] = session{user: admin.user, expires: admin.expires.Add(time.Duration(i+1) * time.Minute)}
	}
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"identifier":"settingsadmin001","password":"correct-horse-battery"}`))
	r.Header.Set("Origin", "http://example.com")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	mine := 0
	for _, value := range s.sessions {
		if value.user.ID == admin.user.ID {
			mine++
		}
	}
	if mine != maxSessionsPerUser {
		t.Errorf("sessions of the account: %d, want %d", mine, maxSessionsPerUser)
	}
	if _, ok := s.sessions["admin"]; ok {
		t.Error("the oldest session is still there")
	}
	if _, ok := s.sessions["viewer"]; !ok {
		t.Error("the session of another account was ended")
	}
}

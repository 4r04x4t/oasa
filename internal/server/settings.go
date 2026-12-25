package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/usage"
)

// SettingsHooks connect the settings page to the program that runs the
// server: Validate checks a complete configuration exactly as startup does,
// Restart applies saved settings by restarting the worker in-process.
type SettingsHooks struct {
	Validate func(get func(string) string) error
	Restart  func()
	// Running returns the effective settings that the running program was
	// started with; nil means the environment and the defaults.
	Running func(string) string
	// LoadError explains why saved settings were not used at this start.
	LoadError string
	// Env reads the process environment; nil means os.Getenv.
	Env func(string) string
}

func (h *SettingsHooks) env() func(string) string {
	if h == nil || h.Env == nil {
		return os.Getenv
	}
	return h.Env
}

// ReadSettings returns the settings saved in the web interface. It is used
// at startup, before the server runs. It neither creates the database nor
// brings its schema up to date: this program may not be the one that manages
// the storage.
func ReadSettings(ctx context.Context, storage string) (map[string]string, error) {
	path, err := filepath.Abs(filepath.Join(storage, "data.db"))
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	} else if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	// Not mode=ro, which could not recover the database of a killed process.
	db, err := sql.Open("sqlite3", u.String()+"?mode=rw&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='go_settings'`).Scan(&tables); err != nil {
		return nil, err
	}
	if tables == 0 {
		return map[string]string{}, nil
	}
	return storedSettings(ctx, db)
}

func storedSettings(ctx context.Context, q rowQuerier) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT key,value FROM go_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	saved := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if d, ok := settings.Find(key); ok && !d.Bootstrap {
			saved[key] = value
		}
	}
	return saved, rows.Err()
}

// AdoptSessions keeps users logged in across an in-process restart, and
// their failed password attempts counted: every administrator can restart,
// and that must not allow more guesses.
func (s *Server) AdoptSessions(previous *Server) {
	if previous == nil {
		return
	}
	previous.mu.Lock()
	s.mu.Lock()
	// A shorter session length counts for the logins that already exist.
	limit := time.Now().Add(orDefault(s.SessionLength, 12*time.Hour))
	for token, value := range previous.sessions {
		if value.expires.After(limit) {
			value.expires = limit
		}
		s.sessions[token] = value
	}
	s.mu.Unlock()
	previous.mu.Unlock()
	// A login holds authMu while it takes mu, so mu must be free again here.
	previous.authMu.Lock()
	defer previous.authMu.Unlock()
	s.authMu.Lock()
	defer s.authMu.Unlock()
	maps.Copy(s.loginFailures, previous.loginFailures)
}

type settingView struct {
	settings.Definition
	Value string `json:"value,omitempty"`
	// Fallback is the value without a saved entry; missing for a secret.
	Fallback *string `json:"fallback,omitempty"`
	// Pending is true while the running program uses another value.
	Pending     bool   `json:"pending"`
	IsSet       bool   `json:"is_set"`
	Source      string `json:"source"`
	Environment bool   `json:"environment_set"`
	Locked      bool   `json:"locked"`
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	saved, err := storedSettings(r.Context(), s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be read")
		return
	}
	env := s.Settings.env()
	get, fallback := settings.Lookup(saved, env), settings.Lookup(nil, env)
	pending := s.pendingSettings(saved)
	views := make([]settingView, 0, len(settings.Definitions))
	for _, d := range settings.Definitions {
		value := get(d.Key)
		view := settingView{Definition: d, IsSet: value != "", Source: settings.Source(saved, env, d.Key), Environment: env(d.Key) != "",
			Locked: settings.Locked(env, d.Key), Pending: pending[d.Key]}
		if d.Kind != settings.Secret {
			without := d.Shown(fallback(d.Key))
			view.Value, view.Fallback = d.Shown(value), &without
		}
		views = append(views, view)
	}
	loadError := ""
	if s.Settings != nil {
		loadError = s.Settings.LoadError
	}
	jsonResponse(w, http.StatusOK, map[string]any{"settings": views, "restart_pending": len(pending) > 0,
		"started_at": s.started.UTC().Format(time.RFC3339Nano), "load_error": loadError, "can_apply": s.Settings != nil && s.Settings.Restart != nil})
}

// settingError is one refused value in the answer to a save.
type settingError struct {
	Setting string `json:"setting"`
	Detail  string `json:"detail"`
}

// refuseSettings answers a save with every refused value; the first one is
// also the answer's own detail.
func refuseSettings(w http.ResponseWriter, refused []settingError) {
	jsonResponse(w, http.StatusBadRequest, map[string]any{"detail": refused[0].Detail, "setting": refused[0].Setting, "errors": refused})
}

func (s *Server) saveSettings(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Values   map[string]string `json:"values"`
		Reset    []string          `json:"reset"`
		Password string            `json:"password"`
	}
	// A station list may have 256 KiB, more as a string inside JSON.
	if decodeJSONLimit(w, r, &request, 1<<20) != nil || len(request.Values)+len(request.Reset) == 0 || len(request.Values)+len(request.Reset) > 200 {
		failure(w, http.StatusBadRequest, "Invalid settings")
		return
	}
	if s.Settings == nil || s.Settings.Validate == nil {
		failure(w, http.StatusServiceUnavailable, "Settings cannot be changed in this mode")
		return
	}
	env := s.Settings.env()
	for _, key := range append(configKeys(request.Values), request.Reset...) {
		if d, ok := settings.Find(key); !ok || d.Bootstrap || settings.Locked(env, key) {
			failure(w, http.StatusBadRequest, "Invalid settings")
			return
		}
	}
	for _, key := range request.Reset {
		if _, ok := request.Values[key]; ok {
			failure(w, http.StatusBadRequest, "Invalid settings")
			return
		}
	}
	// The form of the values is checked before the password; what looks at
	// this machine is checked after it.
	var refused []settingError
	values := make(map[string]string, len(request.Values))
	for _, d := range settings.Definitions {
		value, ok := request.Values[d.Key]
		if !ok {
			continue
		}
		cleaned, valid := settings.CleanFor(d.Key, value)
		if !valid {
			refused = append(refused, settingError{d.Key, "The value is too long or contains line breaks"})
		} else if err := settings.Check(d, cleaned); err != nil {
			refused = append(refused, settingError{d.Key, err.Error()})
		}
		values[d.Key] = cleaned
	}
	if len(refused) > 0 {
		refuseSettings(w, refused)
		return
	}
	saved, err := s.storeSettings(r.Context(), values, request.Reset, false)
	if errors.Is(err, errSettingsProtected) {
		if !s.requireConfirmation(w, r, user, request.Password, "Enter your current password to change protected settings") {
			return
		}
		saved, err = s.storeSettings(r.Context(), values, request.Reset, true)
	}
	var invalid invalidSettings
	switch {
	case errors.As(err, &invalid):
		detail := invalid.Error()
		if key := settingNamed(detail, values); key != "" {
			refuseSettings(w, []settingError{{key, detail}})
			return
		}
		failure(w, http.StatusBadRequest, detail)
		return
	case errors.Is(err, errSettingsUnreadable):
		failure(w, http.StatusInternalServerError, "The settings cannot be read")
		return
	case err != nil:
		failure(w, http.StatusInternalServerError, "The settings cannot be saved")
		return
	}
	log.Printf("settings changed by user %d: %d saved, %d reset", user.ID, len(request.Values), len(request.Reset))
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved", "restart_required": len(s.pendingSettings(saved)) > 0})
}

var (
	errSettingsUnreadable = errors.New("the saved settings cannot be read")
	// errSettingsProtected asks for the password and a second attempt.
	errSettingsProtected = errors.New("a protected setting changes")
)

// invalidSettings is the reason why a configuration is refused.
type invalidSettings struct{ error }

// storeSettings saves values, removes the entries of reset and returns all
// saved settings. The configuration is read, checked and written in one
// transaction, which keeps out every other writer: two saves at the same time
// cannot store a combination that neither of them checked. Without confirmed
// it returns errSettingsProtected instead of changing a protected setting.
func (s *Server) storeSettings(ctx context.Context, values map[string]string, reset []string, confirmed bool) (map[string]string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	saved, err := storedSettings(ctx, tx)
	if err != nil {
		return nil, errors.Join(errSettingsUnreadable, err)
	}
	env := s.Settings.env()
	next := maps.Clone(saved)
	maps.Copy(next, values)
	for _, key := range reset {
		delete(next, key)
	}
	before, after := settings.Lookup(saved, env), settings.Lookup(next, env)
	if !confirmed {
		for _, d := range settings.Definitions {
			if d.Sensitive && before(d.Key) != after(d.Key) {
				return nil, errSettingsProtected
			}
		}
		// Lowering the storage cap while the cap deletes the oldest recordings
		// widens deletion, exactly as through /api/usage/caps.
		if after("OASA_STORAGE_CAP_ACTION") == usage.ActionDeleteOldest && storageCapLowered(before("OASA_STORAGE_CAP"), after("OASA_STORAGE_CAP")) {
			return nil, errSettingsProtected
		}
	}
	if err := s.Settings.Validate(settings.Effective(next, env)); err != nil {
		return nil, invalidSettings{err}
	}
	for _, key := range reset {
		if _, err := tx.ExecContext(ctx, `DELETE FROM go_settings WHERE key=?`, key); err != nil {
			return nil, err
		}
	}
	if err := writeSettings(ctx, tx, values, time.Now()); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// writeSettings saves values, which have been checked, in go_settings.
func writeSettings(ctx context.Context, exec sqlExecer, values map[string]string, now time.Time) error {
	for _, key := range configKeys(values) {
		if _, err := exec.ExecContext(ctx, `INSERT INTO go_settings(key,value,updated_at) VALUES(?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, values[key],
			now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

var settingKey = regexp.MustCompile(`OASA_[A-Z0-9_]+`)

// settingNamed is the setting that a message is about: one of the submitted
// ones that it names, otherwise the first setting in it, or "".
func settingNamed(message string, submitted map[string]string) string {
	first := ""
	for _, key := range settingKey.FindAllString(message, -1) {
		if _, ok := submitted[key]; ok {
			return key
		}
		if _, ok := settings.Find(key); ok && first == "" {
			first = key
		}
	}
	return first
}

// pendingSettings are the settings whose value, with what is saved now, is
// not the one that the running program uses: they wait for "Apply".
func (s *Server) pendingSettings(saved map[string]string) map[string]bool {
	env := s.Settings.env()
	next, running := settings.Lookup(saved, env), settings.Lookup(nil, env)
	if s.Settings != nil && s.Settings.Running != nil {
		running = s.Settings.Running
	}
	caps := s.appliedCaps.Load()
	pending := map[string]bool{}
	for _, d := range settings.Definitions {
		if d.Live || d.Bootstrap {
			continue
		}
		used := running(d.Key)
		if caps != nil {
			if value, ok := (*caps)[d.Key]; ok {
				used = value
			}
		}
		if !d.Same(next(d.Key), used) {
			pending[d.Key] = true
		}
	}
	return pending
}

// settingsPending reports whether saved settings wait for "Apply".
func (s *Server) settingsPending(ctx context.Context, q rowQuerier) (bool, error) {
	saved, err := storedSettings(ctx, q)
	return len(s.pendingSettings(saved)) > 0, err
}

func (s *Server) applySettings(w http.ResponseWriter, r *http.Request) {
	if s.Settings == nil || s.Settings.Restart == nil {
		failure(w, http.StatusServiceUnavailable, "Settings cannot be changed in this mode")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "restarting"})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	restart := s.Settings.Restart
	go func() {
		time.Sleep(300 * time.Millisecond)
		restart()
	}()
}

// storageCapLowered reports whether the storage cap goes from none or a
// larger size to a smaller one. An unparsable value is not lowered: the
// validation after the password check rejects it with its own message.
func storageCapLowered(before, after string) bool {
	old, err := usage.ParseBytes(before)
	if err != nil {
		old = 0
	}
	next, err := usage.ParseBytes(after)
	if err != nil {
		return false
	}
	return next > 0 && (old == 0 || next < old)
}

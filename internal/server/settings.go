package server

import (
	"context"
	"log"
	"net/http"
	"os"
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
// at startup, before the server runs.
func ReadSettings(ctx context.Context, storage string) (map[string]string, error) {
	db, err := OpenDatabase(ctx, storage)
	if err != nil {
		return nil, err
	}
	defer db.Close()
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

// AdoptSessions keeps users logged in across an in-process restart.
func (s *Server) AdoptSessions(previous *Server) {
	if previous == nil {
		return
	}
	previous.mu.Lock()
	defer previous.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, value := range previous.sessions {
		s.sessions[token] = value
	}
}

type settingView struct {
	settings.Definition
	Value       string `json:"value,omitempty"`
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
	get := settings.Lookup(saved, env)
	views := make([]settingView, 0, len(settings.Definitions))
	for _, d := range settings.Definitions {
		value := get(d.Key)
		view := settingView{Definition: d, IsSet: value != "", Source: settings.Source(saved, env, d.Key), Environment: env(d.Key) != "",
			Locked: settings.Locked(env, d.Key)}
		if d.Kind != settings.Secret {
			view.Value = value
			if d.Kind == settings.Bool {
				view.Value = settings.BoolText(value)
			}
		}
		views = append(views, view)
	}
	pending := s.settingsChanged.Load()
	loadError := ""
	if s.Settings != nil {
		loadError = s.Settings.LoadError
	}
	jsonResponse(w, http.StatusOK, map[string]any{"settings": views, "restart_pending": pending,
		"load_error": loadError, "can_apply": s.Settings != nil && s.Settings.Restart != nil})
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
	saved, err := storedSettings(r.Context(), s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be read")
		return
	}
	env := s.Settings.env()
	before := settings.Lookup(saved, env)
	next := make(map[string]string, len(saved))
	for key, value := range saved {
		next[key] = value
	}
	for key, value := range request.Values {
		d, ok := settings.Find(key)
		cleaned, valid := settings.CleanFor(key, value)
		if !ok || d.Bootstrap || settings.Locked(env, key) {
			failure(w, http.StatusBadRequest, "Invalid settings")
			return
		}
		if !valid {
			jsonResponse(w, http.StatusBadRequest, map[string]string{"detail": "The value is too long or contains line breaks", "setting": key})
			return
		}
		next[key] = cleaned
	}
	for _, key := range request.Reset {
		if d, ok := settings.Find(key); !ok || d.Bootstrap || settings.Locked(env, key) {
			failure(w, http.StatusBadRequest, "Invalid settings")
			return
		}
		delete(next, key)
	}
	after := settings.Lookup(next, env)
	sensitive := false
	for _, d := range settings.Definitions {
		if d.Sensitive && before(d.Key) != after(d.Key) {
			sensitive = true
		}
	}
	// Lowering the storage cap while the cap deletes the oldest recordings
	// widens deletion, exactly as through /api/usage/caps.
	if after("OASA_STORAGE_CAP_ACTION") == usage.ActionDeleteOldest && storageCapLowered(before("OASA_STORAGE_CAP"), after("OASA_STORAGE_CAP")) {
		sensitive = true
	}
	if sensitive && !s.requireConfirmation(w, r, user, request.Password, "Enter your current password to change protected settings") {
		return
	}
	if err := s.Settings.Validate(settings.Effective(next, env)); err != nil {
		failure(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be saved")
		return
	}
	defer tx.Rollback()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, key := range request.Reset {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM go_settings WHERE key=?`, key); err != nil {
			failure(w, http.StatusInternalServerError, "The settings cannot be saved")
			return
		}
	}
	for key := range request.Values {
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO go_settings(key,value,updated_at) VALUES(?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, next[key], now); err != nil {
			failure(w, http.StatusInternalServerError, "The settings cannot be saved")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be saved")
		return
	}
	s.settingsChanged.Store(true)
	log.Printf("settings changed by user %d: %d saved, %d reset", user.ID, len(request.Values), len(request.Reset))
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved", "restart_required": true})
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

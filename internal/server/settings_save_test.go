package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/usage"
)

const settingsPassword = `"password":"correct-horse-battery"`

// settingViews is GET /api/settings by key, and the whole answer.
func settingViews(t *testing.T, s *Server) (map[string]map[string]any, map[string]any) {
	t.Helper()
	code, out := adminCall(t, s, http.MethodGet, "/api/settings", "")
	if code != http.StatusOK {
		t.Fatalf("read: %d %v", code, out)
	}
	views := map[string]map[string]any{}
	for _, raw := range out["settings"].([]any) {
		view := raw.(map[string]any)
		views[view["key"].(string)] = view
	}
	return views, out
}

// useEnvironment gives s an environment with values.
func useEnvironment(s *Server, values map[string]string) {
	s.Settings.Env = func(key string) string { return values[key] }
}

// "Use environment" on a row with a typed value sent the key as a value and
// as a reset. The row was stored empty, without validation and, for a
// protected setting, without the password.
func TestSettingInValuesAndResetIsRefused(t *testing.T) {
	s, _ := settingsServer(t)
	useEnvironment(s, map[string]string{"OASA_SECURE_COOKIES": "true", "OASA_MAX_RECORDERS": "8"})
	for _, body := range []string{`{"values":{"OASA_SECURE_COOKIES":"true"},"reset":["OASA_SECURE_COOKIES"]}`,
		`{"values":{"OASA_MAX_RECORDERS":"5","OASA_LANGUAGE":"hu"},"reset":["OASA_MAX_RECORDERS"]}`} {
		if code, out := adminCall(t, s, http.MethodPost, "/api/settings", body); code != http.StatusBadRequest || out["detail"] != "Invalid settings" {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if saved, _ := storedSettings(context.Background(), s.DB); len(saved) != 0 {
		t.Errorf("saved: %v", saved)
	}
}

// Every refused value is named at once, before the password is asked for.
func TestEveryRefusedValueIsReportedBeforeThePassword(t *testing.T) {
	s, _ := settingsServer(t)
	s.Settings.Validate = func(func(string) string) error { t.Error("validated"); return nil }
	code, out := adminCall(t, s, http.MethodPost, "/api/settings",
		`{"values":{"OASA_EPG_DAYS_AHEAD":"99","OASA_MAX_RECORDER_CPU":"NaN","OASA_RETENTION_DELETE":"true","OASA_PUBLIC_URL":"a\nb","OASA_LANGUAGE":"hu"}}`)
	want := []any{map[string]any{"setting": "OASA_PUBLIC_URL", "detail": "The value is too long or contains line breaks"},
		map[string]any{"setting": "OASA_MAX_RECORDER_CPU", "detail": "OASA_MAX_RECORDER_CPU must be a number from 0 to 100"},
		map[string]any{"setting": "OASA_EPG_DAYS_AHEAD", "detail": "OASA_EPG_DAYS_AHEAD must be a whole number from 0 to 14"}}
	if code != http.StatusBadRequest || !reflect.DeepEqual(out["errors"], want) || out["setting"] != "OASA_PUBLIC_URL" ||
		out["detail"] != "The value is too long or contains line breaks" {
		t.Errorf("%d %v", code, out)
	}
}

// What the whole configuration is refused for is said at the setting that the
// message names, and not before the password: it can depend on this machine.
func TestRefusedConfigurationNamesTheSetting(t *testing.T) {
	s, _ := settingsServer(t)
	validated := 0
	refusal := ""
	s.Settings.Validate = func(func(string) string) error { validated++; return errors.New(refusal) }
	save := func(body string) (int, map[string]any) {
		return adminCall(t, s, http.MethodPost, "/api/settings", body)
	}
	refusal = "OASA_WHISPER_CLI and OASA_WHISPER_MODEL must be configured together"
	if code, _ := save(`{"values":{"OASA_WHISPER_CLI":"/bin/true"}}`); code != http.StatusForbidden || validated != 0 {
		t.Errorf("without the password: %d, validated %d times", code, validated)
	}
	for _, c := range []struct{ refusal, body, setting string }{
		{refusal, `{"values":{"OASA_WHISPER_CLI":"/bin/true"},` + settingsPassword + `}`, "OASA_WHISPER_CLI"},
		{refusal, `{"values":{"OASA_WHISPER_MODEL":"/m"}}`, "OASA_WHISPER_MODEL"},
		{refusal, `{"values":{"OASA_LANGUAGE":"en"}}`, "OASA_WHISPER_CLI"},
		{"OASA_UNKNOWN and both keys are wrong", `{"values":{"OASA_LANGUAGE":"en"}}`, ""},
	} {
		refusal = c.refusal
		code, out := save(c.body)
		if code != http.StatusBadRequest || out["detail"] != c.refusal {
			t.Errorf("%s: %d %v", c.body, code, out)
		}
		if c.setting == "" {
			if out["setting"] != nil || out["errors"] != nil {
				t.Errorf("a setting is named: %v", out)
			}
		} else if out["setting"] != c.setting || !reflect.DeepEqual(out["errors"], []any{map[string]any{"setting": c.setting, "detail": c.refusal}}) {
			t.Errorf("%s: %v", c.body, out)
		}
	}
}

// Startup reads an empty on/off value as the default. The page showed the six
// settings that are on by default as off.
func TestSettingsPageShowsTheDefaultOfAnEmptySavedBoolean(t *testing.T) {
	s, _ := settingsServer(t)
	useEnvironment(s, nil)
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_EPG":"","OASA_AUTOSTART":"","OASA_S3_RECONCILE":""}}`); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	views, _ := settingViews(t, s)
	for key, want := range map[string]string{"OASA_EPG": "true", "OASA_AUTOSTART": "true", "OASA_S3_RECONCILE": "false"} {
		if views[key]["value"] != want || views[key]["source"] != "web" {
			t.Errorf("%s: %v", key, views[key])
		}
	}
}

// Startup ignores upper case and spaces in a choice, but the list on the page
// has only the canonical spelling and showed nothing.
func TestSettingsPageShowsChoicesInTheirCanonicalSpelling(t *testing.T) {
	s, _ := settingsServer(t)
	useEnvironment(s, map[string]string{"OASA_TELEGRAM_MODE": "Polling", "OASA_LANGUAGE": " HU ", "OASA_FTP_TLS": "NONE"})
	views, _ := settingViews(t, s)
	for key, want := range map[string]string{"OASA_TELEGRAM_MODE": "polling", "OASA_LANGUAGE": "hu", "OASA_FTP_TLS": "none"} {
		if views[key]["value"] != want {
			t.Errorf("%s: %v", key, views[key])
		}
	}
}

// fallback is what a setting is without its saved entry; pending is whether
// the running program uses another value.
func TestSettingsPageNamesFallbackAndPending(t *testing.T) {
	s, _ := settingsServer(t)
	useEnvironment(s, map[string]string{"OASA_LANGUAGE": "HU", "OASA_AUTOSTART": "0", "OASA_TELEGRAM_TOKEN": "123:from-environment"})
	pendingKeys := func() []string {
		t.Helper()
		views, out := settingViews(t, s)
		var keys []string
		for key, view := range views {
			if view["pending"] == true {
				keys = append(keys, key)
			}
		}
		if out["restart_pending"] != (len(keys) > 0) {
			t.Errorf("restart_pending is %v with %v", out["restart_pending"], keys)
		}
		if raw, _ := json.Marshal(out); strings.Contains(string(raw), "from-environment") || strings.Contains(string(raw), "456:new") {
			t.Error("a secret is sent")
		}
		return keys
	}
	save := func(body string, restart bool) {
		t.Helper()
		if code, out := adminCall(t, s, http.MethodPost, "/api/settings", body); code != http.StatusOK || out["restart_required"] != restart {
			t.Fatalf("%s: %d %v", body, code, out)
		}
	}
	views, _ := settingViews(t, s)
	for key, want := range map[string]any{"OASA_LANGUAGE": "hu", "OASA_AUTOSTART": "false", "OASA_MAX_RECORDER_CPU": "80", "OASA_PUBLIC_URL": "", "OASA_TELEGRAM_TOKEN": nil} {
		if views[key]["fallback"] != want {
			t.Errorf("fallback of %s: %v", key, views[key]["fallback"])
		}
	}
	if keys := pendingKeys(); keys != nil {
		t.Errorf("pending without changes: %v", keys)
	}
	// Another spelling of the value in use changes nothing.
	save(`{"values":{"OASA_LANGUAGE":"hu","OASA_AUTOSTART":"false","OASA_MAX_RECORDER_CPU":""}}`, false)
	if keys := pendingKeys(); keys != nil {
		t.Errorf("pending with the values in use: %v", keys)
	}
	// Track statistics are read from the database at every request.
	save(`{"values":{"OASA_TRACK_STATS":"true"}}`, false)
	if keys := pendingKeys(); keys != nil {
		t.Errorf("pending although it is in effect: %v", keys)
	}
	save(`{"values":{"OASA_TELEGRAM_TOKEN":"456:new"},`+settingsPassword+`}`, true)
	if keys := pendingKeys(); !reflect.DeepEqual(keys, []string{"OASA_TELEGRAM_TOKEN"}) {
		t.Errorf("pending: %v", keys)
	}
	save(`{"values":{"OASA_LANGUAGE":"en"},"reset":["OASA_TELEGRAM_TOKEN"],`+settingsPassword+`}`, true)
	views, _ = settingViews(t, s)
	if keys := pendingKeys(); !reflect.DeepEqual(keys, []string{"OASA_LANGUAGE"}) || views["OASA_LANGUAGE"]["fallback"] != "hu" {
		t.Errorf("pending: %v; %v", keys, views["OASA_LANGUAGE"])
	}
	// The next program runs with what is saved.
	s.Settings.Running = func(key string) string {
		return map[string]string{"OASA_LANGUAGE": "en", "OASA_AUTOSTART": "false", "OASA_TELEGRAM_TOKEN": "123:from-environment"}[key]
	}
	if keys := pendingKeys(); keys != nil {
		t.Errorf("pending after the restart: %v", keys)
	}
	save(`{"reset":["OASA_LANGUAGE"]}`, true)
}

// The caps form applies what it saves, together with caps that were saved on
// the settings page before and waited for "Apply".
func TestCapsFormLeavesNothingPending(t *testing.T) {
	s, _ := settingsServer(t)
	s.Usage = NewUsageMeter(s.DB, usage.Defaults())
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_DATA_CAP_IN":"5GB"}}`); code != http.StatusOK || out["restart_required"] != true {
		t.Fatalf("save: %d %v", code, out)
	}
	if code, out := adminCall(t, s, http.MethodPost, "/api/usage/caps", `{"settings":{"OASA_DATA_CAP_OUT":"7GB"}}`); code != http.StatusOK {
		t.Fatalf("caps: %d %v", code, out)
	}
	if _, out := settingViews(t, s); out["restart_pending"] != false {
		t.Error("caps in effect wait for a restart")
	}
	if cfg := s.Usage.Config(); cfg.DataCapIn != 5e9 || cfg.DataCapOut != 7e9 {
		t.Errorf("in effect: %+v", cfg)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"reset":["OASA_DATA_CAP_OUT"]}`); code != http.StatusOK {
		t.Fatal("reset")
	}
	if views, _ := settingViews(t, s); views["OASA_DATA_CAP_OUT"]["pending"] != true || views["OASA_DATA_CAP_IN"]["pending"] != false {
		t.Errorf("after a reset: %v %v", views["OASA_DATA_CAP_OUT"], views["OASA_DATA_CAP_IN"])
	}
}

// Two saves at the same time, each valid on its own, must not leave a
// configuration that startup refuses: it would then ignore every setting.
func TestConcurrentSavesCannotCombineIntoAnInvalidConfiguration(t *testing.T) {
	const turnOff = `{"values":{"OASA_OFFLOAD_DESTINATION":""},` + settingsPassword + `}`
	document := `{"document":{"oasa_config":1,"settings":{"OASA_DATA_CAP_ENFORCE":"stop"},"stations":[]},` + settingsPassword + `}`
	for name, second := range map[string][2]string{
		"settings": {"/api/settings", `{"values":{"OASA_DATA_CAP_ENFORCE":"stop"}}`},
		"caps":     {"/api/usage/caps", `{"settings":{"OASA_DATA_CAP_ENFORCE":"stop"}}`},
		"import":   {"/api/config/import", document},
	} {
		for _, importFirst := range []bool{false, true} {
			if importFirst && name != "import" {
				continue
			}
			s, _ := settingsServer(t)
			useEnvironment(s, nil)
			if _, err := s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_OFFLOAD_DESTINATION','s3','x')`); err != nil {
				t.Fatal(err)
			}
			rule := func(get func(string) string) error {
				if get("OASA_DATA_CAP_ENFORCE") == "stop" && get("OASA_OFFLOAD_DESTINATION") == "" {
					return errors.New("not together")
				}
				return nil
			}
			validating, other := make(chan struct{}), make(chan int, 1)
			var validated atomic.Bool
			s.Settings.Validate = func(get func(string) string) error {
				if !validated.Swap(true) {
					close(validating)
					// Time for the other request to come in between.
					select {
					case code := <-other:
						other <- code
					case <-time.After(time.Second):
					}
				}
				return rule(get)
			}
			a, b := [2]string{"/api/settings", turnOff}, second
			if importFirst {
				a, b = b, a
			}
			go func() { <-validating; code, _ := adminCall(t, s, http.MethodPost, b[0], b[1]); other <- code }()
			codes := []int{0, 0}
			codes[0], _ = adminCall(t, s, http.MethodPost, a[0], a[1])
			codes[1] = <-other
			saved, err := storedSettings(context.Background(), s.DB)
			if err != nil {
				t.Fatal(err)
			}
			if rule(func(key string) string { return saved[key] }) != nil || codes[0] != http.StatusOK || codes[1] != http.StatusBadRequest {
				t.Errorf("%s, import first %v: answers %v, saved %v", name, importFirst, codes, saved)
			}
		}
	}
}

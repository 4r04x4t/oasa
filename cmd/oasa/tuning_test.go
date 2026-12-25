package main

import (
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	settingdefs "onlineaudiostreamarchiver/internal/settings"
)

func tuningOf(t *testing.T, values map[string]string) (tuning, error) {
	t.Helper()
	get := settingdefs.Lookup(values, func(string) string { return "" })
	c, err := settingsFrom(func(key string) string {
		if key == "OASA_STORAGE" {
			return "/data"
		}
		return get(key)
	})
	return c.tuning, err
}

// Without the settings everything stays as it was before they existed.
func TestTuningDefaults(t *testing.T) {
	want := tuning{sessionLength: 12 * time.Hour, shareLinkLength: 24 * time.Hour, stallTimeout: 45 * time.Second, alertGrace: 2 * time.Minute,
		storageWarningHours: 72, offloadCacheKeep: time.Hour, offloadBacklog: time.Hour,
		telegramAlerts: []string{"recording", "titles", "storage", "backup", "offload", "caps"}, telegramAdminOnly: map[string]bool{}}
	keys := []string{"OASA_SESSION_HOURS", "OASA_SHARE_LINK_HOURS", "OASA_TRUSTED_PROXIES", "OASA_TITLE_TRACKING", "OASA_STALL_TIMEOUT",
		"OASA_RECORDING_ALERT_GRACE", "OASA_DISK_WARNING_HOURS", "OASA_OFFLOAD_CACHE_KEEP", "OASA_OFFLOAD_BACKLOG_ALERT", "OASA_TELEGRAM_ALERTS",
		"OASA_TELEGRAM_ADMIN_ONLY"}
	empty := map[string]string{}
	for _, key := range keys {
		empty[key] = "" // a value cleared on the settings page
	}
	for name, values := range map[string]map[string]string{"not set": nil, "empty": empty} {
		if got, err := tuningOf(t, values); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	for key, value := range map[string]string{"OASA_SESSION_HOURS": "0", "OASA_SHARE_LINK_HOURS": "169", "OASA_TRUSTED_PROXIES": "0.0.0.0/0",
		"OASA_TITLE_TRACKING": "maybe", "OASA_STALL_TIMEOUT": "15s", "OASA_RECORDING_ALERT_GRACE": "0s", "OASA_DISK_WARNING_HOURS": "-1",
		"OASA_OFFLOAD_CACHE_KEEP": "0s", "OASA_OFFLOAD_BACKLOG_ALERT": "1m", "OASA_TELEGRAM_ALERTS": "none", "OASA_TELEGRAM_ADMIN_ONLY": "start"} {
		if _, err := tuningOf(t, map[string]string{key: value}); err == nil || !strings.HasPrefix(err.Error(), key+" ") {
			t.Errorf("%s=%s: %v", key, value, err)
		}
	}
}

func TestTuningReachesTheServerAndTheRecorders(t *testing.T) {
	got, err := tuningOf(t, map[string]string{"OASA_SESSION_HOURS": "720", "OASA_SHARE_LINK_HOURS": "3", "OASA_TRUSTED_PROXIES": "127.0.0.1, 10.0.0.0/8",
		"OASA_TITLE_TRACKING": "false", "OASA_STALL_TIMEOUT": "10m", "OASA_RECORDING_ALERT_GRACE": "1h", "OASA_DISK_WARNING_HOURS": "0",
		"OASA_OFFLOAD_CACHE_KEEP": "720h", "OASA_OFFLOAD_BACKLOG_ALERT": "5m", "OASA_TELEGRAM_ALERTS": "caps,storage",
		"OASA_TELEGRAM_ADMIN_ONLY": "stream,search"})
	if err != nil {
		t.Fatal(err)
	}
	app, manager := server.New(nil, "", "", false), &recorder.Manager{}
	got.apply(app, manager)
	if app.SessionLength != 720*time.Hour || app.ShareLinkLength != 3*time.Hour || app.AlertGrace != time.Hour || app.StorageWarningHours != 0 ||
		app.OffloadCacheKeep != 720*time.Hour || app.OffloadBacklog != 5*time.Minute || !reflect.DeepEqual(app.TelegramAlerts, []string{"storage", "caps"}) ||
		!reflect.DeepEqual(app.TrustedProxies, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("10.0.0.0/8")}) {
		t.Errorf("server: %+v", got)
	}
	if !manager.TitlesOff || manager.StallAfter != 10*time.Minute {
		t.Errorf("recorders: titles off %v, stall %s", manager.TitlesOff, manager.StallAfter)
	}
	if want := map[string]bool{"stream": true, "search": true}; !reflect.DeepEqual(got.telegramAdminOnly, want) {
		t.Errorf("admin commands: %v", got.telegramAdminOnly)
	}
}

// Behind a reverse proxy on the same machine every visitor arrives from
// 127.0.0.1. A stranger's wrong logins refused everybody's.
func TestRunningWorkerUsesTheLoginSettings(t *testing.T) {
	w := startWorker(t, t.TempDir(), map[string]string{"OASA_TRUSTED_PROXIES": "127.0.0.1", "OASA_SESSION_HOURS": "2", "OASA_SHARE_LINK_HOURS": "5",
		"OASA_DISK_WARNING_HOURS": "9"})
	login := func(address, identifier, password string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(http.MethodPost, "http://"+w.address+"/api/auth/login",
			strings.NewReader(`{"identifier":"`+identifier+`","password":"`+password+`"}`))
		r.Header.Set("Origin", "http://"+w.address)
		r.Header.Set("X-Forwarded-For", address)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	for range 5 {
		login("198.51.100.7", "a stranger", "wrong")
	}
	if resp := login("198.51.100.7", "somebody else", "wrong"); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the stranger is not limited: %d", resp.StatusCode)
	}
	resp := login("203.0.113.5", "TEST-IDENTITY-01", "test-passphrase-long")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the administrator, on another address: %d", resp.StatusCode)
	}
	if cookies := resp.Cookies(); len(cookies) != 1 || cookies[0].MaxAge != 2*3600 {
		t.Errorf("session cookie: %v", cookies)
	}
	if _, out := w.call(http.MethodGet, "/api/exports", ""); out["share_link_hours"] != 5.0 {
		t.Errorf("share link hours: %v", out["share_link_hours"])
	}
	if _, out := w.call(http.MethodGet, "/api/health", ""); out["storage_warning_hours"] != 9.0 {
		t.Errorf("storage warning hours: %v", out["storage_warning_hours"])
	}
}

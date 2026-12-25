package main

import (
	"net/http"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/llm"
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
		telegramAlerts: []string{"recording", "titles", "storage", "backup", "offload", "caps"}, telegramAdminOnly: map[string]bool{},
		defaultSegment: 30, defaultRetention: 30, clipFormat: "mp3", epgRetryMax: 24 * time.Hour, archiveSubjects: []string{"radio", "radio recording"},
		archiveExtra: map[string]string{}, archiveVerify: 24 * time.Hour, transcribeLanguages: []string{"hu", "en", "de"},
		llmContext: 8000, llmTimeout: 10 * time.Minute}
	keys := []string{"OASA_SESSION_HOURS", "OASA_SHARE_LINK_HOURS", "OASA_TRUSTED_PROXIES", "OASA_TITLE_TRACKING", "OASA_STALL_TIMEOUT",
		"OASA_RECORDING_ALERT_GRACE", "OASA_DISK_WARNING_HOURS", "OASA_OFFLOAD_CACHE_KEEP", "OASA_OFFLOAD_BACKLOG_ALERT", "OASA_TELEGRAM_ALERTS",
		"OASA_TELEGRAM_ADMIN_ONLY", "OASA_DEFAULT_SEGMENT_MINUTES", "OASA_DEFAULT_RETENTION_DAYS", "OASA_CLIP_FORMAT", "OASA_EPG_CLIP_PADDING", "OASA_EPG_RETRY_MAX",
		"OASA_ARCHIVE_SUBJECTS", "OASA_ARCHIVE_EXTRA_METADATA", "OASA_ARCHIVE_VERIFY_DEADLINE", "OASA_TRANSCRIBE_LANGUAGES", "OASA_LLM_LOCAL_CONTEXT",
		"OASA_LLM_LOCAL_TIMEOUT"}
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
		"OASA_OFFLOAD_CACHE_KEEP": "0s", "OASA_OFFLOAD_BACKLOG_ALERT": "1m", "OASA_TELEGRAM_ALERTS": "none", "OASA_TELEGRAM_ADMIN_ONLY": "start",
		"OASA_DEFAULT_SEGMENT_MINUTES": "61", "OASA_DEFAULT_RETENTION_DAYS": "0", "OASA_CLIP_FORMAT": "wav", "OASA_EPG_CLIP_PADDING": "601",
		"OASA_EPG_RETRY_MAX": "14m", "OASA_ARCHIVE_SUBJECTS": "a;b", "OASA_ARCHIVE_EXTRA_METADATA": "title=x", "OASA_ARCHIVE_VERIFY_DEADLINE": "59m",
		"OASA_TRANSCRIBE_LANGUAGES": "auto", "OASA_LLM_LOCAL_CONTEXT": "1999", "OASA_LLM_LOCAL_TIMEOUT": "121m"} {
		if _, err := tuningOf(t, map[string]string{key: value}); err == nil || !strings.HasPrefix(err.Error(), key+" ") {
			t.Errorf("%s=%s: %v", key, value, err)
		}
	}
}

func TestTuningReachesTheServerAndTheRecorders(t *testing.T) {
	got, err := tuningOf(t, map[string]string{"OASA_SESSION_HOURS": "720", "OASA_SHARE_LINK_HOURS": "3", "OASA_TRUSTED_PROXIES": "127.0.0.1, 10.0.0.0/8",
		"OASA_TITLE_TRACKING": "false", "OASA_STALL_TIMEOUT": "10m", "OASA_RECORDING_ALERT_GRACE": "1h", "OASA_DISK_WARNING_HOURS": "0",
		"OASA_OFFLOAD_CACHE_KEEP": "720h", "OASA_OFFLOAD_BACKLOG_ALERT": "5m", "OASA_TELEGRAM_ALERTS": "caps,storage",
		"OASA_TELEGRAM_ADMIN_ONLY": "stream,search", "OASA_DEFAULT_SEGMENT_MINUTES": "60", "OASA_DEFAULT_RETENTION_DAYS": "3650", "OASA_CLIP_FORMAT": "Copy",
		"OASA_EPG_CLIP_PADDING": "600", "OASA_ARCHIVE_SUBJECTS": "jazz, blues", "OASA_ARCHIVE_EXTRA_METADATA": "creator=A = B, language=hun",
		"OASA_ARCHIVE_VERIFY_DEADLINE": "336h", "OASA_TRANSCRIBE_LANGUAGES": "PL, sk"})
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
	if app.DefaultSegmentMinutes != 60 || app.DefaultRetentionDays != 3650 || app.ClipFormat != "copy" || app.ClipPadding != 10*time.Minute ||
		!reflect.DeepEqual(app.ArchiveSubjects, []string{"jazz", "blues"}) || app.ArchiveVerifyDeadline != 336*time.Hour ||
		!reflect.DeepEqual(app.ArchiveExtra, map[string]string{"creator": "A = B", "language": "hun"}) ||
		!reflect.DeepEqual(app.TranscribeLanguages, []string{"pl", "sk"}) {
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

func TestLocalModelSettingsReachTheProvider(t *testing.T) {
	for _, c := range []struct {
		context, timeout string
		tokens           int
		limit            time.Duration
	}{{"", "", 8000, 10 * time.Minute}, {"32000", "2h", 32000, 2 * time.Hour}} {
		values := map[string]string{"OASA_STORAGE": "/data", "OASA_LLM_LOCAL_URL": "http://127.0.0.1:11434", "OASA_LLM_LOCAL_MODEL": "test",
			"OASA_LLM_LOCAL_CONTEXT": c.context, "OASA_LLM_LOCAL_TIMEOUT": c.timeout}
		cfg, err := settingsFrom(settingdefs.Lookup(values, func(key string) string { return map[string]string{"OASA_STORAGE": "/data"}[key] }))
		if err != nil {
			t.Fatal(err)
		}
		app := &server.Server{}
		if err := setupLLM(app, cfg); err != nil {
			t.Fatal(err)
		}
		local := app.LLM.Providers[llm.Local].(*llm.LocalProvider)
		// The whole request gets five minutes more than the answer.
		if local.ContextTokens() != c.tokens || local.Client.Timeout != c.limit+5*time.Minute ||
			local.Client.Transport.(*http.Transport).ResponseHeaderTimeout != c.limit {
			t.Errorf("%+v: %d tokens, %s", c, local.ContextTokens(), local.Client.Timeout)
		}
	}
}

// The programme guide gets its settings while the worker starts. The address
// is refused at once, because it is not public.
func TestRunningWorkerUsesTheGuideAndFormSettings(t *testing.T) {
	storage := t.TempDir()
	prepareDatabase(t, storage,
		`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01T00:00:00Z')`,
		`INSERT INTO go_epg_sources(id,station_id,kind,label,url,config,user_agent,enabled,priority,refresh_seconds,declared,failures,next_due,created_at,updated_at)
			VALUES(1,1,'ics','','http://127.0.0.1:1/guide.ics','{}','',1,100,0,0,9,'2026-01-01T00:00:00Z','x','x')`)
	w := startWorker(t, storage, map[string]string{"OASA_EPG_RETRY_MAX": "15m", "OASA_DEFAULT_SEGMENT_MINUTES": "5", "OASA_DEFAULT_RETENTION_DAYS": "7",
		"OASA_CLIP_FORMAT": "opus", "OASA_TRANSCRIBE_LANGUAGES": "pl"})
	var source map[string]any
	for deadline := time.Now().Add(20 * time.Second); source["failures"] != 10.0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the guide was not fetched: %v", source)
		}
		_, out := w.call(http.MethodGet, "/api/epg/sources?station_id=1", "")
		if list, _ := out["sources"].([]any); len(list) == 1 {
			source = list[0].(map[string]any)
		}
	}
	due, err := time.Parse(time.RFC3339, source["next_due"].(string))
	if wait := time.Until(due); err != nil || wait > 17*time.Minute || wait < 12*time.Minute {
		t.Errorf("the next try is in %s: %v", wait, err)
	}
	_, stations := w.call(http.MethodGet, "/api/stations", "")
	_, clips := w.call(http.MethodGet, "/api/exports/options", "")
	_, transcripts := w.call(http.MethodGet, "/api/transcription/status", "")
	if !reflect.DeepEqual(stations["defaults"], map[string]any{"segment_minutes": 5.0, "retention_days": 7.0}) || clips["default_format"] != "opus" ||
		!reflect.DeepEqual(transcripts["languages"], []any{"pl"}) {
		t.Errorf("%v, %v, %v", stations["defaults"], clips["default_format"], transcripts["languages"])
	}
}

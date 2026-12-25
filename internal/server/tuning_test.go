package server

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/usage"
)

// loginFrom logs in from an address, with the X-Forwarded-For of the request
// when it is not empty.
func loginFrom(h http.Handler, peer, forwarded, identifier, password string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "http://example.test/api/auth/login",
		strings.NewReader(fmt.Sprintf(`{"identifier":%q,"password":%q}`, identifier, password)))
	r.RemoteAddr = peer
	r.Header.Set("Origin", "http://example.test")
	if forwarded != "" {
		r.Header.Set("X-Forwarded-For", forwarded)
	}
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// The cookie and the server end a session at the same time.
func TestSessionLength(t *testing.T) {
	for _, c := range []struct{ set, want time.Duration }{{0, 12 * time.Hour}, {time.Hour, time.Hour}, {720 * time.Hour, 720 * time.Hour}} {
		s, _ := settingsServer(t)
		s.SessionLength = c.set
		before := time.Now()
		w := loginFrom(s, "127.0.0.1:4000", "", "settingsadmin001", "correct-horse-battery")
		cookies := w.Result().Cookies()
		if w.Code != http.StatusOK || len(cookies) != 1 {
			t.Fatalf("login: %d %v", w.Code, cookies)
		}
		cookie := cookies[0]
		expires := s.sessions[cookie.Value].expires
		if cookie.MaxAge != int(c.want/time.Second) || expires.Before(before.Add(c.want)) || expires.After(time.Now().Add(c.want)) {
			t.Errorf("%s: cookie %d s, session until %s", c.set, cookie.MaxAge, expires.Sub(before))
		}
		// A session that ended is refused although the browser still sends it.
		entry := s.sessions[cookie.Value]
		entry.expires = time.Now().Add(-time.Second)
		s.sessions[cookie.Value] = entry
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/auth/me", nil)
		r.AddCookie(cookie)
		ended := httptest.NewRecorder()
		s.ServeHTTP(ended, r)
		if ended.Code != http.StatusUnauthorized {
			t.Errorf("%s: an ended session answers %d", c.set, ended.Code)
		}
	}
}

// Someone who only holds a session must not make it last longer, make links
// last longer or name a proxy; values out of range are refused before the
// password.
func TestLoginLinkAndProxySettingsNeedThePassword(t *testing.T) {
	s, _ := settingsServer(t)
	for key, values := range map[string][2]string{"OASA_SESSION_HOURS": {"720", "721"}, "OASA_SHARE_LINK_HOURS": {"168", "0"},
		"OASA_TRUSTED_PROXIES": {"127.0.0.1", "0.0.0.0/0"}} {
		body := func(value, password string) string {
			return fmt.Sprintf(`{"values":{%q:%q},"password":%q}`, key, value, password)
		}
		if code, _ := adminCallAs(t, s, "viewer", http.MethodPost, "/api/settings", body(values[0], adminPassword)); code != http.StatusForbidden {
			t.Errorf("%s: a viewer saves it: %d", key, code)
		}
		if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", body(values[0], "")); code != http.StatusForbidden {
			t.Errorf("%s: saved without the password: %d", key, code)
		}
		if code, out := adminCall(t, s, http.MethodPost, "/api/settings", body(values[1], "")); code != http.StatusBadRequest || out["setting"] != key {
			t.Errorf("%s=%s: %d %v", key, values[1], code, out)
		}
		if saved, err := storedSettings(t.Context(), s.DB); err != nil || len(saved) != 0 {
			t.Fatalf("%s: stored %v %v", key, saved, err)
		}
	}
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_SESSION_HOURS":"720"},"password":"correct-horse-battery"}`); code != http.StatusOK {
		t.Errorf("with the password: %d %v", code, out)
	}
}

// Only a proxy that is named may say who the visitor is, and only the part of
// X-Forwarded-For that the proxies wrote counts.
func TestForwardedAddressIsBelievedOnlyFromTrustedProxies(t *testing.T) {
	seen := func(trusted, peer string, forwarded ...string) string {
		s := New(nil, "", "", false)
		for _, one := range strings.Fields(trusted) {
			s.TrustedProxies = append(s.TrustedProxies, netip.MustParsePrefix(one))
		}
		r := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
		r.RemoteAddr = peer
		r.Header["X-Forwarded-For"] = forwarded
		s.ServeHTTP(httptest.NewRecorder(), r)
		return clientIP(r)
	}
	for _, c := range []struct {
		name, trusted, peer string
		forwarded           []string
		want                string
	}{
		{"not configured", "", "127.0.0.1:9", []string{"198.51.100.7"}, "127.0.0.1"},
		{"another peer", "127.0.0.1/32", "203.0.113.7:9", []string{"198.51.100.7"}, "203.0.113.7"},
		{"the proxy", "127.0.0.1/32", "127.0.0.1:9", []string{"198.51.100.7"}, "198.51.100.7"},
		{"forged before the real one", "127.0.0.1/32", "127.0.0.1:9", []string{"192.0.2.1, 198.51.100.7"}, "198.51.100.7"},
		{"forged proxy address", "127.0.0.1/32", "127.0.0.1:9", []string{"192.0.2.1, 127.0.0.1, 198.51.100.7"}, "198.51.100.7"},
		{"two proxies", "127.0.0.1/32 10.0.0.0/8", "127.0.0.1:9", []string{"192.0.2.1, 198.51.100.7", "10.1.2.3"}, "198.51.100.7"},
		{"the first proxy is not named", "127.0.0.1/32", "127.0.0.1:9", []string{"198.51.100.7, 10.1.2.3"}, "10.1.2.3"},
		{"no header", "127.0.0.1/32", "127.0.0.1:9", nil, "127.0.0.1"},
		{"not an address", "127.0.0.1/32", "127.0.0.1:9", []string{"198.51.100.7, unknown"}, "127.0.0.1"},
		{"IPv6", "::1/128", "[::1]:9", []string{"2001:db8::7"}, "2001:db8::7"},
	} {
		if got := seen(c.trusted, c.peer, c.forwarded...); got != c.want {
			t.Errorf("%s: counted for %s, want %s", c.name, got, c.want)
		}
	}
}

// With the proxy named, wrong logins count for the visitor who made them; the
// visitor cannot get out of the count with a forged header.
func TestLoginLimitCountsVisitorsBehindATrustedProxy(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		s, _ := settingsServer(t)
		if trusted {
			s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
		}
		for i := range 5 {
			if w := loginFrom(s, "127.0.0.1:4000", fmt.Sprintf("192.0.2.%d, 198.51.100.7", i), fmt.Sprintf("nobody-%d", i), "x"); w.Code != http.StatusUnauthorized {
				t.Fatalf("guess %d: %d", i, w.Code)
			}
		}
		if w := loginFrom(s, "127.0.0.1:4000", "192.0.2.99, 198.51.100.7", "nobody-9", "x"); w.Code != http.StatusTooManyRequests {
			t.Errorf("trusted %v: the stranger may go on: %d", trusted, w.Code)
		}
		want := http.StatusTooManyRequests // as before: one address for everybody
		if trusted {
			want = http.StatusOK
		}
		if w := loginFrom(s, "127.0.0.1:4000", "203.0.113.5", "settingsadmin001", "correct-horse-battery"); w.Code != want {
			t.Errorf("trusted %v: the administrator gets %d, want %d", trusted, w.Code, want)
		}
	}
}

// The hybrid frontend names the visitor itself. A proxy between it and the
// worker adds the frontend's address to X-Forwarded-For, which must not
// replace the visitor's, even when that is inside a trusted range.
func TestFrontendRequestsAreNotRewrittenTwice(t *testing.T) {
	const secret = "test-backend-secret-123456789012345"
	s := New(nil, "", "", false)
	s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("10.0.0.0/8")}
	var request *http.Request
	h, err := BackendHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.ServeHTTP(w, r); request = r }), secret)
	if err != nil {
		t.Fatal(err)
	}
	for visitor, want := range map[string]string{"198.51.100.7": "198.51.100.7", "10.0.0.9": "10.0.0.9", "": "127.0.0.1"} {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Set(backendSecretHeader, secret)
		r.Header.Set("X-Forwarded-For", "203.0.113.200") // the frontend
		if visitor != "" {
			r.Header.Set(clientAddressHeader, visitor)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got := clientIP(request); got != want {
			t.Errorf("visitor %q is counted for %s, want %s", visitor, got, want)
		}
	}
	// The header of the frontend is worth nothing without its secret.
	r := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set(clientAddressHeader, "198.51.100.7")
	s.ServeHTTP(httptest.NewRecorder(), r)
	if got := clientIP(r); got != "127.0.0.1" {
		t.Errorf("a visitor chose the address %s", got)
	}
}

func TestShareLinkLength(t *testing.T) {
	f := destServer(t)
	remaining := func(out map[string]any) time.Duration {
		t.Helper()
		expires, err := time.Parse(time.RFC3339Nano, fmt.Sprint(out["expires_at"]))
		if err != nil {
			t.Fatal(err)
		}
		return time.Until(expires).Round(time.Minute)
	}
	share := func(body string) (int, map[string]any) {
		return f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/share", body)
	}
	for _, c := range []struct {
		set, want time.Duration
		hours     float64
	}{{0, 24 * time.Hour, 24}, {time.Hour, time.Hour, 1}, {168 * time.Hour, 168 * time.Hour, 168}} {
		f.s.ShareLinkLength = c.set
		for body, want := range map[string]time.Duration{`{}`: c.want, `{"ttl_seconds":0}`: c.want, `{"ttl_seconds":7200}`: 2 * time.Hour} {
			if code, out := share(body); code != http.StatusCreated || remaining(out) != want {
				t.Errorf("setting %s, %s: %d %v", c.set, body, code, out)
			}
		}
		for _, body := range []string{``, `{"ttl_seconds":-1}`, `{"ttl_seconds":59}`, `{"ttl_seconds":604801}`, `{"hours":500}`} {
			if code, _ := share(body); code != http.StatusBadRequest {
				t.Errorf("setting %s: %q is accepted: %d", c.set, body, code)
			}
		}
		for _, path := range []string{"/api/exports", "/api/daily-archive"} {
			if _, out := f.call(t, "viewer", http.MethodGet, path, ""); out["share_link_hours"] != c.hours {
				t.Errorf("setting %s: %s tells %v hours", c.set, path, out["share_link_hours"])
			}
		}
		// The bot.
		h := &TelegramCommands{PublicURL: "https://oasa.example", ShareLinkLength: c.set}
		tx, err := f.s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		text, err := h.shareClip(t.Context(), tx, telegram.AcceptedUpdate{UserID: 5, ChatID: 5, Admin: true, Argument: "go-clip1"})
		if err != nil || !strings.HasPrefix(text, fmt.Sprintf("Link valid for %.0f h, ", c.hours)) {
			t.Errorf("setting %s: the bot says %q %v", c.set, text, err)
		}
		var expires string
		if err := tx.QueryRow(`SELECT max(expires_at) FROM share_tokens WHERE created_at=(SELECT max(created_at) FROM share_tokens)`).Scan(&expires); err != nil {
			t.Fatal(err)
		}
		if left := remaining(map[string]any{"expires_at": expires}); left != c.want {
			t.Errorf("setting %s: the bot's link works for %s", c.set, left)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecordingAlertGrace(t *testing.T) {
	s, now := livenessServer(t)
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES
		(1,'One','one','https://invalid.example',5,'2026-01-01'),(2,'Two','two','https://invalid.example',5,'2026-01-01');
		INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(2,'metadata','x');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1),(2,1)`); err != nil {
		t.Fatal(err)
	}
	start := *now
	for _, c := range []struct{ grace, audio, titles time.Duration }{
		{0, 12 * time.Minute, 4 * time.Minute}, {time.Hour, 70 * time.Minute, 62 * time.Minute}, {time.Minute, 11 * time.Minute, 3 * time.Minute}} {
		s.AlertGrace, s.watching, *now = c.grace, nil, start
		livenessByID(t, s)
		for id, threshold := range map[int64]time.Duration{1: c.audio, 2: c.titles} {
			if got := livenessByID(t, s)[id].StaleAfterSeconds; got != int64(threshold/time.Second) {
				t.Errorf("grace %s: station %d is stale after %d s", c.grace, id, got)
			}
			*now = start.Add(threshold)
			if state := livenessByID(t, s)[id].State; state != "waiting" {
				t.Errorf("grace %s: station %d after %s: %s", c.grace, id, threshold, state)
			}
			*now = start.Add(threshold + time.Second)
			if state := livenessByID(t, s)[id].State; state != "stale" {
				t.Errorf("grace %s: station %d after more than %s: %s", c.grace, id, threshold, state)
			}
			*now = start
		}
	}
}

func TestStorageWarningHours(t *testing.T) {
	f := newRetentionFixture(t)
	free := uint64(20 << 30) // 10 GiB above the minimum
	f.s.statfs = func(string) (uint64, uint64, error) { return free, 1000 << 30, nil }
	f.s.MinFree = MinFree{Bytes: 10 << 30}
	// 2 GiB in 12 hours: about 60 hours are left.
	for i := range 12 {
		created := f.now.Add(-time.Duration(i) * time.Hour).Format(time.RFC3339Nano)
		if _, err := f.s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,status,created_at)
			VALUES (1,'s','/x',?,?,3600,?,'completed',?)`, created, created, int64(2<<30)/12, created); err != nil {
			t.Fatal(err)
		}
	}
	if f.s.StorageWarningHours != 72 {
		t.Errorf("the default is %d hours", f.s.StorageWarningHours)
	}
	for hours, want := range map[int]string{72: "warning", 720: "warning", 48: "ok", 0: "ok"} {
		f.s.StorageWarningHours, f.s.storageState = hours, ""
		if status := f.s.StorageStatus(t.Context()); status.State != want || status.WarningHours != hours {
			t.Errorf("%d hours: %s, reported as %d", hours, status.State, status.WarningHours)
		}
	}
	// 0 turns only the projection off, also when nothing is left above the
	// minimum.
	f.s.StorageWarningHours = 0
	free = 10 << 30
	if state := f.s.StorageStatus(t.Context()).State; state != "ok" {
		t.Errorf("at the minimum: %s", state)
	}
	free = 9 << 30
	if state := f.s.StorageStatus(t.Context()).State; state != "low" {
		t.Errorf("below the minimum: %s", state)
	}
}

func TestOffloadCacheKeep(t *testing.T) {
	for _, c := range []struct{ set, keep time.Duration }{{0, time.Hour}, {time.Minute, time.Minute}, {48 * time.Hour, 48 * time.Hour}} {
		f := offloadServer(t, "s3")
		f.s.OffloadCacheKeep = c.set
		id, path := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), bytes.Repeat([]byte("a"), 500), false)
		passOffload(t, f.s)
		if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET local_state='hydrated',local_changed_at=? WHERE segment_id=?`, stamp(*f.now), id); err != nil {
			t.Fatal(err)
		}
		// Copies are also removed while offload is off.
		f.s.Offload = nil
		loaded := *f.now
		for _, step := range []struct {
			after time.Duration
			kept  bool
		}{{c.keep, true}, {c.keep + time.Second, false}} {
			*f.now = loaded.Add(step.after)
			if err := f.s.evictHydrated(t.Context()); err != nil {
				t.Fatal(err)
			}
			if exists(path) != step.kept {
				t.Errorf("setting %s: after %s the copy is there: %v", c.set, step.after, exists(path))
			}
		}
	}
}

func TestOffloadBacklogAlert(t *testing.T) {
	for _, c := range []struct{ set, wait time.Duration }{{0, time.Hour}, {5 * time.Minute, 5 * time.Minute}, {24 * time.Hour, 24 * time.Hour}} {
		f := offloadServer(t, "s3")
		f.s.OffloadBacklog = c.set
		id, _ := addOffloadSegment(t, f.s, time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), []byte("audio"), false)
		if err := f.s.enqueueOffloads(t.Context(), 10); err != nil {
			t.Fatal(err)
		}
		queued := *f.now
		if _, err := f.s.DB.Exec(`UPDATE go_segment_offloads SET created_at=? WHERE segment_id=?`, stamp(queued), id); err != nil {
			t.Fatal(err)
		}
		notifier := &recordedNotifier{}
		for _, step := range []struct {
			after  time.Duration
			state  string
			alerts int
		}{{c.wait, "ok", 0}, {c.wait + time.Second, "backlog", 1}} {
			*f.now = queued.Add(step.after)
			if err := f.s.refreshOffloadStatus(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.s.notifyOffload(t.Context(), notifier)
			if state := f.s.cachedOffloadStatus().State; state != step.state || len(notifier.messages) != step.alerts {
				t.Errorf("setting %s: after %s: %s, alerts %q", c.set, step.after, state, notifier.messages)
			}
		}
	}
}

// alertsOf makes one alert of every kind with the TelegramAlerts kinds and
// returns the first words of those sent, and the server log.
func alertsOf(t *testing.T, kinds []string) (string, string) {
	t.Helper()
	var written bytes.Buffer
	log.SetOutput(&written)
	defer log.SetOutput(os.Stderr)
	ctx, notifier := context.Background(), &recordedNotifier{}

	s, now := livenessServer(t)
	s.TelegramAlerts = kinds
	if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES
		(1,'One','one','https://invalid.example',5,'2026-01-01'),(2,'Two','two','https://invalid.example',5,'2026-01-01');
		INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(2,'metadata','x');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1),(2,1)`); err != nil {
		t.Fatal(err)
	}
	alerted := map[int64]bool{}
	s.checkLiveness(ctx, notifier, alerted)
	*now = now.Add(time.Hour)
	s.checkLiveness(ctx, notifier, alerted)
	s.checkLiveness(ctx, notifier, alerted)

	s.MinFree = MinFree{Bytes: 10 << 30}
	s.statfs = func(string) (uint64, uint64, error) { return 1 << 30, 100 << 30, nil }
	s.checkStorage(ctx, notifier)

	f := backupServer(t, "s3")
	f.s.TelegramAlerts = kinds
	for i := range 2 {
		*f.now = f.now.Add(time.Hour)
		if _, err := f.s.DB.Exec(`UPDATE stations SET description=? WHERE id=1`, i); err != nil {
			t.Fatal(err)
		}
		f.s3.FailNext("PUT", http.StatusForbidden, "AccessDenied")
		if _, err := f.s.BackupNow(ctx, "schedule"); err == nil {
			t.Fatal("the backup did not fail")
		}
		f.s.notifyBackups(ctx, notifier)
	}

	f.s.offloadMem().state.view = offloadStatusView{State: "backlog", Pending: 3}
	f.s.notifyOffload(ctx, notifier)
	f.s.notifyOffload(ctx, notifier)

	f.s.Usage = NewUsageMeter(f.s.DB, usage.Config{})
	if err := f.s.checkCapAlerts(ctx, []capMeter{{ID: "storage", Level: 80, Used: 80, Cap: 100}}, notifier); err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, message := range notifier.messages {
		sent = append(sent, strings.Join(strings.Fields(message)[:2], " "))
	}
	return strings.Join(sent, "; "), written.String()
}

func TestTelegramAlertKinds(t *testing.T) {
	const all = "Recording warning; Title collection; Low storage:; Backup failed:; Offload is; Data and"
	for _, c := range []struct {
		kinds  []string
		sent   string
		logged string
	}{
		{nil, all, ""},
		{[]string{"recording", "titles", "storage", "backup", "offload", "caps"}, all, ""},
		{[]string{"titles", "backup"}, "Title collection; Backup failed:", "recording storage offload caps"},
		{[]string{"recording", "storage", "offload", "caps"}, "Recording warning; Low storage:; Offload is; Data and", "titles backup"},
	} {
		sent, written := alertsOf(t, c.kinds)
		if sent != c.sent {
			t.Errorf("%v: sent %q, want %q", c.kinds, sent, c.sent)
		}
		for _, kind := range []string{"recording", "titles", "storage", "backup", "offload", "caps"} {
			want := 0
			if strings.Contains(c.logged, kind) {
				want = 1
			}
			if n := strings.Count(written, kind+" alert, not sent to Telegram: "); n != want {
				t.Errorf("%v: %d %s alerts in the log, want %d", c.kinds, n, kind, want)
			}
		}
	}
}

// Every command of /help that is open to all users can be kept for admins.
// File downloads and the language model have settings of their own.
func TestEveryOpenCommandCanBeKeptForAdmins(t *testing.T) {
	d, _ := settings.Find("OASA_TELEGRAM_ADMIN_ONLY")
	choices := map[string]bool{}
	for _, choice := range d.Choices {
		choices[choice] = true
	}
	listed := 0
	for _, line := range helpLines {
		commands, description, _ := strings.Cut(line, " - ")
		name := strings.TrimPrefix(strings.Fields(commands)[0], "/")
		open := !strings.Contains(description, "(admin") && name != "help" && name != "get" && name != "summary" && name != "translate" && name != "ask"
		if open {
			listed++
		}
		if choices[name] != open {
			t.Errorf("/%s: open %v, a choice of the setting %v", name, open, choices[name])
		}
	}
	if listed < 15 {
		t.Errorf("only %d open commands found", listed)
	}
}

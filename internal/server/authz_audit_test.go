package server

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/usage"
)

// addViewer stores an approved non-admin user with password and returns it.
func addViewer(t *testing.T, db *sql.DB, identifier, password string) User {
	t.Helper()
	salt := "0123456789abcdef0123456789abcdef"
	hash, err := passwordHash(password, salt)
	if err != nil {
		t.Fatal(err)
	}
	result, err := db.Exec(`INSERT INTO users(identifier,password_hash,salt,role,created_at) VALUES(?,?,?,'viewer','x')`, identifier, hash, salt)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := result.LastInsertId()
	if _, err := db.Exec(`INSERT INTO go_approved_users(user_id) VALUES(?)`, id); err != nil {
		t.Fatal(err)
	}
	return User{ID: id, Identifier: identifier, Role: "viewer"}
}

// rawCall sends a same-origin request with the given session cookie and
// returns the recorder, for tests that need headers.
func rawCall(s *Server, method, path, body, cookie string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://example.test")
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// E1: the admin-only gate for non-GET requests must still let a viewer log
// out and change their own credentials, and nothing else.
func TestViewerCanLogOutAndChangeOwnCredentials(t *testing.T) {
	s, _ := settingsServer(t)
	viewer := addViewer(t, s.DB, "viewer-identity1", "viewer-passphrase-long")
	login := func(password string) *httptest.ResponseRecorder {
		return rawCall(s, http.MethodPost, "/api/auth/login", fmt.Sprintf(`{"identifier":"viewer-identity1","password":%q}`, password), "")
	}
	first := login("viewer-passphrase-long")
	if first.Code != http.StatusOK || len(first.Result().Cookies()) != 1 {
		t.Fatalf("viewer login: %d %s", first.Code, first.Body)
	}
	token := first.Result().Cookies()[0].Value
	if w := rawCall(s, http.MethodPost, "/api/stations", `{}`, token); w.Code != http.StatusForbidden {
		t.Fatalf("a viewer still may not manage stations: %d", w.Code)
	}
	w := rawCall(s, http.MethodPost, "/api/auth/logout", "", token)
	if w.Code != http.StatusOK {
		t.Fatalf("viewer logout: %d %s", w.Code, w.Body)
	}
	cleared := false
	for _, c := range w.Result().Cookies() {
		if c.Name == sessionCookie && c.MaxAge < 0 && c.Value == "" {
			cleared = true
		}
	}
	s.mu.Lock()
	_, stillThere := s.sessions[token]
	s.mu.Unlock()
	if !cleared || stillThere {
		t.Fatalf("logout left the session: cleared=%v session=%v", cleared, stillThere)
	}
	if w := rawCall(s, http.MethodGet, "/api/auth/me", "", token); w.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out session still valid: %d", w.Code)
	}
	second := login("viewer-passphrase-long")
	token = second.Result().Cookies()[0].Value
	// The administrator takes the login back by the identifier, so it stays.
	change := `{"current_password":"viewer-passphrase-long","new_identifier":"viewer-identity2","new_password":"another-passphrase-long"}`
	if w := rawCall(s, http.MethodPost, "/api/auth/credentials", change, token); w.Code != http.StatusForbidden {
		t.Fatalf("viewer identifier change: %d %s", w.Code, w.Body)
	}
	change = strings.Replace(change, "viewer-identity2", "viewer-identity1", 1)
	if w := rawCall(s, http.MethodPost, "/api/auth/credentials", change, token); w.Code != http.StatusOK {
		t.Fatalf("viewer credential change: %d %s", w.Code, w.Body)
	}
	var identifier, role string
	if err := s.DB.QueryRow(`SELECT identifier,role FROM users WHERE id=?`, viewer.ID).Scan(&identifier, &role); err != nil ||
		identifier != "viewer-identity1" || role != "viewer" {
		t.Fatalf("stored user: %s %s %v", identifier, role, err)
	}
	if w := login("viewer-passphrase-long"); w.Code != http.StatusUnauthorized {
		t.Fatalf("old password still works: %d", w.Code)
	}
}

// E2: every password check behind a protected change counts failures and
// locks after five in a minute, and none of them touches last_login.
func TestProtectedChangesUseConfirmPasswordSemantics(t *testing.T) {
	lastLogin := func(t *testing.T, s *Server) sql.NullString {
		t.Helper()
		var value sql.NullString
		if err := s.DB.QueryRow(`SELECT last_login FROM users WHERE id=?`, s.sessions["admin"].user.ID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	t.Run("settings", func(t *testing.T) {
		s, _ := settingsServer(t)
		body := func(password string) string {
			return fmt.Sprintf(`{"values":{"OASA_RETENTION_DELETE":"true"},"password":%q}`, password)
		}
		for i := 0; i < 5; i++ {
			if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", body("wrong")); code != http.StatusForbidden {
				t.Fatalf("attempt %d: %d", i, code)
			}
		}
		w := rawCall(s, http.MethodPost, "/api/settings", body("correct-horse-battery"), "admin")
		if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
			t.Fatalf("after five failures: %d %s retry-after=%q", w.Code, w.Body, w.Header().Get("Retry-After"))
		}
		if lastLogin(t, s).Valid {
			t.Fatal("a settings password check changed last_login")
		}
		fresh, _ := settingsServer(t)
		if code, out := adminCall(t, fresh, http.MethodPost, "/api/settings", body("correct-horse-battery")); code != http.StatusOK {
			t.Fatalf("right password: %d %v", code, out)
		}
		if lastLogin(t, fresh).Valid {
			t.Fatal("a successful confirmation changed last_login")
		}
	})
	t.Run("caps", func(t *testing.T) {
		f := destServer(t)
		f.s.Usage = usageMeterAt(f.s.DB, usage.Defaults(), f.now)
		body := func(password string) string {
			return fmt.Sprintf(`{"settings":{"OASA_STORAGE_CAP_ACTION":"delete-oldest"},"password":%q}`, password)
		}
		for i := 0; i < 5; i++ {
			if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", body("wrong")); code != http.StatusForbidden {
				t.Fatalf("attempt %d: %d", i, code)
			}
		}
		if code, _ := f.call(t, "admin", http.MethodPost, "/api/usage/caps", body(adminPassword)); code != http.StatusTooManyRequests {
			t.Fatalf("after five failures: %d", code)
		}
		if lastLogin(t, f.s).Valid {
			t.Fatal("a caps password check changed last_login")
		}
	})
	t.Run("credentials", func(t *testing.T) {
		s, _ := settingsServer(t)
		body := func(password string) string {
			return fmt.Sprintf(`{"current_password":%q,"new_identifier":"settingsadmin002","new_password":"another-passphrase-long"}`, password)
		}
		for i := 0; i < 5; i++ {
			if code, _ := adminCall(t, s, http.MethodPost, "/api/auth/credentials", body("wrong")); code != http.StatusUnauthorized {
				t.Fatalf("attempt %d: %d", i, code)
			}
		}
		if code, _ := adminCall(t, s, http.MethodPost, "/api/auth/credentials", body("correct-horse-battery")); code != http.StatusTooManyRequests {
			t.Fatalf("after five failures the right password must wait: %d", code)
		}
		var identifier string
		s.DB.QueryRow(`SELECT identifier FROM users WHERE id=?`, s.sessions["admin"].user.ID).Scan(&identifier)
		if identifier != "settingsadmin001" {
			t.Fatalf("credentials changed while locked: %s", identifier)
		}
		if lastLogin(t, s).Valid {
			t.Fatal("a credential check changed last_login")
		}
	})
}

// E4: the uploads list keeps remote keys and error messages for admins,
// like /api/destinations and /api/uploads/overview.
func TestUploadsListHidesDetailsFromViewers(t *testing.T) {
	f := destServer(t)
	if _, err := f.s.DB.Exec(`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,remote_key,path,status,error,created_at,updated_at)
		VALUES('up1','s3','export','go-clip1',1,'oasa/clips/radio/secret-key.mp3','/data/clip.mp3','failed','bucket.internal.example: access denied','2026-03-01T11:00:00Z','2026-03-01T11:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	code, out := f.call(t, "admin", http.MethodGet, "/api/uploads", "")
	text := fmt.Sprint(out["uploads"])
	if code != http.StatusOK || !strings.Contains(text, "secret-key") || !strings.Contains(text, "access denied") {
		t.Fatalf("admin uploads: %d %v", code, out)
	}
	code, out = f.call(t, "viewer", http.MethodGet, "/api/uploads", "")
	text = fmt.Sprint(out["uploads"])
	if code != http.StatusOK || strings.Contains(text, "secret-key") || strings.Contains(text, "access denied") || strings.Contains(text, "internal.example") {
		t.Fatalf("viewer uploads leak details: %d %v", code, out)
	}
	if !strings.Contains(text, "failed") || !strings.Contains(text, "s3") || !strings.Contains(text, "up1") {
		t.Fatalf("viewer uploads lost the public fields: %v", out)
	}
}

// E6: with OASA_RETENTION_DELETE, turning retention on or shortening the
// retention period needs the current password; turning it off, keeping it,
// or lengthening it does not. Without OASA_RETENTION_DELETE nothing changes
// (TestRetentionPolicyThroughStationSettings).
func TestRetentionChangesNeedPasswordWhenDeletionIsEnabled(t *testing.T) {
	f := newRetentionFixture(t)
	if err := Bootstrap(context.Background(), f.s.DB, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := f.s.DB.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role); err != nil {
		t.Fatal(err)
	}
	f.s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	f.s.RetentionDelete = true
	base := func(days int, retention, password string) string {
		body := fmt.Sprintf(`{"name":"Local","slug":"local","stream_url":"http://127.0.0.1/stream","description":"","mode":"bypass","transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":false,"retention_days":%d`, days)
		if retention != "" {
			body += `,"retention_enabled":` + retention
		}
		if password != "" {
			body += fmt.Sprintf(`,"password":%q`, password)
		}
		return body + "}"
	}
	enabled := func() int { return rows(t, f, "SELECT count(*) FROM go_retention_policies WHERE station_id=1") }
	post := func(path, body string) (int, map[string]any) {
		return roleCall(t, f.s, "admin", http.MethodPost, path, body)
	}
	for name, body := range map[string]string{"no password": base(30, "true", ""), "wrong password": base(30, "true", "wrong")} {
		if code, out := post("/api/stations/1/settings", body); code != http.StatusForbidden || enabled() != 0 {
			t.Fatalf("enable with %s: %d %v", name, code, out)
		}
	}
	if code, out := post("/api/stations/1/settings", base(30, "true", adminPassword)); code != http.StatusOK || enabled() != 1 {
		t.Fatalf("enable with the password: %d %v", code, out)
	}
	if code, _ := post("/api/stations/1/settings", base(30, "", "")); code != http.StatusOK {
		t.Fatalf("saving unchanged retention needs no password: %d", code)
	}
	if code, _ := post("/api/stations/1/settings", base(60, "true", "")); code != http.StatusOK {
		t.Fatalf("lengthening needs no password: %d", code)
	}
	if code, out := post("/api/stations/1/settings", base(7, "", "")); code != http.StatusForbidden ||
		out["detail"] != "Enter your current password to shorten the retention period" {
		t.Fatalf("shortening without the password: %d %v", code, out)
	}
	if days := rows(t, f, "SELECT retention_days FROM stations WHERE id=1"); days != 60 {
		t.Fatalf("retention_days changed without the password: %d", days)
	}
	if code, _ := post("/api/stations/1/settings", base(7, "", adminPassword)); code != http.StatusOK ||
		rows(t, f, "SELECT retention_days FROM stations WHERE id=1") != 7 {
		t.Fatalf("shortening with the password: %d", code)
	}
	if code, _ := post("/api/stations/1/settings", base(3, "false", "")); code != http.StatusOK || enabled() != 0 {
		t.Fatalf("turning retention off never needs a password: %d", code)
	}
	if code, _ := post("/api/stations/1/settings", base(1, "", "")); code != http.StatusOK {
		t.Fatalf("shortening while retention is off needs no password: %d", code)
	}
	created := strings.Replace(base(30, "true", ""), `"local"`, `"second"`, 1)
	if code, _ := post("/api/stations", created); code != http.StatusForbidden || rows(t, f, "SELECT count(*) FROM stations WHERE slug='second'") != 0 {
		t.Fatalf("create with retention without the password: %d", code)
	}
	created = strings.Replace(base(30, "true", adminPassword), `"local"`, `"second"`, 1)
	if code, out := post("/api/stations", created); code != http.StatusCreated {
		t.Fatalf("create with retention and the password: %d %v", code, out)
	}
	created = strings.Replace(base(30, "", ""), `"local"`, `"third"`, 1)
	if code, _ := post("/api/stations", created); code != http.StatusCreated {
		t.Fatalf("create without retention needs no password: %d", code)
	}
}

// E7: lowering OASA_STORAGE_CAP through the settings page while the cap
// deletes the oldest recordings needs the password, as through the caps form.
func TestSettingsStorageCapLoweringIsProtected(t *testing.T) {
	s, _ := settingsServer(t)
	if code, out := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP":"50GiB","OASA_STORAGE_CAP_ACTION":"stop"}}`); code != http.StatusOK {
		t.Fatalf("cap with stop: %d %v", code, out)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP":"10GiB"}}`); code != http.StatusOK {
		t.Fatalf("lowering a cap that stops: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP_ACTION":"delete-oldest"}}`); code != http.StatusForbidden {
		t.Fatalf("delete-oldest without the password: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP_ACTION":"delete-oldest"},"password":"correct-horse-battery"}`); code != http.StatusOK {
		t.Fatalf("delete-oldest with the password: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP":"5GiB"}}`); code != http.StatusForbidden {
		t.Fatalf("lowering a deleting cap without the password: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP":"20GiB"}}`); code != http.StatusOK {
		t.Fatalf("raising a deleting cap: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"values":{"OASA_STORAGE_CAP":"5GiB"},"password":"correct-horse-battery"}`); code != http.StatusOK {
		t.Fatalf("lowering a deleting cap with the password: %d", code)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/settings", `{"reset":["OASA_STORAGE_CAP"]}`); code != http.StatusOK {
		t.Fatalf("removing the cap deletes nothing: %d", code)
	}
}

// GET /api/daily-archive and GET /api/archiveorg/jobs follow the rule of
// GET /api/destinations and GET /api/uploads: the destination labels
// (bucket and host names) and upload errors are for admins.
func TestDailyArchiveAndArchiveJobsHideDetailsFromViewers(t *testing.T) {
	f := destServer(t)
	for _, q := range []string{
		`INSERT INTO go_daily_archive_days(station_id,day,status,error,update_error,created_at,updated_at)
			VALUES(1,'2026-03-01','failed','day.internal.example: refused','update.internal.example: refused','x','x')`,
		`INSERT INTO go_daily_archive_parts(station_id,day,part,window_start,window_end,status,error,created_at,updated_at)
			VALUES(1,'2026-03-01','h00','x','x','failed','part.internal.example: refused','x','x')`,
		`INSERT INTO go_daily_archive_metadata(station_id,day,item_id,status,error,updated_at)
			VALUES(1,'2026-03-01','item','failed','metadata.internal.example: refused','x')`,
		`INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,title,description,status,error,created_at,updated_at)
			VALUES('f1',1,'2026-03-01','audio','','radio-2026-03-01.flac','radio-2026-03-01.flac','aa',1,'t','d','failed','file.internal.example: refused','x','x')`,
		`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,remote_key,path,status,error,created_at,updated_at)
			VALUES('up1','s3','daily','f1',1,'2026-03-01','private-prefix/k','/p','failed','copy.internal.example: access denied','x','x')`,
		`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,error,created_at,updated_at)
			VALUES('job1','go-clip1','item','clip.mp3','t','d','failed','job.internal.example: denied','x','x')`,
	} {
		if _, err := f.s.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	label := fmt.Sprint(f.s.destinationState("s3")["label"])
	if len(label) < 5 {
		t.Fatalf("no destination label: %q", label)
	}
	for path, details := range map[string][]string{
		"/api/daily-archive": {label, "copy.internal.example", "file.internal.example", "day.internal.example", "update.internal.example",
			"part.internal.example", "metadata.internal.example"},
		"/api/archiveorg/jobs":  {"job.internal.example"},
		"/api/uploads/overview": {label, "file.internal.example", "copy.internal.example", "job.internal.example", "private-prefix"},
	} {
		code, out := f.call(t, "admin", http.MethodGet, path, "")
		text := fmt.Sprint(out)
		for _, detail := range details {
			if code != http.StatusOK || !strings.Contains(text, detail) {
				t.Errorf("admin %s lost %q: %d", path, detail, code)
			}
		}
		code, out = f.call(t, "viewer", http.MethodGet, path, "")
		text = fmt.Sprint(out)
		if code != http.StatusOK || !strings.Contains(text, "failed") {
			t.Errorf("viewer %s lost the public fields: %d %v", path, code, out)
		}
		for _, detail := range details {
			if strings.Contains(text, detail) {
				t.Errorf("viewer %s shows %q", path, detail)
			}
		}
	}
}

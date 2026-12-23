package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDailyFileShareAPI(t *testing.T) {
	root := t.TempDir()
	db, err := OpenDatabase(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exports := filepath.Join(root, "exports")
	dir := filepath.Join(exports, "daily", "test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "test-20260301-notes.txt")
	if err := os.WriteFile(notes, []byte("TRACKS"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://radio.example/live','x');
		INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','failed','x','x');
		INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
		VALUES('day-notes',1,'2026-03-01','notes','test-20260301-notes.txt',?,'',6,'local','x','x'),
		('day-gone',1,'2026-03-01','audio','test-20260301.flac',?,'',6,'removed','x','x')`, notes, filepath.Join(dir, "test-20260301.flac")); err != nil {
		t.Fatal(err)
	}
	s := New(db, filepath.Join(root, "recordings"), exports, false)
	now := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	post := func(id, cookie, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/daily-archive/files/"+id+"/share", strings.NewReader(body))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	const valid = `{"ttl_seconds":86400}`
	for name, c := range map[string]struct {
		id, cookie, origin, body string
		want                     int
	}{
		"no session":   {"day-notes", "", "http://example.test", valid, http.StatusUnauthorized},
		"viewer":       {"day-notes", "viewer", "http://example.test", valid, http.StatusForbidden},
		"cross origin": {"day-notes", "admin", "http://evil.example", valid, http.StatusForbidden},
		"short ttl":    {"day-notes", "admin", "http://example.test", `{"ttl_seconds":59}`, http.StatusBadRequest},
		"long ttl":     {"day-notes", "admin", "http://example.test", `{"ttl_seconds":604801}`, http.StatusBadRequest},
		"removed":      {"day-gone", "admin", "http://example.test", valid, http.StatusNotFound},
		"unknown":      {"day-none", "admin", "http://example.test", valid, http.StatusNotFound},
	} {
		if w := post(c.id, c.cookie, c.origin, c.body); w.Code != c.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	w := post("day-notes", "admin", "http://example.test", valid)
	var share struct {
		ID, Path, ExpiresAt string
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &share) != nil || !shareTokenPattern.MatchString(strings.TrimPrefix(share.Path, "/share/")) {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest(http.MethodGet, "http://example.test"+share.Path, nil)
	got := httptest.NewRecorder()
	s.ServeHTTP(got, r)
	if got.Code != http.StatusOK || got.Body.String() != "TRACKS" {
		t.Fatalf("shared download: %d %q", got.Code, got.Body)
	}
	// A second link, to the removed file.
	if _, err := db.Exec(`INSERT INTO go_daily_share_tokens(id,token_hash,daily_file_id,expires_at,created_at)
		VALUES('gone','hash-gone','day-gone','2999-01-01T00:00:00Z','x')`); err != nil {
		t.Fatal(err)
	}
	// Re-rendering the day replaces its file rows, which removes their links.
	if _, err := db.Exec(`DELETE FROM go_daily_archive_files WHERE station_id=1 AND day='2026-03-01'`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM go_daily_share_tokens`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("tokens after re-render: %d %v", count, err)
	}
	// dailyPass prunes links that expired more than a day ago.
	if _, err := db.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
		VALUES('day-notes',1,'2026-03-01','notes','test-20260301-notes.txt',?,'',6,'local','x','x');
		INSERT INTO go_daily_share_tokens(id,token_hash,daily_file_id,expires_at,created_at) VALUES
		('old','h1','day-notes',?,'x'),('recent','h2','day-notes',?,'x')`, notes,
		now.Add(-25*time.Hour).Format(time.RFC3339Nano), now.Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	rows, err := db.Query(`SELECT id FROM go_daily_share_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	if strings.Join(ids, ",") != "recent" {
		t.Fatalf("after pruning: %v", ids)
	}
}

// Admins can list the unexpired share links, whichever interface made them,
// and revoke them; the list never holds the tokens.
func TestAdminsListAndRevokeShareLinks(t *testing.T) {
	f := destServer(t)
	uiCheckExec(t, f.s.DB, `INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','verified','x','x')`)
	uiCheckExec(t, f.s.DB, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,title,description,status,created_at,updated_at)
		VALUES('f1',1,'2026-03-01','audio','','radio-2026-03-01.flac','radio-2026-03-01.flac','aa',1,'t','d','local','x','x')`)
	code, made := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/share", `{"ttl_seconds":86400}`)
	if code != http.StatusCreated {
		t.Fatalf("share: %d %v", code, made)
	}
	web, webToken := fmt.Sprint(made["id"]), strings.TrimPrefix(fmt.Sprint(made["path"]), "/share/")
	// The bot makes links with insertShare and never shows their ID.
	bot, botToken, _, err := insertShare(t.Context(), f.s.DB, "go_daily_share_tokens", "f1", 24*time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	old, _, _, err := insertShare(t.Context(), f.s.DB, "share_tokens", "go-clip1", time.Minute, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	code, out := f.call(t, "admin", http.MethodGet, "/api/shares", "")
	text := fmt.Sprint(out)
	if code != http.StatusOK || !strings.Contains(text, web) || !strings.Contains(text, bot) {
		t.Errorf("active share links cannot be listed: %d %v", code, out)
	}
	if strings.Contains(text, webToken) || strings.Contains(text, botToken) || strings.Contains(text, old) {
		t.Errorf("the list holds a token or an expired link: %v", out)
	}
	if code, _ := f.call(t, "viewer", http.MethodGet, "/api/shares", ""); code != http.StatusForbidden {
		t.Errorf("viewer lists share links: %d", code)
	}
	if code, _ := f.call(t, "admin", http.MethodDelete, "/api/shares/"+bot, ""); code != http.StatusOK {
		t.Errorf("revoke: %d", code)
	}
	if _, out := f.call(t, "admin", http.MethodGet, "/api/shares", ""); strings.Contains(fmt.Sprint(out), bot) {
		t.Errorf("a revoked link is still listed: %v", out)
	}
}

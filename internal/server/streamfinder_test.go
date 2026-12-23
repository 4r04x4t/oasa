package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
)

func TestStreamFinderEndpoint(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	post := func(cookie, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/stream-finder", strings.NewReader(body))
		r.Header.Set("Origin", "http://example.test")
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, _ := post("admin", `{"query":"Test FM"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("disabled finder: %d", code)
	}
	s.StreamFinder = streamfind.NewFinder(streamfind.NewFetcher(false), "ffprobe", nil)
	if code, _ := post("viewer", `{"query":"Test FM"}`); code != http.StatusForbidden {
		t.Fatalf("viewer allowed to search: %d", code)
	}
	for _, body := range []string{`{}`, `{"query":"a","page_url":"https://x.example"}`, `{"query":"x","extra":1}`} {
		if code, _ := post("admin", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	if code, _ := post("admin", `{"page_url":"ftp://x.example/"}`); code != http.StatusBadRequest {
		t.Errorf("ftp page accepted: %d", code)
	}
	if code, out := post("admin", `{"page_url":"http://127.0.0.1:9/"}`); code != http.StatusBadRequest || !strings.Contains(out["detail"].(string), "private network") {
		t.Errorf("private page: %d %v", code, out)
	}
	// With no directories configured, the manual links are still offered.
	code, out := post("admin", `{"query":"Test FM"}`)
	if code != http.StatusOK || len(out["links"].([]any)) != 2 || len(out["candidates"].([]any)) != 0 {
		t.Errorf("no directories: %d %v", code, out)
	}
	for _, body := range []string{`{"query":"Test FM","offset":-1}`, `{"query":"Test FM","offset":99999}`} {
		if code, _ := post("admin", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	if code, _ := post("admin", `{"query":"Test FM","offset":16,"hint_url":"https://test.example/"}`); code != http.StatusOK {
		t.Errorf("offset and hint: %d", code)
	}
	// A second search waits for the running one, up to finderWait.
	defer func(old time.Duration) { finderWait = old }(finderWait)
	finderWait = 100 * time.Millisecond
	s.finderBusy.Store(true)
	if code, _ := post("admin", `{"query":"Test FM"}`); code != http.StatusTooManyRequests {
		t.Errorf("concurrent search allowed: %d", code)
	}
	finderWait = 5 * time.Second
	time.AfterFunc(300*time.Millisecond, func() { s.finderBusy.Store(false) })
	if code, _ := post("admin", `{"query":"Test FM"}`); code != http.StatusOK {
		t.Errorf("waiting search did not run after the first finished: %d", code)
	}
}

// The title connection stores the titles of Ogg comments, HLS playlists and
// HLS ID3 tags too, so the finder must not say that they are not recorded.
func TestStreamFinderTextsSayThatOggAndHLSTitlesAreAvailable(t *testing.T) {
	script, err := webFiles.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{streamfind.MetadataOgg, streamfind.MetadataHLSDateRange, streamfind.MetadataHLSID3} {
		if !strings.Contains(string(script), `case "`+kind+`": return t("Track titles: yes, in `) {
			t.Errorf("%s titles are not shown as available", kind)
		}
	}
}

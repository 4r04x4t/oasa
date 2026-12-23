package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCreateStationRequiresAdminAndValidSettings(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	body := `{"name":"Local","slug":"local","stream_url":"http://127.0.0.1:8000/stream","description":"","mode":"bypass","transcode_codec":"opus","bitrate":"96k","segment_minutes":5,"auto_start":false,"retention_days":30}`
	request := func(token, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://example.test/api/stations", strings.NewReader(payload))
		req.Header.Set("Origin", "http://example.test")
		if token != "" {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	if w := request("", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous creation=%d", w.Code)
	}
	if w := request("viewer", body); w.Code != http.StatusForbidden {
		t.Fatalf("viewer creation=%d", w.Code)
	}
	for _, invalid := range []struct {
		payload string
		want    string
	}{
		{strings.Replace(body, `"local"`, `"../outside"`, 1), "Invalid station identifier"},
		{strings.Replace(body, "http://127.0.0.1:8000/stream", "http://user:password@localhost/stream", 1), "Invalid stream address"},
		{strings.Replace(body, `"segment_minutes":5`, `"segment_minutes":0`, 1), "Invalid segment length: 1 to 60 minutes"},
		{strings.Replace(body, `"transcode_codec":"opus"`, `"transcode_codec":"unknown"`, 1), "Invalid encoding settings"},
		{strings.Replace(body, `"Local"`, `""`, 1), "Invalid station name"},
		{strings.Replace(body, `"bypass"`, `"other"`, 1), "Invalid recording mode"},
		{strings.Replace(body, `"retention_days":30`, `"retention_days":-1`, 1), "Invalid retention period"},
	} {
		w := request("admin", invalid.payload)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), invalid.want) {
			t.Fatalf("invalid station (%s): code=%d body=%s", invalid.want, w.Code, w.Body)
		}
	}
	minimalBypass := `{"name":"Bypass Minimal","slug":"bypass-minimal","stream_url":"http://127.0.0.1:8000/stream","mode":"bypass","segment_minutes":5}`
	if w := request("admin", minimalBypass); w.Code != http.StatusCreated {
		t.Fatalf("minimal bypass creation=%d %s", w.Code, w.Body)
	}
	var codec, bitrate string
	var retention int
	if err := db.QueryRow("SELECT transcode_codec,bitrate,retention_days FROM stations WHERE slug='bypass-minimal'").Scan(&codec, &bitrate, &retention); err != nil ||
		codec != "mp3" || bitrate != "192k" || retention != 30 {
		t.Fatalf("minimal bypass defaults=%s/%s/%d err=%v", codec, bitrate, retention, err)
	}
	flac := strings.NewReplacer(`"local"`, `"flac"`, `"bypass"`, `"transcode"`, `"transcode_codec":"opus"`, `"transcode_codec":"flac"`).Replace(body)
	if w := request("admin", flac); w.Code != http.StatusCreated {
		t.Fatalf("FLAC station=%d %s", w.Code, w.Body)
	}
	var mode string
	if err := db.QueryRow("SELECT mode,transcode_codec FROM stations WHERE slug='flac'").Scan(&mode, &codec); err != nil || mode != "transcode" || codec != "flac" {
		t.Fatalf("FLAC station saved as %s/%s err=%v", mode, codec, err)
	}
	if w := request("admin", body); w.Code != http.StatusCreated {
		t.Fatalf("valid station=%d %s", w.Code, w.Body)
	}
	if w := request("admin", body); w.Code != http.StatusConflict {
		t.Fatalf("duplicate slug=%d", w.Code)
	}
	var count, autoStart, recording int
	if err := db.QueryRow("SELECT count(*),auto_start,is_recording FROM stations WHERE slug='local'").Scan(&count, &autoStart, &recording); err != nil ||
		count != 1 || autoStart != 0 || recording != 0 {
		t.Fatalf("station count=%d autostart=%d recording=%d err=%v", count, autoStart, recording, err)
	}
}

package server

import (
	"net/http"
	"testing"
)

// An extra stream's folder name (slug) can be chosen; it is validated and
// must be unique among stations and streams. Without one it is derived.
func TestExtraStreamChosenSlug(t *testing.T) {
	s := streamTestServer(t)
	s.Recorders = &fakeRecorder{}
	code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams",
		`{"label":"FLAC","stream_url":"https://radio.example/flac","slug":"danubius-flac"}`)
	if code != http.StatusCreated || out["slug"] != "danubius-flac" {
		t.Fatalf("chosen slug: %d %v", code, out)
	}
	var slug string
	if err := s.DB.QueryRow(`SELECT slug FROM stations WHERE id=?`, int64(out["id"].(float64))).Scan(&slug); err != nil || slug != "danubius-flac" {
		t.Fatalf("stored slug %q: %v", slug, err)
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{`{"label":"Other","stream_url":"https://radio.example/o","slug":"danubius-flac"}`, http.StatusConflict}, // taken by a stream
		{`{"label":"Other","stream_url":"https://radio.example/o","slug":"radio"}`, http.StatusConflict},         // taken by the station
		{`{"label":"Other","stream_url":"https://radio.example/o","slug":"../x"}`, http.StatusBadRequest},
		{`{"label":"Other","stream_url":"https://radio.example/o","slug":"-x"}`, http.StatusBadRequest},
		{`{"label":"Other","stream_url":"https://radio.example/o","slug":"a b"}`, http.StatusBadRequest},
	} {
		if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", c.body); code != c.want {
			t.Errorf("%s: %d %v, want %d", c.body, code, out, c.want)
		}
	}
	code, out = adminCall(t, s, http.MethodPost, "/api/stations/1/streams",
		`{"label":"AAC 64k","stream_url":"https://radio.example/aac64","slug":""}`)
	if code != http.StatusCreated || out["slug"] != "radio-aac-64k" {
		t.Fatalf("derived slug: %d %v", code, out)
	}
}

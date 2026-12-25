package server

import (
	"encoding/json"
	"net/http"
	"strings"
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

// A label is display text: it may have the parentheses that the stream finder
// writes for HE-AAC, and accents. A refused label is named in the message.
func TestExtraStreamLabels(t *testing.T) {
	s := streamTestServer(t)
	s.Recorders = &fakeRecorder{}
	const refused = "Invalid stream label: use 1 to 40 letters, digits, spaces or . _ ( ) + / - and start with a letter or digit"
	const nameless = "No folder name can be made from this label; enter one in the folder name field"
	for _, c := range []struct{ label, slug, want, detail string }{
		{"AAC (HE-AAC) 64k", "", "radio-aac-he-aac-64k", ""},
		{"AAC (HE-AACv2) 48k", "", "radio-aac-he-aacv2-48k", ""},
		{"Tartalék szerver", "", "radio-tartal-k-szerver", ""},
		{"Резерв", "radio-reserve", "radio-reserve", ""},
		{"Резерв", "", "", nameless},
		{"", "", "", refused},
		{"(AAC)", "", "", refused},
		{"AAC <b>", "", "", refused},
		{"AAC\n64k", "", "", refused},
		{strings.Repeat("a", 41), "", "", refused},
	} {
		body, _ := json.Marshal(map[string]string{"label": c.label, "slug": c.slug, "stream_url": "https://radio.example/x"})
		code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", string(body))
		if c.detail != "" {
			if code != http.StatusBadRequest || out["detail"] != c.detail {
				t.Errorf("label %q: %d %v, want %q", c.label, code, out, c.detail)
			}
			continue
		}
		if code != http.StatusCreated || out["slug"] != c.want {
			t.Errorf("label %q: %d %v, want folder %q", c.label, code, out, c.want)
		}
	}
}

// Different labels can give the same folder name; the message then points to
// the folder name field instead of a label that does not exist.
func TestExtraStreamLabelsWithTheSameFolderName(t *testing.T) {
	s := streamTestServer(t)
	s.Recorders = &fakeRecorder{}
	const taken = "The folder name made from this label is already in use; enter another one in the folder name field"
	for _, c := range []struct {
		label, slug string
		want        int
		detail      string
	}{
		{"Канал 64k", "", http.StatusCreated, ""},
		{"Резерв 64k", "", http.StatusConflict, taken},
		{"Канал 64k", "", http.StatusConflict, "A stream with this label already exists"},
		{"Резерв 64k", "radio-64k", http.StatusConflict, "A station or stream with this folder name already exists"},
		{"Резерв 64k", "radio-reserve", http.StatusCreated, ""},
	} {
		body, _ := json.Marshal(map[string]string{"label": c.label, "slug": c.slug, "stream_url": "https://radio.example/x"})
		code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", string(body))
		if code != c.want || c.detail != "" && out["detail"] != c.detail {
			t.Errorf("label %q, folder %q: %d %v, want %d %q", c.label, c.slug, code, out, c.want, c.detail)
		}
	}
}

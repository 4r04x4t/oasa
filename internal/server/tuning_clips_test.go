package server

import (
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/transcribe"
)

// Every user gets the values that the forms start with.
func TestFormDefaultsAreServed(t *testing.T) {
	s, _ := epgServer(t)
	read := func(path, name string) any {
		t.Helper()
		code, out := epgCall(t, s, "viewer", http.MethodGet, path, "")
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", path, code, out)
		}
		return out[name]
	}
	check := func(segment, retention float64, format string, languages ...any) {
		t.Helper()
		if got := read("/api/stations", "defaults"); !reflect.DeepEqual(got, map[string]any{"segment_minutes": segment, "retention_days": retention}) {
			t.Errorf("station form: %v", got)
		}
		if got := read("/api/exports/options", "default_format"); got != format {
			t.Errorf("clip form: %v", got)
		}
		if got := read("/api/transcription/status", "languages"); !reflect.DeepEqual(got, languages) {
			t.Errorf("transcript forms: %v", got)
		}
	}
	check(30, 30, "mp3", "hu", "en", "de")
	s.DefaultSegmentMinutes, s.DefaultRetentionDays, s.ClipFormat, s.TranscribeLanguages = 5, 365, "copy", []string{"pl", "sk"}
	check(5, 365, "copy", "pl", "sk")
}

// clipFormatFixture has recordings of station 1 in AAC, of station 2 in two formats
// and of station 3 in one that cannot be cut without re-encoding.
func clipFormatFixture(t *testing.T) *clipTestEnv {
	env := newClipTestEnv(t)
	for i := range 2 {
		start := clipBase.Add(time.Duration(i) * 5 * time.Second)
		env.addSegment(t, 1, filepath.Join(env.rec, fmt.Sprintf("a%d.aac", i)), start, 5*time.Second)
		env.addSegment(t, 2, filepath.Join(env.rec, []string{"b.mp3", "b.aac"}[i]), start, 5*time.Second)
		env.addSegment(t, 3, filepath.Join(env.rec, fmt.Sprintf("c%d.wav", i)), start, 5*time.Second)
	}
	return env
}

// queued returns the format and bit rate of the only clip and removes it.
func (env *clipTestEnv) queued(t *testing.T) string {
	t.Helper()
	var format, bitrate, filename string
	if err := env.db.QueryRow(`SELECT format,bitrate,output_filename FROM export_jobs`).Scan(&format, &bitrate, &filename); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(`DELETE FROM go_export_options; DELETE FROM export_jobs`); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(format + " " + bitrate + " " + filepath.Ext(filename))
}

// A clip that names no format has that of the setting, MP3 where the original
// cannot be used; a named format is always kept.
func TestClipFormatSetting(t *testing.T) {
	env := clipFormatFixture(t)
	h := &TelegramCommands{Exports: env.exports}
	bot := func(argument string) string {
		t.Helper()
		tx, err := env.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		reply, err := h.queueClip(t.Context(), tx, argument)
		if err != nil || !strings.HasPrefix(reply, "The clip has been queued") {
			t.Fatalf("%s: %q %v", argument, reply, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return env.queued(t)
	}
	const mp3 = "mp3 192k .mp3"
	for _, c := range []struct {
		set  string
		want [3]string // by station
	}{
		{"", [3]string{mp3, mp3, mp3}},
		{"mp3", [3]string{mp3, mp3, mp3}},
		{"opus", [3]string{"opus 96k .opus", "opus 96k .opus", "opus 96k .opus"}},
		{"flac", [3]string{"flac  .flac", "flac  .flac", "flac  .flac"}},
		{"copy", [3]string{"copy  .aac", mp3, mp3}},
	} {
		env.s.ClipFormat, h.ClipFormat = c.set, c.set
		for i, want := range c.want {
			station := i + 1
			if w := env.call(http.MethodPost, "/api/exports/slice", clipBody(station, 2*time.Second, 8*time.Second, ""), "admin"); w.Code != http.StatusAccepted ||
				!strings.Contains(w.Body.String(), `"format":"`+strings.Fields(want)[0]+`"`) {
				t.Fatalf("setting %q, station %d: %d %s", c.set, station, w.Code, w.Body)
			}
			if got := env.queued(t); got != want {
				t.Errorf("setting %q, station %d: the page gets %q, want %q", c.set, station, got, want)
			}
			if got := bot(fmt.Sprintf("%d 2026-01-01T00:00:02Z 2026-01-01T00:00:08Z", station)); got != want {
				t.Errorf("setting %q, station %d: the bot makes %q, want %q", c.set, station, got, want)
			}
		}
		if got := bot("1 2026-01-01T00:00:02Z 2026-01-01T00:00:08Z mp3"); got != mp3 {
			t.Errorf("setting %q: /clip_mp3 makes %q", c.set, got)
		}
	}
	// Chosen by hand, the original is never replaced.
	if w := env.call(http.MethodPost, "/api/exports/slice", clipBody(2, 2*time.Second, 8*time.Second, `"format":"copy"`), "admin"); w.Code != http.StatusBadRequest {
		t.Errorf("a chosen original of mixed recordings: %d %s", w.Code, w.Body)
	}
}

func TestProgrammeClipSettings(t *testing.T) {
	s, _ := epgServer(t)
	seedSegments(t, s.DB) // 05:00 to 06:00 and 06:30 to 08:00
	middle := seedProgramme(t, s.DB, "Middle", epgDay.Add(5*time.Hour+15*time.Minute), epgDay.Add(5*time.Hour+45*time.Minute), false)
	last := seedProgramme(t, s.DB, "Last", epgDay.Add(5*time.Hour+30*time.Minute), epgDay.Add(6*time.Hour), false)
	h := &TelegramCommands{Exports: s.Exports}
	clip := func() string {
		t.Helper()
		var format, start, end string
		if err := s.DB.QueryRow(`SELECT format,start_time,end_time FROM export_jobs`).Scan(&format, &start, &end); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`DELETE FROM go_export_options; DELETE FROM export_jobs`); err != nil {
			t.Fatal(err)
		}
		return format + " " + start[11:19] + " " + end[11:19]
	}
	path := fmt.Sprintf("/api/epg/programmes/%d/clip", middle)
	for _, c := range []struct {
		format        string
		padding       time.Duration
		body, web, by string
	}{
		{"", 0, `{}`, "mp3 05:15:00 05:45:00", "mp3 05:15:00 05:45:00"},
		{"opus", time.Minute, `{}`, "opus 05:14:00 05:46:00", "opus 05:14:00 05:46:00"},
		{"copy", 10 * time.Minute, `{}`, "mp3 05:05:00 05:55:00", "mp3 05:05:00 05:55:00"},
		{"flac", time.Minute, `{"format":"mp3","pad_before":0,"pad_after":0}`, "mp3 05:15:00 05:45:00", "flac 05:14:00 05:46:00"},
		{"flac", time.Minute, `{"pad_after":30}`, "flac 05:15:00 05:45:30", "flac 05:14:00 05:46:00"},
	} {
		s.ClipFormat, s.ClipPadding, h.ClipFormat, h.ClipPadding = c.format, c.padding, c.format, c.padding
		if code, out := epgCall(t, s, "admin", http.MethodPost, path, c.body); code != http.StatusAccepted {
			t.Fatalf("%+v: %d %v", c, code, out)
		}
		if got := clip(); got != c.web {
			t.Errorf("%+v: the page gets %s", c, got)
		}
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if reply, err := h.queueProgrammeClip(t.Context(), tx, fmt.Sprint(middle)); err != nil || !strings.HasPrefix(reply, "The clip of Middle") {
			t.Fatalf("%+v: %q %v", c, reply, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := clip(); got != c.by {
			t.Errorf("%+v: the bot makes %s", c, got)
		}
	}
	for _, body := range []string{`{"pad_before":-1}`, `{"pad_after":601}`, `{"pad_before":"1"}`} {
		if code, _ := epgCall(t, s, "admin", http.MethodPost, path, body); code != http.StatusBadRequest {
			t.Errorf("%s is accepted: %d", body, code)
		}
	}
	// Without the added time the programme is refused; the form is offered the
	// recorded part of the programme, not of the added time.
	code, out := epgCall(t, s, "admin", http.MethodPost, fmt.Sprintf("/api/epg/programmes/%d/clip", last), `{}`)
	if code != http.StatusBadRequest || out["detail"] != msgProgrammeIncomplete || out["recorded_seconds"] != 1800.0 ||
		out["first_audio_time"] != epgDay.Add(5*time.Hour+30*time.Minute).Format(time.RFC3339Nano) || out["first_part_end"] != epgDay.Add(6*time.Hour).Format(time.RFC3339Nano) {
		t.Errorf("padding without a recording: %d %v", code, out)
	}
}

func TestEPGRetryMax(t *testing.T) {
	for _, c := range []struct {
		set  time.Duration
		want map[int]time.Duration // by failures before this one
	}{
		{0, map[int]time.Duration{0: 15 * time.Minute, 2: time.Hour, 20: 24 * time.Hour}},
		{15 * time.Minute, map[int]time.Duration{0: 15 * time.Minute, 2: 15 * time.Minute, 20: 15 * time.Minute}},
		{168 * time.Hour, map[int]time.Duration{2: time.Hour, 7: 32 * time.Hour, 20: 168 * time.Hour}},
	} {
		s, now := epgServer(t)
		s.EPG.RetryMax = c.set
		id := createSource(t, s, `{"station_id":1,"kind":"xmltv","config":{"file":"missing.xml","channel":"radiox"}}`)
		for failures, want := range c.want {
			if _, err := s.DB.Exec(`UPDATE go_epg_sources SET failures=?,next_due=? WHERE id=?`, failures, epgStamp(*now), id); err != nil {
				t.Fatal(err)
			}
			if err := s.refreshDue(t.Context(), 4); err != nil {
				t.Fatal(err)
			}
			var stored int
			var due string
			if err := s.DB.QueryRow(`SELECT failures,next_due FROM go_epg_sources WHERE id=?`, id).Scan(&stored, &due); err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse(time.RFC3339, due)
			if wait := at.Sub(*now); err != nil || stored != failures+1 || wait < want*89/100 || wait > want*111/100 {
				t.Errorf("setting %s: failure %d waits %s, want about %s", c.set, stored, wait, want)
			}
		}
	}
}

func TestBrowserFormsStartWithTheSettings(t *testing.T) {
	for _, custom := range []bool{false, true} {
		app, db := uiCheckServer(t)
		app.Transcribers = map[string]transcribe.Engine{"local": &fakeEngine{name: "local"}}
		uiCheckExec(t, db, `UPDATE stations SET segment_minutes=20,retention_days=40;
			INSERT INTO go_transcribe_auto(station_id,enabled,mode,language,updated_at) VALUES(1,0,'speech','de','x')`)
		if custom {
			app.DefaultSegmentMinutes, app.DefaultRetentionDays, app.ClipFormat, app.TranscribeLanguages = 5, 365, "opus", []string{"pl", "hu"}
		}
		runUICheck(t, app, "formDefaults")
	}
}

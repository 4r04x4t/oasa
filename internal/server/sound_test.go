package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
)

func stationJSON(t *testing.T, s *Server, id int64) map[string]any {
	t.Helper()
	_, out := adminCall(t, s, http.MethodGet, "/api/stations", "")
	for _, item := range out["stations"].([]any) {
		if station := item.(map[string]any); int64(station["id"].(float64)) == id {
			return station
		}
	}
	t.Fatalf("station %d is not listed", id)
	return nil
}

func settingsBody(extra string) string {
	return `{"name":"Radio","slug":"radio","stream_url":"https://radio.example/mp3","segment_minutes":60,"retention_days":30,` + extra + `}`
}

func TestSoundSettingsOfEverySource(t *testing.T) {
	s := streamTestServer(t)
	s.Recorders = &fakeRecorder{}
	want := func(id int64, sound recorder.Sound, bitrate, profile string) {
		t.Helper()
		station := stationJSON(t, s, id)
		raw, _ := json.Marshal(station["sound"])
		var got recorder.Sound
		_ = json.Unmarshal(raw, &got)
		if got != sound || station["bitrate"] != bitrate || station["profile"] != profile {
			t.Errorf("station %d: %+v %v %v, want %+v %s %s", id, got, station["bitrate"], station["profile"], sound, bitrate, profile)
		}
	}
	typed := recorder.Sound{RateMode: "cbr", Channels: "mono", Effort: "low"}
	if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(
		`"mode":"transcode","transcode_codec":"opus","bitrate":"73k","profile":"legacy","sound":{"rate_mode":"cbr","channels":"mono","effort":"low"}`)); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	want(1, typed, "73k", "legacy")
	// Older clients leave the encoder choices and the profile alone.
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(`"mode":"transcode","transcode_codec":"opus","bitrate":"80k"`)); code != http.StatusOK {
		t.Fatal(code)
	}
	want(1, typed, "80k", "legacy")
	// A new source copies them from the main stream or has its own.
	add := func(body string) (int, int64) {
		t.Helper()
		code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", body)
		id, _ := out["id"].(float64)
		return code, int64(id)
	}
	code, copied := add(`{"label":"Backup","stream_url":"https://radio.example/b"}`)
	if code != http.StatusCreated {
		t.Fatal(code)
	}
	want(copied, typed, "80k", "legacy")
	code, own := add(`{"label":"MP3","stream_url":"https://radio.example/c","mode":"transcode","transcode_codec":"mp3","bitrate":"100k","segment_minutes":30,"sound":{"rate_mode":"vbr","sample_rate":44100}}`)
	if code != http.StatusCreated {
		t.Fatal(code)
	}
	want(own, recorder.Sound{RateMode: "vbr", SampleRate: 44100}, "100k", "legacy")
	if minutes := stationJSON(t, s, own)["segment_minutes"]; minutes != float64(30) {
		t.Errorf("segment length %v", minutes)
	}
	// Refused input changes nothing and says why.
	for _, tc := range []struct{ extra, message string }{
		{`"mode":"transcode","transcode_codec":"opus","bitrate":"300k","sound":{"channels":"mono"}`, invalidSoundRate},
		{`"mode":"transcode","transcode_codec":"mp3","bitrate":"512k","sound":{}`, invalidSoundRate},
		{`"mode":"transcode","transcode_codec":"aac","bitrate":"96k","sound":{"rate_mode":"vbr"}`, invalidSound},
		{`"mode":"transcode","transcode_codec":"opus","bitrate":"0k","sound":{}`, "Invalid encoding settings"},
		{`"mode":"transcode","transcode_codec":"opus","bitrate":"100000k","sound":{}`, "Invalid encoding settings"},
		{`"mode":"transcode","transcode_codec":"opus","bitrate":"96k","profile":"nonsense"`, "Invalid profile"},
	} {
		if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(tc.extra)); code != http.StatusBadRequest || out["detail"] != tc.message {
			t.Errorf("%s: %d %v", tc.extra, code, out["detail"])
		}
	}
	want(1, typed, "80k", "legacy")
	if code, _ := add(`{"label":"Bad","stream_url":"https://radio.example/d","mode":"transcode","transcode_codec":"mp3","bitrate":"512k","sound":{}}`); code != http.StatusBadRequest {
		t.Errorf("bad stream: %d", code)
	}
	// The profile can be changed while the source records.
	s.Recorders = &fakeRecorder{state: "recording"}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(`"mode":"bypass","profile":"lossless","sound":{}`)); code != http.StatusOK {
		t.Fatal(code)
	}
	want(1, recorder.Sound{}, "192k", "lossless")
}

func TestSoundSettingsSurviveExportAndImport(t *testing.T) {
	s := streamTestServer(t)
	sound := `{"rate_mode":"vbr","channels":"stereo","sample_rate":44100,"effort":"high"}`
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(`"mode":"transcode","transcode_codec":"mp3","bitrate":"100k","sound":`+sound)); code != http.StatusOK {
		t.Fatal(code)
	}
	doc, err := ExportConfig(context.Background(), s.DB, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	list, _ := json.Marshal(doc.Stations)
	specs, err := ParseStationSpecs(string(list))
	if err != nil {
		t.Fatal(err)
	}
	other := streamTestServer(t)
	if err := SyncStations(context.Background(), other.DB, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadStationSound(context.Background(), other.DB, 1); got != (recorder.Sound{RateMode: "vbr", Channels: "stereo", SampleRate: 44100, Effort: "high"}) {
		t.Errorf("imported %+v", got)
	}
	if _, err := ParseStationSpecs(`[{"slug":"a","name":"A","url":"https://a.example/","sound":{"channels":"mono"}}]`); err == nil || !strings.Contains(err.Error(), "sound needs mode transcode") {
		t.Errorf("sound without a format: %v", err)
	}
}

func TestRestartUsesTheNewSettingsOnce(t *testing.T) {
	s := streamTestServer(t)
	rec := &fakeRecorder{state: "recording"}
	s.Recorders = rec
	restart := func(want string) {
		t.Helper()
		if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/restart", `{}`); code != http.StatusAccepted || out["status"] != want {
			t.Fatalf("restart: %d %v", code, out)
		}
		if err := s.reconcileRecorderIntents(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	// Saving alone does not touch a running recording.
	if _, err := s.DB.Exec(`INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(1,1,?,'')`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(`"mode":"transcode","transcode_codec":"opus","bitrate":"73k","sound":{}`)); code != http.StatusOK || rec.stops != 0 {
		t.Fatalf("saving: %d, %d stops", code, rec.stops)
	}
	restart("accepted")
	if rec.stops != 1 || rec.starts != 1 || rec.state != "recording" {
		t.Errorf("%d stops, %d starts, %s", rec.stops, rec.starts, rec.state)
	}
	// A stopped station is not started by it.
	if _, err := s.DB.Exec(`UPDATE go_station_intents SET desired=0`); err != nil {
		t.Fatal(err)
	}
	rec.state = "stopped"
	restart("stopped")
	if rec.starts != 1 {
		t.Error("a stopped station was started")
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/99/restart", `{}`); code != http.StatusNotFound {
		t.Errorf("unknown station: %d", code)
	}
}

// The stored settings reach FFmpeg: the manager reads them from the real
// database when a recording starts.
func TestStoredSoundSettingsReachTheEncoder(t *testing.T) {
	s := streamTestServer(t)
	if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/settings", settingsBody(
		`"mode":"transcode","transcode_codec":"opus","bitrate":"73k","profile":"legacy","sound":{"rate_mode":"cbr","channels":"mono"}`)); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	dir := t.TempDir()
	seen, program := filepath.Join(dir, "arguments"), filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(program, []byte("#!/bin/sh\nprintf '%s ' \"$@\" > '"+seen+".new' && mv '"+seen+".new' '"+seen+"'\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	manager := recorder.NewManager(ctx, s.DB, filepath.Join(dir, "recordings"), program, "false")
	manager.AllowPrivate = true
	defer func() { cancel(); _ = manager.StopAll(context.Background()) }()
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if args, err := os.ReadFile(seen); err == nil {
			if !strings.Contains(string(args), "-c:a libopus -b:a 73k -vbr off -ac 1 ") {
				t.Errorf("FFmpeg was started with %q", args)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("FFmpeg was not started")
		}
	}
}

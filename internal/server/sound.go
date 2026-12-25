package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
)

// The encoder choices of a source (recorder.Sound) and its profile are saved
// with the other settings of its station row, so the station panel sends one
// request per source.

const (
	invalidSound     = "Invalid sound settings"
	invalidSoundRate = "This bit rate does not fit the format: Opus 16 to 512 (mono at most 256), MP3 32 to 320 (at most 160 below 32 kHz), AAC 16 to 512 kbit/s"
)

// checkSound validates the sent sound settings against the format. Requests
// without them keep the older, wider bit rate check.
func checkSound(sound *recorder.Sound, mode, codec, bitrate string) string {
	if sound == nil || mode != "transcode" {
		return ""
	}
	switch err := sound.Check(codec, bitrate); {
	case errors.Is(err, recorder.ErrSoundRate):
		return invalidSoundRate
	case err != nil:
		return invalidSound
	}
	return ""
}

func validProfile(profile string) bool {
	if profile == "legacy" {
		return true
	}
	_, _, err := recorder.Profile(profile).Encoding("mp3")
	return err == nil
}

// setStationProfile stores a source's profile; "legacy" means the settings of
// the station form. A running recording keeps its own until its next start.
func setStationProfile(ctx context.Context, exec sqlExecer, id int64, profile string) error {
	if profile == "legacy" {
		_, err := exec.ExecContext(ctx, `DELETE FROM station_profiles WHERE station_id=?`, id)
		return err
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO station_profiles(station_id,profile) VALUES(?,?)
		ON CONFLICT(station_id) DO UPDATE SET profile=excluded.profile`, id, profile)
	return err
}

func setStationSound(ctx context.Context, exec sqlExecer, id int64, sound recorder.Sound, now time.Time) error {
	stamp := now.UTC().Format(time.RFC3339Nano)
	if sound == (recorder.Sound{}) {
		// No row is created just to hold the defaults.
		_, err := exec.ExecContext(ctx, `UPDATE go_station_options SET rate_mode='',channels='',sample_rate=0,effort='',updated_at=? WHERE station_id=?`, stamp, id)
		return err
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,rate_mode,channels,sample_rate,effort,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET rate_mode=excluded.rate_mode,channels=excluded.channels,sample_rate=excluded.sample_rate,
		effort=excluded.effort,updated_at=excluded.updated_at`, id, sound.RateMode, sound.Channels, sound.SampleRate, sound.Effort, stamp)
	return err
}

func loadStationSound(ctx context.Context, q rowQuerier, id int64) (recorder.Sound, error) {
	var sound recorder.Sound
	err := q.QueryRowContext(ctx, `SELECT rate_mode,channels,sample_rate,effort FROM go_station_options WHERE station_id=?`, id).
		Scan(&sound.RateMode, &sound.Channels, &sound.SampleRate, &sound.Effort)
	if errors.Is(err, sql.ErrNoRows) {
		return recorder.Sound{}, nil
	}
	return sound, err
}

// restartWait is how long a restart waits for the running recording to end.
const restartWait = 30 * time.Second

// restartStation serves POST /api/stations/{id}/restart: the recording of this
// one source ends and starts again with the stored settings. A source that is
// not meant to run stays stopped.
func (s *Server) restartStation(w http.ResponseWriter, r *http.Request, id int64) {
	if s.Recorders == nil {
		failure(w, http.StatusServiceUnavailable, "The recorder is not available")
		return
	}
	var desired bool
	err := s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(i.desired,0) FROM stations s LEFT JOIN go_station_intents i ON i.station_id=s.id WHERE s.id=?`, id).Scan(&desired)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be read")
		return
	}
	if !desired {
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": "stopped"})
		return
	}
	// The recording must also start again when the browser gives up waiting.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), restartWait)
	defer cancel()
	if err := s.Recorders.Stop(ctx, id); err != nil {
		log.Printf("station %d restart: %v", id, err)
	}
	// The next look at the intents starts it, unless it was stopped meanwhile.
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_station_intents SET last_attempt=0,error='' WHERE station_id=? AND desired=1`, id); err != nil {
		log.Printf("station %d restart: %v", id, err)
		failure(w, http.StatusConflict, "The action cannot be performed; details are in the server log")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

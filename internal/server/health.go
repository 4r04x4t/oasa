package server

import (
	"net/http"
	"os/exec"
)

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.DB.PingContext(r.Context()); err != nil {
		failure(w, http.StatusServiceUnavailable, "Az adatbázis nem érhető el")
		return
	}
	for _, binary := range []string{s.FFmpeg, s.FFprobe} {
		if _, err := exec.LookPath(binary); err != nil {
			failure(w, http.StatusServiceUnavailable, "A szükséges médiaeszköz nem érhető el")
			return
		}
	}
	free, total, err := diskSpace(s.Recordings)
	state := "ok"
	if err != nil || total == 0 {
		state = "unknown"
	} else if free < 1<<30 || float64(free)/float64(total) < 0.05 {
		state = "low"
	}
	recording, stations := "unknown", []StationLiveness{}
	if liveness, err := s.RecordingLiveness(r.Context()); err == nil {
		recording, stations = summarizeLiveness(liveness), liveness
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "ready", "storage_status": state,
		"storage_free_bytes": free, "storage_total_bytes": total,
		"recording_status": recording, "stations": stations})
}

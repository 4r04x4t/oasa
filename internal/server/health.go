package server

import (
	"net/http"
	"os/exec"
)

func (s *Server) health(w http.ResponseWriter, r *http.Request, user User) {
	if err := s.DB.PingContext(r.Context()); err != nil {
		failure(w, http.StatusServiceUnavailable, "The database is not available")
		return
	}
	for _, binary := range []string{s.FFmpeg, s.FFprobe} {
		if _, err := exec.LookPath(binary); err != nil {
			failure(w, http.StatusServiceUnavailable, "A required media tool is not available")
			return
		}
	}
	storage := s.StorageStatus(r.Context())
	// Backup and offload states are cached by their workers: no remote
	// calls here.
	offload := s.cachedOffloadStatus()
	recording, stations := "unknown", []StationLiveness{}
	if liveness, err := s.RecordingLiveness(r.Context()); err == nil {
		recording, stations = summarizeLiveness(liveness), liveness
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "ready", "version": Version(), "storage_status": storage.State,
		"storage_free_bytes": storage.FreeBytes, "storage_total_bytes": storage.TotalBytes,
		"storage_min_free_bytes": storage.MinFreeBytes, "storage_recorded_bytes_per_day": storage.BytesPerDay,
		"storage_hours_left": storage.HoursLeft, "storage_warning_hours": storage.WarningHours,
		"recording_status": recording, "stations": stations,
		"backup_status": s.cachedBackupState(), "offload_status": offload.State, "offload_pending": offload.Pending,
		"usage_warnings": s.usageWarnings(user.Role == "admin")})
}

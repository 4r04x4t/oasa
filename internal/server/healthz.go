package server

import (
	"context"
	"io"
	"net/http"
	"os/exec"
	"time"
)

// healthzEvery is how long one answer of /healthz is reused, so that requests
// without a login cannot make OASA work.
const healthzEvery = 15 * time.Second

// healthz tells an outside monitor whether OASA does its work: no login and no
// details. It answers 503 when the database, a media tool, the disk or a
// recording that should run is in trouble.
func (s *Server) healthz(w http.ResponseWriter) {
	s.healthzMu.Lock()
	now := s.clock()
	if s.healthzAt.IsZero() || now.Sub(s.healthzAt) >= healthzEvery || now.Before(s.healthzAt) {
		// Not the request's context: a monitor that gives up must not turn
		// into a failed check for the next one.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.healthzOK, s.healthzAt = s.healthy(ctx), now
		cancel()
	}
	ok := s.healthzOK
	s.healthzMu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, "unhealthy\n")
		return
	}
	io.WriteString(w, "ok\n")
}

func (s *Server) healthy(ctx context.Context) bool {
	// A query, not a ping: a ping of this driver does not read the file.
	var tables int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master`).Scan(&tables); err != nil {
		return false
	}
	for _, binary := range []string{s.FFmpeg, s.FFprobe} {
		if _, err := exec.LookPath(binary); err != nil {
			return false
		}
	}
	if s.StorageStatus(ctx).State == "low" {
		return false
	}
	liveness, err := s.RecordingLiveness(ctx)
	return err == nil && summarizeLiveness(liveness) != "degraded"
}

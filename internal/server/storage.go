package server

import (
	"context"
	"errors"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
)

// storageWarningHours is the projected time left before free space reaches
// the configured minimum below which the storage state becomes "warning".
const storageWarningHours = 72

// MinFree is the free-space threshold below which storage is reported "low".
// The zero value keeps the built-in default: 1 GiB or 5 % of the volume,
// whichever is larger.
type MinFree struct {
	Bytes   uint64
	Percent float64
}

// ParseMinFree parses OASA_DISK_MIN_FREE values such as "20GiB", "500MB",
// "1073741824" or "10%". An empty value selects the default.
func ParseMinFree(value string) (MinFree, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return MinFree{}, nil
	}
	if number, ok := strings.CutSuffix(value, "%"); ok {
		percent, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
		if err != nil || math.IsNaN(percent) || percent <= 0 || percent >= 100 {
			return MinFree{}, errors.New("OASA_DISK_MIN_FREE percentage must be between 0 and 100")
		}
		return MinFree{Percent: percent}, nil
	}
	bytes, err := parseByteSize(value)
	if err != nil || bytes < 1<<20 || bytes > 1<<60 {
		return MinFree{}, errors.New("OASA_DISK_MIN_FREE must be a size of at least 1 MiB (e.g. 20GiB) or a percentage (e.g. 10%)")
	}
	return MinFree{Bytes: uint64(bytes)}, nil
}

// parseByteSize reads a size such as "20GiB", "500MB" or "1073741824".
func parseByteSize(value string) (float64, error) {
	units := []struct {
		suffix string
		scale  float64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}}
	value = strings.TrimSpace(value)
	scale := 1.0
	for _, unit := range units {
		if number, ok := strings.CutSuffix(value, unit.suffix); ok {
			value, scale = strings.TrimSpace(number), unit.scale
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	bytes := amount * scale
	if err != nil || math.IsNaN(bytes) || math.IsInf(bytes, 0) {
		return 0, errors.New("invalid size")
	}
	return bytes, nil
}

// ParseSize reads a size such as "1GiB" or "512MiB" (no percentages) of at
// least 64 MiB; it is used for OASA_OFFLOAD_CACHE.
func ParseSize(value string) (int64, error) {
	bytes, err := parseByteSize(value)
	if err != nil || bytes < 64<<20 || bytes > 1<<60 {
		return 0, errors.New("the size must be at least 64MiB, e.g. 1GiB or 512MiB")
	}
	return int64(bytes), nil
}

func (m MinFree) threshold(total uint64) uint64 {
	switch {
	case m.Bytes > 0:
		return m.Bytes
	case m.Percent > 0:
		return uint64(float64(total) * m.Percent / 100)
	default:
		return max(1<<30, total/20)
	}
}

// StorageStatus is an observation of the recordings volume. The projection
// extrapolates indexed segment sizes and ignores space that retention or
// operators may free later.
type StorageStatus struct {
	State           string   `json:"storage_status"`
	FreeBytes       uint64   `json:"storage_free_bytes"`
	TotalBytes      uint64   `json:"storage_total_bytes"`
	MinFreeBytes    uint64   `json:"storage_min_free_bytes"`
	BytesPerDay     int64    `json:"storage_recorded_bytes_per_day"`
	HoursLeft       *float64 `json:"storage_hours_left"`
	WarningHours    int      `json:"storage_warning_hours"`
	ProjectionError bool     `json:"-"`
}

// recordingRate estimates bytes written per hour from segments whose audio
// ended during the last 24 hours. It uses the media end time rather than the
// indexing time, so older runs indexed by recovery after a restart do not
// count as new audio. The covered time is at least one hour so that a single
// fresh segment does not dominate.
func (s *Server) recordingRate(ctx context.Context, now time.Time) (float64, error) {
	cutoff := now.Add(-24 * time.Hour)
	rows, err := s.DB.QueryContext(ctx, `SELECT end_time,COALESCE(size_bytes,0),COALESCE(duration_sec,0) FROM segments
		WHERE status='completed' AND end_time >= ?`, cutoff.Format("2006-01-02T15:04:05"))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var total int64
	earliest := now
	for rows.Next() {
		var ended string
		var size int64
		var duration float64
		if err := rows.Scan(&ended, &size, &duration); err != nil {
			return 0, err
		}
		at, ok := parseStoredTime(ended)
		if !ok || at.Before(cutoff) || at.After(now) || size < 0 {
			continue
		}
		total += size
		if duration > 0 && duration < 86400 {
			at = at.Add(-time.Duration(duration * float64(time.Second)))
		}
		if at.Before(earliest) {
			earliest = at
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// Local copies offload removed in the same window do not use space:
	// the projection uses the net local growth.
	var removed int64
	if offload, err := tableExists(ctx, s.DB, "go_segment_offloads"); err != nil {
		return 0, err
	} else if offload {
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(SUM(COALESCE(g.size_bytes,0)),0) FROM go_segment_offloads o
			JOIN segments g ON g.id=o.segment_id WHERE o.local_state='removed' AND o.local_changed_at>=?`, stamp(cutoff)).Scan(&removed); err != nil {
			return 0, err
		}
	}
	total = max(total-removed, 0)
	covered := max(now.Sub(earliest), time.Hour)
	return float64(total) / covered.Hours(), nil
}

// classifyStorage applies hysteresis so that a value hovering at a threshold
// does not alternate between states on every check.
func classifyStorage(free, minFree uint64, hoursLeft *float64, previous string) string {
	if free < minFree || previous == "low" && free < minFree+minFree/20 {
		return "low"
	}
	if hoursLeft != nil && (*hoursLeft < storageWarningHours ||
		(previous == "warning" || previous == "low") && *hoursLeft < storageWarningHours*1.15) {
		return "warning"
	}
	return "ok"
}

// StorageStatus reports free space, the effective minimum and a projection.
func (s *Server) StorageStatus(ctx context.Context) StorageStatus {
	status := StorageStatus{State: "unknown", WarningHours: storageWarningHours}
	statfs := diskSpace
	if s.statfs != nil {
		statfs = s.statfs
	}
	free, total, err := statfs(s.Recordings)
	if err != nil || total == 0 {
		return status
	}
	status.FreeBytes, status.TotalBytes = free, total
	status.MinFreeBytes = s.MinFree.threshold(total)
	rate, err := s.recordingRate(ctx, s.clock())
	if err != nil {
		status.ProjectionError = true
		if ctx.Err() == nil {
			log.Printf("storage projection: %v", err)
		}
	} else {
		status.BytesPerDay = int64(rate * 24)
		if rate > 0 {
			hours := 0.0
			if free > status.MinFreeBytes {
				hours = float64(free-status.MinFreeBytes) / rate
			}
			hours = math.Round(hours*10) / 10
			status.HoursLeft = &hours
		}
	}
	s.livenessMu.Lock()
	previous := s.storageState
	s.livenessMu.Unlock()
	status.State = classifyStorage(free, status.MinFreeBytes, status.HoursLeft, previous)
	return status
}

func gib(bytes uint64) string {
	return strconv.FormatFloat(float64(bytes)/(1<<30), 'f', 1, 64) + " GiB"
}

func storageMessage(lang string, status StorageStatus) string {
	switch status.State {
	case "low":
		return i18n.Tf(lang, "Low storage: %s free, configured minimum %s. Recording continues, but a full disk will stop it; free up space or add storage.",
			gib(status.FreeBytes), gib(status.MinFreeBytes))
	case "warning":
		return i18n.Tf(lang, "Storage warning: %s free; at the current recording rate (%s/day) it drops below the minimum (%[4]s) in about %.0[3]f hours.",
			gib(status.FreeBytes), gib(uint64(max(status.BytesPerDay, 0))), *status.HoursLeft, gib(status.MinFreeBytes))
	default:
		return i18n.Tf(lang, "Storage OK: %s free.", gib(status.FreeBytes))
	}
}

var storageSeverity = map[string]int{"ok": 0, "warning": 1, "low": 2}

// checkStorage logs and optionally notifies once per storage transition. An
// unknown state changes nothing, so a transient statfs error does not alert.
func (s *Server) checkStorage(ctx context.Context, notifier LivenessNotifier) {
	status := s.StorageStatus(ctx)
	if status.State == "unknown" {
		return
	}
	s.livenessMu.Lock()
	previous := s.storageState
	alerted := s.storageAlerted
	s.storageState = status.State
	notify := false
	switch {
	case storageSeverity[status.State] > storageSeverity[previous] && status.State != "ok":
		notify, s.storageAlerted = true, true
	case status.State == "ok" && alerted:
		notify, s.storageAlerted = true, false
	}
	s.livenessMu.Unlock()
	if previous != status.State && previous != "" || previous == "" && status.State != "ok" {
		log.Printf("storage: %s (free %d bytes, minimum %d bytes)", status.State, status.FreeBytes, status.MinFreeBytes)
	}
	if notify && notifier != nil {
		if err := notifier.Notify(ctx, storageMessage(s.Language, status)); err != nil && ctx.Err() == nil {
			log.Printf("storage alert not delivered: %v", err)
		}
	}
}

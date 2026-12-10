// Package usage holds the data and storage caps (usage-caps): how much OASA
// may store locally and in each destination, and how much it may transfer
// per month, so a free tier is never exceeded by accident. It parses the
// settings and does the period arithmetic; the server counts and enforces.
package usage

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Local storage actions at 100 % of a storage cap.
const (
	ActionStop         = "stop"
	ActionDeleteOldest = "delete-oldest"
	ActionOffload      = "offload"
)

// Inbound enforcement at 100 % of the inbound data cap.
const (
	EnforceWarn = "warn"
	EnforceStop = "stop"
)

// PresetR2Free keeps a Cloudflare R2 bucket inside the free tier (10 GB-month,
// 1M Class A and 10M Class B operations per month) with a margin.
const PresetR2Free = "r2-free"

// R2Free are the caps of the r2-free preset.
var R2Free = DestinationCaps{MaxStoredBytes: 9_000_000_000, MaxClassA: 900_000, MaxClassB: 9_000_000}

// Warning levels in percent; Full is the cap itself.
const (
	LevelWarn    = 80
	LevelHigh    = 95
	LevelFull    = 100
	ExemptBytes  = 1 << 20 // responses up to 1 MiB are served over the outbound cap
	maxCapBytes  = 1 << 60
	maxCapCounts = 1_000_000_000_000
)

// DestinationCaps limit one destination per calendar month (UTC); 0 means
// no cap.
type DestinationCaps struct {
	Preset         string `json:"preset"`
	MaxStoredBytes int64  `json:"max_stored_bytes"`
	// MaxClassA and MaxClassB are S3 operations per month: uploads, lists
	// and multipart parts are class A; HEAD and GET are class B.
	MaxClassA      int64 `json:"max_class_a_per_month"`
	MaxClassB      int64 `json:"max_class_b_per_month"`
	MaxUploadBytes int64 `json:"max_upload_bytes_per_month"`
	// Reconcile lists the bucket at most daily to count objects OASA did
	// not store (S3 only); the listing counts as class A.
	Reconcile bool `json:"reconcile"`
}

// Any reports whether some cap is set.
func (c DestinationCaps) Any() bool {
	return c.MaxStoredBytes > 0 || c.MaxClassA > 0 || c.MaxClassB > 0 || c.MaxUploadBytes > 0
}

// Config is the parsed set of caps; zero values mean no cap.
type Config struct {
	StorageCap    int64  `json:"storage_cap_bytes"`
	StorageAction string `json:"storage_action"`
	DataCapIn     int64  `json:"data_cap_in_bytes"`
	DataCapOut    int64  `json:"data_cap_out_bytes"`
	ResetDay      int    `json:"reset_day"`
	Enforce       string `json:"enforce"`
	// Destinations are the caps of "s3" and "ftp".
	Destinations map[string]DestinationCaps `json:"destinations"`
}

// Defaults are the caps without any setting: none.
func Defaults() Config {
	return Config{StorageAction: ActionStop, ResetDay: 1, Enforce: EnforceWarn, Destinations: map[string]DestinationCaps{}}
}

// ParseBytes reads a size such as "50GiB", "9GB", "500MB" or "1073741824";
// "" and "0" mean no cap.
func ParseBytes(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	units := []struct {
		suffix string
		scale  float64
	}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}}
	scale := 1.0
	for _, unit := range units {
		if number, ok := strings.CutSuffix(value, unit.suffix); ok {
			value, scale = strings.TrimSpace(number), unit.scale
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	bytes := amount * scale
	if err != nil || math.IsNaN(bytes) || math.IsInf(bytes, 0) || bytes < 0 || bytes > maxCapBytes {
		return 0, errors.New("invalid size")
	}
	return int64(bytes), nil
}

// FormatBytes writes n in the largest binary unit that keeps it readable.
func FormatBytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	value := float64(n)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}

func parseCount(value string) (int64, error) {
	value = strings.ReplaceAll(strings.TrimSpace(value), "_", "")
	if value == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 || n > maxCapCounts {
		return 0, errors.New("invalid count")
	}
	return n, nil
}

// ValidAction reports whether a is a storage cap action; per station, ""
// means the global action.
func ValidAction(a string, station bool) bool {
	return a == ActionStop || a == ActionDeleteOldest || a == ActionOffload || station && a == ""
}

// Parse reads and validates the caps from the effective settings.
func Parse(get func(string) string) (Config, error) {
	c := Defaults()
	var err error
	if c.StorageCap, err = ParseBytes(get("OASA_STORAGE_CAP")); err != nil {
		return c, errors.New("OASA_STORAGE_CAP must be a size such as 50GiB, or empty for no cap")
	}
	if c.StorageCap > 0 && c.StorageCap < 1<<20 {
		return c, errors.New("OASA_STORAGE_CAP must be at least 1MiB")
	}
	if action := strings.TrimSpace(get("OASA_STORAGE_CAP_ACTION")); action != "" {
		if !ValidAction(action, false) {
			return c, errors.New("OASA_STORAGE_CAP_ACTION must be stop, delete-oldest or offload")
		}
		c.StorageAction = action
	}
	for _, d := range []struct {
		key    string
		target *int64
	}{{"OASA_DATA_CAP_IN", &c.DataCapIn}, {"OASA_DATA_CAP_OUT", &c.DataCapOut}} {
		if *d.target, err = ParseBytes(get(d.key)); err != nil {
			return c, fmt.Errorf("%s must be a size such as 1TB, or empty for no cap", d.key)
		}
	}
	if day := strings.TrimSpace(get("OASA_DATA_CAP_RESET_DAY")); day != "" {
		n, err := strconv.Atoi(day)
		if err != nil || n < 1 || n > 28 {
			return c, errors.New("OASA_DATA_CAP_RESET_DAY must be a day of the month from 1 to 28")
		}
		c.ResetDay = n
	}
	if enforce := strings.TrimSpace(get("OASA_DATA_CAP_ENFORCE")); enforce != "" {
		if enforce != EnforceWarn && enforce != EnforceStop {
			return c, errors.New("OASA_DATA_CAP_ENFORCE must be warn or stop")
		}
		c.Enforce = enforce
	}
	s3 := DestinationCaps{Preset: strings.TrimSpace(get("OASA_S3_CAP_PRESET"))}
	switch s3.Preset {
	case "":
	case PresetR2Free:
		s3.MaxStoredBytes, s3.MaxClassA, s3.MaxClassB = R2Free.MaxStoredBytes, R2Free.MaxClassA, R2Free.MaxClassB
		// Infrequent Access has a minimum storage duration and retrieval
		// fees, so it is never part of the free tier.
		if class := strings.ToUpper(strings.TrimSpace(get("OASA_S3_STORAGE_CLASS"))); class != "" && class != "STANDARD" {
			return c, errors.New("the r2-free preset needs the standard storage class: leave OASA_S3_STORAGE_CLASS empty or STANDARD")
		}
	default:
		return c, errors.New("OASA_S3_CAP_PRESET must be empty or r2-free")
	}
	ftp := DestinationCaps{}
	for _, d := range []struct {
		key   string
		count bool
		dest  *int64
	}{{"OASA_S3_MAX_STORED_BYTES", false, &s3.MaxStoredBytes}, {"OASA_S3_MAX_CLASS_A_PER_MONTH", true, &s3.MaxClassA},
		{"OASA_S3_MAX_CLASS_B_PER_MONTH", true, &s3.MaxClassB}, {"OASA_S3_MAX_UPLOAD_BYTES_PER_MONTH", false, &s3.MaxUploadBytes},
		{"OASA_FTP_MAX_STORED_BYTES", false, &ftp.MaxStoredBytes}, {"OASA_FTP_MAX_UPLOAD_BYTES_PER_MONTH", false, &ftp.MaxUploadBytes}} {
		value := get(d.key)
		if strings.TrimSpace(value) == "" {
			continue
		}
		var n int64
		if d.count {
			n, err = parseCount(value)
		} else {
			n, err = ParseBytes(value)
		}
		if err != nil {
			if d.count {
				return c, fmt.Errorf("%s must be a whole number of operations, or empty", d.key)
			}
			return c, fmt.Errorf("%s must be a size such as 9GB, or empty", d.key)
		}
		*d.dest = n
	}
	reconcile := strings.ToLower(strings.TrimSpace(get("OASA_S3_RECONCILE")))
	switch reconcile {
	case "", "false", "0", "no":
	case "true", "1", "yes":
		s3.Reconcile = true
	default:
		return c, errors.New("OASA_S3_RECONCILE must be true or false")
	}
	c.Destinations["s3"], c.Destinations["ftp"] = s3, ftp
	return c, nil
}

// SuggestPreset is the preset the interface suggests for an S3 endpoint:
// r2-free for Cloudflare R2.
func SuggestPreset(endpoint string) string {
	host := strings.ToLower(endpoint)
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	host, _, _ = strings.Cut(host, "/")
	if h, _, ok := strings.Cut(host, ":"); ok {
		host = h
	}
	if strings.HasSuffix(host, ".r2.cloudflarestorage.com") {
		return PresetR2Free
	}
	return ""
}

// PeriodStart is the start (00:00 UTC) of the data period containing t,
// which begins on resetDay of each month.
func PeriodStart(t time.Time, resetDay int) time.Time {
	if resetDay < 1 || resetDay > 28 {
		resetDay = 1
	}
	t = t.UTC()
	start := time.Date(t.Year(), t.Month(), resetDay, 0, 0, 0, 0, time.UTC)
	if t.Before(start) {
		start = start.AddDate(0, -1, 0)
	}
	return start
}

// NextReset is the start of the data period after the one containing t.
func NextReset(t time.Time, resetDay int) time.Time {
	return PeriodStart(t, resetDay).AddDate(0, 1, 0)
}

// PeriodKey names the data period containing t, e.g. "2026-12-05".
func PeriodKey(t time.Time, resetDay int) string {
	return PeriodStart(t, resetDay).Format("2006-01-02")
}

// MonthKey names the calendar month (UTC) of t, e.g. "2026-12"; the
// destination caps count per calendar month.
func MonthKey(t time.Time) string {
	return t.UTC().Format("2006-01")
}

// NextMonth is 00:00 UTC on day 1 of the month after t.
func NextMonth(t time.Time) time.Time {
	return PeriodStart(t, 1).AddDate(0, 1, 0)
}

// DaysUntil is the number of started days from t until reset.
func DaysUntil(t, reset time.Time) int {
	d := reset.Sub(t)
	if d <= 0 {
		return 0
	}
	return int(math.Ceil(d.Hours() / 24))
}

// Percent is used as a percentage of limit; 0 when there is no limit.
func Percent(used, limit int64) float64 {
	if limit <= 0 {
		return 0
	}
	return math.Round(float64(used)*1000/float64(limit)) / 10
}

// Level is the highest threshold (0, 80, 95 or 100) that used reaches.
func Level(used, limit int64) int {
	if limit <= 0 {
		return 0
	}
	switch {
	case used >= limit:
		return LevelFull
	case used*100 >= limit*LevelHigh:
		return LevelHigh
	case used*100 >= limit*LevelWarn:
		return LevelWarn
	}
	return 0
}

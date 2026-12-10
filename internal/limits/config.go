// Package limits holds OASA's concurrency pools, inbound and outbound rate
// limiters and bandwidth throttles. Everything is in memory: the pools and
// limiters are built from the settings at every start, including the
// in-process restart that applies saved settings.
package limits

import (
	"fmt"
	"strconv"
	"strings"
)

// Config is every thread and rate setting. Zero values mean "no limit" where
// a setting's help says so.
type Config struct {
	// Threads and concurrency (settings group "Performance").
	FFmpegThreads      int
	ExportWorkers      int
	RenderWorkers      int
	IndexWorkers       int
	FinderParallel     int
	FinderMaxRequests  int
	EPGParallel        int
	ObserverParallel   int
	UploadParallel     int
	TranscribeParallel int

	// Inbound limits (settings group "Security").
	LoginRate        int
	APIRate          int
	APIBurst         int
	DownloadRate     int
	DownloadKbps     int
	DownloadParallel int
	TelegramRate     int
	ShareRate        int

	// Outbound limits (settings group "Network").
	ScrapeRate       int
	UploadKbps       int
	TelegramSendRate int
	TelegramChatRate int
}

// Spec is one numeric setting with its default and valid range.
type Spec struct {
	Key           string
	Default       int
	Min, Max      int
	field         func(*Config) *int
	ZeroDisables  bool
	PreviousValue string
}

// Telegram's documented bot limits: about 30 messages per second overall and
// one per second (60 per minute) in a chat; groups allow 20 per minute.
const (
	TelegramMaxPerSecond  = 30
	TelegramMaxChatMinute = 60
	TelegramMaxGroupMin   = 20
)

// Specs lists every setting. PreviousValue documents the constant the
// setting replaced ("" for a limit that did not exist before).
var Specs = []Spec{
	{Key: "OASA_FFMPEG_THREADS", Default: 0, Min: 0, Max: 64, field: func(c *Config) *int { return &c.FFmpegThreads }, ZeroDisables: true, PreviousValue: "no -threads option"},
	{Key: "OASA_EXPORT_WORKERS", Default: 1, Min: 1, Max: 16, field: func(c *Config) *int { return &c.ExportWorkers }, PreviousValue: "1"},
	{Key: "OASA_RENDER_WORKERS", Default: 1, Min: 1, Max: 8, field: func(c *Config) *int { return &c.RenderWorkers }, PreviousValue: "1"},
	{Key: "OASA_INDEX_WORKERS", Default: 0, Min: 0, Max: 64, field: func(c *Config) *int { return &c.IndexWorkers }, ZeroDisables: true, PreviousValue: "one per recorder"},
	{Key: "OASA_FINDER_PARALLEL", Default: 4, Min: 1, Max: 16, field: func(c *Config) *int { return &c.FinderParallel }, PreviousValue: "4"},
	{Key: "OASA_FINDER_MAX_REQUESTS", Default: 1, Min: 1, Max: 8, field: func(c *Config) *int { return &c.FinderMaxRequests }, PreviousValue: "1"},
	{Key: "OASA_EPG_PARALLEL", Default: 1, Min: 1, Max: 8, field: func(c *Config) *int { return &c.EPGParallel }, PreviousValue: "1"},
	{Key: "OASA_OBSERVER_PARALLEL", Default: 1, Min: 1, Max: 16, field: func(c *Config) *int { return &c.ObserverParallel }, PreviousValue: "1"},
	{Key: "OASA_UPLOAD_PARALLEL", Default: 1, Min: 1, Max: 8, field: func(c *Config) *int { return &c.UploadParallel }, PreviousValue: "1"},
	{Key: "OASA_TRANSCRIBE_PARALLEL", Default: 1, Min: 1, Max: 8, field: func(c *Config) *int { return &c.TranscribeParallel }, PreviousValue: "1"},

	{Key: "OASA_LOGIN_RATE", Default: 5, Min: 1, Max: 100, field: func(c *Config) *int { return &c.LoginRate }, PreviousValue: "5"},
	{Key: "OASA_API_RATE", Default: 600, Min: 0, Max: 100000, field: func(c *Config) *int { return &c.APIRate }, ZeroDisables: true},
	{Key: "OASA_API_BURST", Default: 120, Min: 1, Max: 10000, field: func(c *Config) *int { return &c.APIBurst }},
	{Key: "OASA_DOWNLOAD_RATE", Default: 600, Min: 0, Max: 100000, field: func(c *Config) *int { return &c.DownloadRate }, ZeroDisables: true},
	{Key: "OASA_DOWNLOAD_KBPS", Default: 0, Min: 0, Max: 10000000, field: func(c *Config) *int { return &c.DownloadKbps }, ZeroDisables: true, PreviousValue: "no limit"},
	{Key: "OASA_DOWNLOAD_PARALLEL", Default: 0, Min: 0, Max: 64, field: func(c *Config) *int { return &c.DownloadParallel }, ZeroDisables: true, PreviousValue: "no limit"},
	{Key: "OASA_TELEGRAM_RATE", Default: 20, Min: 0, Max: 600, field: func(c *Config) *int { return &c.TelegramRate }, ZeroDisables: true},
	{Key: "OASA_SHARE_RATE", Default: 60, Min: 0, Max: 100000, field: func(c *Config) *int { return &c.ShareRate }, ZeroDisables: true},

	{Key: "OASA_SCRAPE_RATE", Default: 30, Min: 1, Max: 600, field: func(c *Config) *int { return &c.ScrapeRate }},
	{Key: "OASA_UPLOAD_KBPS", Default: 0, Min: 0, Max: 10000000, field: func(c *Config) *int { return &c.UploadKbps }, ZeroDisables: true, PreviousValue: "no limit"},
	{Key: "OASA_TELEGRAM_SEND_RATE", Default: TelegramMaxPerSecond, Min: 1, Max: TelegramMaxPerSecond, field: func(c *Config) *int { return &c.TelegramSendRate }},
	{Key: "OASA_TELEGRAM_CHAT_RATE", Default: TelegramMaxChatMinute, Min: 1, Max: TelegramMaxChatMinute, field: func(c *Config) *int { return &c.TelegramChatRate }},
}

// Defaults returns the configuration used when nothing is set.
func Defaults() Config {
	var c Config
	for _, s := range Specs {
		*s.field(&c) = s.Default
	}
	return c
}

// Parse reads and validates every setting from get, which returns the
// effective value ("" when unset).
func Parse(get func(string) string) (Config, error) {
	c := Defaults()
	for _, s := range Specs {
		value := strings.TrimSpace(get(s.Key))
		if value == "" {
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < s.Min || n > s.Max {
			return c, fmt.Errorf("%s must be a whole number from %d to %d", s.Key, s.Min, s.Max)
		}
		*s.field(&c) = n
	}
	return c, nil
}

// Value returns the setting key of c, for tests and reports.
func (c Config) Value(key string) (int, bool) {
	for _, s := range Specs {
		if s.Key == key {
			return *s.field(&c), true
		}
	}
	return 0, false
}

// Normalized replaces values outside a setting's range with its default,
// so a Config built without Parse (for example a zero value) behaves like
// the defaults instead of refusing every login.
func (c Config) Normalized() Config {
	for _, s := range Specs {
		if v := s.field(&c); *v < s.Min || *v > s.Max {
			*v = s.Default
		}
	}
	return c
}

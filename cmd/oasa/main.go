// The executable remains experimental pending sustained operational validation.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/internetarchive"
	oasalimits "onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	oasasettings "onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
	"onlineaudiostreamarchiver/internal/usage"
	"onlineaudiostreamarchiver/internal/useragent"
)

type config struct {
	storage, listen, ffmpeg, ffprobe, adminID, adminPassword                                 string
	archiveAccess, archiveSecret, archiveCollection                                          string
	telegramToken, telegramSecret, telegramBot, telegramUsers, telegramChats, telegramAdmins string
	telegramWorkerSecret, telegramAlertChats, backendSecret, publicURL                       string
	secureCookies, autoStart, retentionDelete                                                bool
	whisperCLI, whisperModel, transcribeURL, transcribeKey, transcribeModel                  string
	whisperThreads                                                                           int
	minFree                                                                                  server.MinFree
	streamFinder, streamFinderPrivate                                                        bool
	streamDirectories                                                                        []string
	onlinestreamUA                                                                           string
	language                                                                                 string
	encoderEffort                                                                            string
	dailyGrace                                                                               time.Duration
	// Archive.org updates of uploaded days and upload pacing.
	archiveUpdateDays, archiveMetadataLimit, archiveDailyFileCap, archiveMinKbps int
	hourGrace, archiveMinInterval, archiveItemSpacing                            time.Duration
	limits                                                                       recorder.Limits
	telegramMode, telegramWebhookURL                                             string
	telegramDownloads                                                            string
	telegramFileLimit, telegramDailyFiles                                        int64
	stations                                                                     []server.StationSpec
	// scraperUserAgent is OASA_SCRAPER_USER_AGENT; "" means the built-in
	// names.
	scraperUserAgent string
	epg, epgPrivate  bool
	archiveIndexes   bool
	epgRefresh       time.Duration
	epgDaysAhead     int

	observer observerConfig
	// rates are the thread, concurrency and rate settings.
	rates oasalimits.Config
	// transcription holds the transcription-plus settings.
	transcription transcriptionSettings
	// llm holds the language model settings.
	llm llmSettings
	// destinations are the configured private copy destinations ("s3",
	// "ftp"), built from OASA_S3_*, OASA_FTP_* and OASA_DESTINATION_KBPS.
	destinations map[string]destination.Store
	// Database backups and segment offload.
	backupDestination, backupKey            string
	backupInterval                          time.Duration
	backupKeep                              int
	backupOnShutdown                        bool
	restoreFrom                             string
	offloadDestination                      string
	offloadDeleteLocal, offloadDeleteRemote bool
	offloadBackfill                         bool
	offloadLocalKeep                        time.Duration
	offloadCache                            int64
	// Archive management: deleting files on Archive.org, and management
	// from Telegram.
	archiveRemoteDelete, telegramManage bool
	telegramAllowSecrets                bool
	// usage holds the data and storage caps (usage-caps).
	usage usage.Config
	tuning
	// saved are the settings of the web interface that this configuration
	// was made with, besides the environment; nil: none.
	saved map[string]string
}

func settings() (config, error) {
	return settingsFrom(os.Getenv)
}

// settingsFrom builds and validates the configuration from a lookup that
// returns each setting's effective value (see internal/settings).
func settingsFrom(get func(string) string) (config, error) {
	c := config{
		storage: get("OASA_STORAGE"), listen: get("OASA_LISTEN"),
		ffmpeg: get("OASA_FFMPEG"), ffprobe: get("OASA_FFPROBE"),
		adminID: get("OASA_ADMIN_ID"), adminPassword: get("OASA_ADMIN_PASSWORD"),
		archiveAccess: get("OASA_ARCHIVE_ACCESS_KEY"), archiveSecret: get("OASA_ARCHIVE_SECRET_KEY"),
		telegramToken: get("OASA_TELEGRAM_TOKEN"), telegramSecret: get("OASA_TELEGRAM_SECRET"),
		telegramBot: get("OASA_TELEGRAM_BOT_NAME"), telegramUsers: get("OASA_TELEGRAM_USERS"),
		telegramChats: get("OASA_TELEGRAM_CHATS"), telegramAdmins: get("OASA_TELEGRAM_ADMINS"),
		telegramWorkerSecret: get("OASA_TELEGRAM_WORKER_SECRET"),
		telegramAlertChats:   get("OASA_TELEGRAM_ALERT_CHATS"),
		backendSecret:        get("OASA_BACKEND_SECRET"), publicURL: get("OASA_PUBLIC_URL"),
		whisperCLI: get("OASA_WHISPER_CLI"), whisperModel: get("OASA_WHISPER_MODEL"),
		transcribeURL: get("OASA_TRANSCRIBE_API_URL"), transcribeKey: get("OASA_TRANSCRIBE_API_KEY"),
		transcribeModel: get("OASA_TRANSCRIBE_API_MODEL"),
	}
	if c.storage == "" {
		return c, errors.New("OASA_STORAGE must be set explicitly")
	}
	if c.listen == "" {
		c.listen = "127.0.0.1:8000"
	}
	host, portText, err := net.SplitHostPort(c.listen)
	ip := net.ParseIP(host)
	port, portErr := strconv.Atoi(portText)
	// Port 0 would be a new one, unknown to everybody, at every start.
	if err != nil || portErr != nil || port < 1 || port > 65535 || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return c, errors.New("OASA_LISTEN must be a loopback address with a port from 1 to 65535, e.g. 127.0.0.1:8000")
	}
	if c.ffmpeg == "" {
		c.ffmpeg = "ffmpeg"
	}
	if c.ffprobe == "" {
		c.ffprobe = "ffprobe"
	}
	if c.secureCookies, err = envBool(get, "OASA_SECURE_COOKIES", false); err != nil {
		return c, err
	}
	if c.autoStart, err = envBool(get, "OASA_AUTOSTART", true); err != nil {
		return c, err
	}
	if (c.whisperCLI == "") != (c.whisperModel == "") {
		return c, errors.New("OASA_WHISPER_CLI and OASA_WHISPER_MODEL must be configured together")
	}
	if threads := get("OASA_WHISPER_THREADS"); threads != "" {
		if c.whisperThreads, err = strconv.Atoi(threads); err != nil || c.whisperThreads < 1 || c.whisperThreads > 256 {
			return c, errors.New("OASA_WHISPER_THREADS must be between 1 and 256")
		}
	}
	if (c.transcribeURL == "") != (c.transcribeKey == "") || (c.transcribeURL == "") != (c.transcribeModel == "") {
		return c, errors.New("OASA_TRANSCRIBE_API_URL, OASA_TRANSCRIBE_API_KEY and OASA_TRANSCRIBE_API_MODEL must be configured together")
	}
	if c.transcription, err = parseTranscriptionSettings(get); err != nil {
		return c, err
	}
	if c.llm, err = parseLLMSettings(get); err != nil {
		return c, err
	}
	if c.retentionDelete, err = envBool(get, "OASA_RETENTION_DELETE", false); err != nil {
		return c, err
	}
	if c.archiveRemoteDelete, err = envBool(get, "OASA_ARCHIVE_REMOTE_DELETE", false); err != nil {
		return c, err
	}
	if c.telegramManage, err = envBool(get, "OASA_TELEGRAM_MANAGE", false); err != nil {
		return c, err
	}
	if c.telegramAllowSecrets, err = envBool(get, "OASA_TELEGRAM_ALLOW_SECRETS", false); err != nil {
		return c, err
	}
	if c.minFree, err = server.ParseMinFree(get("OASA_DISK_MIN_FREE")); err != nil {
		return c, err
	}
	if c.language, err = i18n.Parse(get("OASA_LANGUAGE")); err != nil {
		return c, errors.New("OASA_LANGUAGE must be one of: " + strings.Join(i18n.Codes(), ", "))
	}
	c.encoderEffort = strings.ToLower(strings.TrimSpace(get("OASA_ENCODER_EFFORT")))
	if c.encoderEffort == "" {
		c.encoderEffort = "auto"
	}
	if c.encoderEffort != "auto" {
		level, err := strconv.Atoi(c.encoderEffort)
		if err == nil {
			_, err = recorder.FixedEffort(level)
		}
		if err != nil {
			return c, errors.New("OASA_ENCODER_EFFORT must be auto or a number from 0 to 10")
		}
	}
	c.limits.MaxCPUPercent = 80
	for key, target := range map[string]*int64{"OASA_MAX_RECORDERS": nil, "OASA_MAX_INPUT_KBPS": &c.limits.MaxInputKbps} {
		value := get(key)
		if value == "" {
			continue
		}
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number < 0 || number > 1_000_000 {
			return c, fmt.Errorf("%s must be a whole number from 0 (no limit) to 1000000", key)
		}
		if target == nil {
			c.limits.MaxRecorders = int(number)
		} else {
			*target = number
		}
	}
	if value := get("OASA_MAX_RECORDER_CPU"); value != "" {
		percent, err := oasasettings.ParseNumber(value, 0, 100)
		if err != nil {
			return c, errors.New("OASA_MAX_RECORDER_CPU must be a percentage from 0 (no limit) to 100")
		}
		c.limits.MaxCPUPercent = percent
	}
	c.archiveCollection = internetarchive.DefaultCollection
	if value := get("OASA_ARCHIVE_COLLECTION"); value != "" {
		if !internetarchive.ValidCollection(value) {
			return c, errors.New("OASA_ARCHIVE_COLLECTION must be an Archive.org collection identifier, e.g. opensource_audio")
		}
		c.archiveCollection = value
	}
	c.dailyGrace = 2 * time.Hour
	if value := get("OASA_ARCHIVE_DAILY_GRACE"); value != "" {
		if c.dailyGrace, err = time.ParseDuration(value); err != nil || c.dailyGrace < 0 || c.dailyGrace > 48*time.Hour {
			return c, errors.New("OASA_ARCHIVE_DAILY_GRACE must be a duration between 0s and 48h, e.g. 2h")
		}
	}
	c.archiveUpdateDays, c.archiveMetadataLimit, c.archiveDailyFileCap, c.archiveMinKbps = 14, 50, 1000, 200
	for _, n := range []struct {
		key              string
		target           *int
		minimum, maximum int
	}{{"OASA_ARCHIVE_UPDATE_DAYS", &c.archiveUpdateDays, 0, 365}, {"OASA_ARCHIVE_METADATA_LIMIT", &c.archiveMetadataLimit, 0, 1000},
		{"OASA_ARCHIVE_DAILY_FILE_CAP", &c.archiveDailyFileCap, 1, 4500}, {"OASA_ARCHIVE_MIN_KBPS", &c.archiveMinKbps, 8, 1000000}} {
		if value := get(n.key); value != "" {
			number, err := strconv.Atoi(value)
			if err != nil || number < n.minimum || number > n.maximum {
				return c, fmt.Errorf("%s must be a whole number from %d to %d", n.key, n.minimum, n.maximum)
			}
			*n.target = number
		}
	}
	c.hourGrace, c.archiveMinInterval, c.archiveItemSpacing = 15*time.Minute, 30*time.Second, 2*time.Minute
	for _, d := range []struct {
		key, example string
		target       *time.Duration
		maximum      time.Duration
		limit        string
	}{{"OASA_ARCHIVE_HOUR_GRACE", "15m", &c.hourGrace, 6 * time.Hour, "6h"},
		{"OASA_ARCHIVE_MIN_INTERVAL", "30s", &c.archiveMinInterval, time.Hour, "1h"},
		{"OASA_ARCHIVE_ITEM_SPACING", "2m", &c.archiveItemSpacing, 6 * time.Hour, "6h"}} {
		if value := get(d.key); value != "" {
			parsed, err := time.ParseDuration(value)
			if err != nil || parsed < 0 || parsed > d.maximum {
				return c, fmt.Errorf("%s must be a duration between 0s and %s, e.g. %s", d.key, d.limit, d.example)
			}
			*d.target = parsed
		}
	}
	if c.streamFinder, err = envBool(get, "OASA_STREAM_FINDER", true); err != nil {
		return c, err
	}
	if c.streamFinderPrivate, err = envBool(get, "OASA_STREAM_FINDER_ALLOW_PRIVATE", false); err != nil {
		return c, err
	}
	// track-stats: read at request time; only validated here.
	if _, err = envBool(get, "OASA_TRACK_STATS", false); err != nil {
		return c, err
	}
	if c.streamDirectories, err = directories(get("OASA_STREAM_DIRECTORIES")); err != nil {
		return c, err
	}
	if c.scraperUserAgent, err = useragent.Normalize(get("OASA_SCRAPER_USER_AGENT")); err != nil {
		return c, errors.New("OASA_SCRAPER_USER_AGENT must be at most 256 printable ASCII characters without line breaks")
	}
	if c.epg, err = envBool(get, "OASA_EPG", true); err != nil {
		return c, err
	}
	if c.archiveIndexes, err = envBool(get, "OASA_ARCHIVE_INDEXES", true); err != nil {
		return c, err
	}
	if c.epgPrivate, err = envBool(get, "OASA_EPG_ALLOW_PRIVATE", false); err != nil {
		return c, err
	}
	c.epgRefresh = 6 * time.Hour
	if value := strings.TrimSpace(get("OASA_EPG_REFRESH")); value != "" {
		if c.epgRefresh, err = time.ParseDuration(value); err != nil || c.epgRefresh < 15*time.Minute || c.epgRefresh > 168*time.Hour {
			return c, errors.New("OASA_EPG_REFRESH must be a duration between 15m and 168h, e.g. 6h")
		}
	}
	c.epgDaysAhead = 2
	if value := strings.TrimSpace(get("OASA_EPG_DAYS_AHEAD")); value != "" {
		if c.epgDaysAhead, err = strconv.Atoi(value); err != nil || c.epgDaysAhead < 0 || c.epgDaysAhead > 14 {
			return c, errors.New("OASA_EPG_DAYS_AHEAD must be a whole number from 0 to 14")
		}
	}
	if c.onlinestreamUA, err = useragent.Normalize(get("OASA_ONLINESTREAM_USER_AGENT")); err != nil {
		return c, errors.New("OASA_ONLINESTREAM_USER_AGENT may contain only printable ASCII characters, at most 256")
	}
	if c.rates, err = oasalimits.Parse(get); err != nil {
		return c, err
	}
	if c.usage, err = usage.Parse(get); err != nil {
		return c, err
	}
	if c.tuning, err = parseTuning(get); err != nil {
		return c, err
	}
	if (c.archiveAccess == "") != (c.archiveSecret == "") {
		return c, errors.New("both Archive.org keys must be configured together")
	}
	if c.publicURL != "" {
		u, err := url.Parse(c.publicURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return c, errors.New("OASA_PUBLIC_URL must be an HTTPS origin")
		}
		c.publicURL = strings.TrimSuffix(u.String(), "/")
	}
	if c.backendSecret != "" && !c.secureCookies {
		return c, errors.New("backend proxy mode requires OASA_SECURE_COOKIES=true")
	}
	if c.stations, err = server.ParseStationSpecs(get("OASA_STATIONS")); err != nil {
		return c, err
	}
	if c.observer, err = observerSettings(get); err != nil {
		return c, err
	}
	if c.destinations, err = destination.FromLookup(get); err != nil {
		return c, err
	}
	if err := checkStationDestinations(c); err != nil {
		return c, err
	}
	if err := backupSettings(&c, get); err != nil {
		return c, err
	}
	c.telegramMode = strings.ToLower(strings.TrimSpace(get("OASA_TELEGRAM_MODE")))
	if c.telegramMode == "" {
		c.telegramMode = "webhook"
	}
	if c.telegramMode != "webhook" && c.telegramMode != "polling" {
		return c, errors.New("OASA_TELEGRAM_MODE must be polling or webhook")
	}
	c.telegramWebhookURL = strings.TrimSpace(get("OASA_TELEGRAM_WEBHOOK_URL"))
	if c.telegramWebhookURL != "" {
		u, err := url.Parse(c.telegramWebhookURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return c, errors.New("OASA_TELEGRAM_WEBHOOK_URL must be an HTTPS URL")
		}
	}
	c.telegramDownloads = strings.ToLower(strings.TrimSpace(get("OASA_TELEGRAM_DOWNLOADS")))
	if c.telegramDownloads == "" {
		c.telegramDownloads = "admins"
	}
	if c.telegramDownloads != "off" && c.telegramDownloads != "admins" && c.telegramDownloads != "users" {
		return c, errors.New("OASA_TELEGRAM_DOWNLOADS must be off, admins or users")
	}
	c.telegramFileLimit = telegram.MaxFileBytes
	if value := strings.TrimSpace(get("OASA_TELEGRAM_FILE_LIMIT_MB")); value != "" {
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number < 1 || number > 50 {
			return c, errors.New("OASA_TELEGRAM_FILE_LIMIT_MB must be a whole number from 1 to 50")
		}
		c.telegramFileLimit = number * 1_000_000
	}
	c.telegramDailyFiles = 1000 * 1_000_000
	if value := strings.TrimSpace(get("OASA_TELEGRAM_DAILY_FILES_MB")); value != "" {
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number < 0 || number > 1_000_000 {
			return c, errors.New("OASA_TELEGRAM_DAILY_FILES_MB must be a whole number from 0 (no limit) to 1000000")
		}
		c.telegramDailyFiles = number * 1_000_000
	}
	if c.telegramToken == "" && (c.telegramSecret != "" || c.telegramUsers != "" || c.telegramChats != "" ||
		c.telegramAdmins != "" || c.telegramBot != "" || c.telegramWorkerSecret != "" || c.telegramAlertChats != "") {
		return c, errors.New("Telegram configuration requires a bot token")
	}
	if c.telegramToken != "" {
		if err := checkTelegram(c); err != nil {
			return c, err
		}
	}
	return c, nil
}

// checkTelegram validates the bot settings that startup needs, so a bad
// combination is refused when it is saved rather than when it is applied.
func checkTelegram(c config) error {
	if _, err := telegram.NewClient(c.telegramToken); err != nil {
		return errors.New("OASA_TELEGRAM_TOKEN is not a valid bot token")
	}
	users, err := parseIDs(c.telegramUsers, true)
	if err != nil || len(users) == 0 {
		return errors.New("OASA_TELEGRAM_USERS must list at least one numeric user ID")
	}
	chats, err := parseIDs(c.telegramChats, false)
	if err != nil || len(chats) == 0 {
		return errors.New("OASA_TELEGRAM_CHATS must list at least one numeric chat ID")
	}
	admins, err := parseIDs(c.telegramAdmins, true)
	if err != nil {
		return errors.New("OASA_TELEGRAM_ADMINS must be numeric user IDs")
	}
	for admin := range admins {
		if !users[admin] {
			return errors.New("Telegram admins must also be allowed users")
		}
	}
	alertChats, err := parseIDs(c.telegramAlertChats, false)
	if err != nil {
		return errors.New("OASA_TELEGRAM_ALERT_CHATS must be numeric chat IDs")
	}
	for chat := range alertChats {
		if !chats[chat] {
			return errors.New("Telegram alert chats must also be allowed chats")
		}
	}
	if c.telegramMode == "webhook" && !telegramSecret.MatchString(c.telegramSecret) {
		return errors.New("webhook mode needs OASA_TELEGRAM_SECRET: 16-256 letters, digits, - or _")
	}
	if c.telegramWorkerSecret != "" && (len(c.telegramWorkerSecret) < 32 || c.telegramWorkerSecret == c.telegramSecret ||
		strings.ContainsAny(c.telegramWorkerSecret, " \t\r\n")) {
		return errors.New("OASA_TELEGRAM_WORKER_SECRET must have at least 32 characters and differ from the webhook secret")
	}
	return nil
}

// checkStartup makes the checks of run that settingsFrom leaves out: the
// programs and files must exist on this machine, and the clients must accept
// their settings. The settings page and its import use it, because a value
// that the next run refuses would make that run ignore every saved setting.
// The import first leaves out the paths that this machine does not have. It is
// not part of settingsFrom, so that such a value never stops a restore.
func checkStartup(c config) error {
	for _, tool := range []struct{ key, path string }{{"OASA_FFMPEG", c.ffmpeg}, {"OASA_FFPROBE", c.ffprobe}} {
		if _, err := exec.LookPath(tool.path); err != nil {
			return fmt.Errorf("%s: the program cannot be found or run", tool.key)
		}
	}
	if c.whisperCLI != "" {
		if _, err := transcribe.NewWhisperCPP(c.whisperCLI, c.whisperModel, c.whisperThreads); err != nil {
			return errors.New("OASA_WHISPER_CLI must be a program and OASA_WHISPER_MODEL a model file that exist on this machine")
		}
	}
	if c.transcribeURL != "" {
		if _, err := transcribe.NewOpenAICompatible(c.transcribeURL, c.transcribeKey, c.transcribeModel); err != nil {
			return errors.New("OASA_TRANSCRIBE_API_URL must be an HTTPS address without credentials or query, OASA_TRANSCRIBE_API_KEY " +
				"8 to 512 characters without spaces and OASA_TRANSCRIBE_API_MODEL at most 128 characters")
		}
	}
	if t := c.transcription; t.workersAccount != "" {
		if _, err := llm.NewWorkersAI(t.workersAccount, t.workersToken, c.llm.workersModel, c.llm.translateModel, nil); err != nil {
			return errors.New("OASA_LLM_MODEL_WORKERS_AI and OASA_LLM_TRANSLATE_MODEL_WORKERS_AI must be Workers AI model names, which start with @")
		}
	}
	if c.archiveAccess != "" {
		if _, err := internetarchive.New(c.archiveAccess, c.archiveSecret); err != nil {
			return errors.New("OASA_ARCHIVE_ACCESS_KEY must not contain a colon")
		}
	}
	if c.backendSecret != "" {
		if _, err := server.BackendHandler(http.NotFoundHandler(), c.backendSecret); err != nil {
			return errors.New("OASA_BACKEND_SECRET must have 32 to 256 letters, digits, - or _")
		}
	}
	if c.telegramToken != "" && c.telegramMode == "webhook" && c.telegramWorkerSecret != "" {
		if _, err := telegram.WorkerHandler(&telegram.Inbox{}, c.telegramWorkerSecret); err != nil {
			return errors.New("OASA_TELEGRAM_WORKER_SECRET must have 32 to 256 characters without spaces")
		}
	}
	return nil
}

// checkStationDestinations refuses OASA_STATIONS rules that copy to an
// unconfigured destination, or that delete files after an FTP copy that is
// only checked by size.
func checkStationDestinations(c config) error {
	for i, spec := range c.stations {
		if spec.Archive == nil {
			continue
		}
		for _, name := range spec.Archive.Destinations {
			store := c.destinations[name]
			if store == nil {
				return fmt.Errorf("OASA_STATIONS station %d: destination %s is not configured", i+1, name)
			}
			if store.Info().Grade == destination.GradeSize && (spec.Archive.DeleteRecordings || !spec.Archive.KeepDayFiles) {
				return fmt.Errorf("OASA_STATIONS station %d: deleting after a copy to %s needs checksum verification; "+
					"set \"keep_day_files\": true without delete_recordings, or set OASA_FTP_VERIFY=download", i+1, name)
			}
		}
	}
	return nil
}

// backupSettings reads and checks the backup, restore and offload
// settings. A missing destination is reported at run time instead, so
// recording never stops because of it.
func backupSettings(c *config, get func(string) string) error {
	var err error
	name := func(key string) (string, error) {
		value := strings.TrimSpace(get(key))
		if value != "" && value != destination.NameS3 && value != destination.NameFTP {
			return "", fmt.Errorf("%s must be s3, ftp or empty", key)
		}
		return value, nil
	}
	if c.backupDestination, err = name("OASA_BACKUP_DESTINATION"); err != nil {
		return err
	}
	if c.offloadDestination, err = name("OASA_OFFLOAD_DESTINATION"); err != nil {
		return err
	}
	c.backupKey = get("OASA_BACKUP_KEY")
	if c.backupDestination != "" && (len(c.backupKey) < backup.MinKeyLength || strings.ContainsAny(c.backupKey, " \t\r\n")) {
		return errors.New("backups need OASA_BACKUP_KEY: at least 32 characters without spaces (the backup holds password hashes and saved credentials)")
	}
	c.backupInterval = 6 * time.Hour
	if value := strings.TrimSpace(get("OASA_BACKUP_INTERVAL")); value != "" {
		if c.backupInterval, err = time.ParseDuration(value); err != nil || c.backupInterval < 15*time.Minute || c.backupInterval > 168*time.Hour {
			return errors.New("OASA_BACKUP_INTERVAL must be a duration between 15m and 168h, e.g. 6h")
		}
	}
	c.backupKeep = 7
	if value := strings.TrimSpace(get("OASA_BACKUP_KEEP")); value != "" {
		if c.backupKeep, err = strconv.Atoi(value); err != nil || c.backupKeep < 2 || c.backupKeep > 365 {
			return errors.New("OASA_BACKUP_KEEP must be a whole number from 2 to 365")
		}
	}
	if c.backupOnShutdown, err = envBool(get, "OASA_BACKUP_ON_SHUTDOWN", true); err != nil {
		return err
	}
	if c.restoreFrom = strings.TrimSpace(get("OASA_RESTORE_FROM")); c.restoreFrom != "" {
		_, key, err := backup.ParseRestoreFrom(c.restoreFrom)
		if err != nil {
			return err
		}
		// Saved settings are not available before a restore.
		if key != "config" && !backup.IsConfigKey(key) && len(os.Getenv("OASA_BACKUP_KEY")) < backup.MinKeyLength {
			return errors.New("OASA_RESTORE_FROM needs OASA_BACKUP_KEY in the environment")
		}
	}
	for key, target := range map[string]*bool{"OASA_OFFLOAD_DELETE_LOCAL": &c.offloadDeleteLocal,
		"OASA_OFFLOAD_DELETE_REMOTE": &c.offloadDeleteRemote, "OASA_OFFLOAD_BACKFILL": &c.offloadBackfill} {
		if *target, err = envBool(get, key, false); err != nil {
			return err
		}
		if *target && c.offloadDestination == "" {
			return fmt.Errorf("%s needs OASA_OFFLOAD_DESTINATION", key)
		}
	}
	c.offloadLocalKeep = time.Hour
	if value := strings.TrimSpace(get("OASA_OFFLOAD_LOCAL_KEEP")); value != "" {
		if c.offloadLocalKeep, err = time.ParseDuration(value); err != nil || c.offloadLocalKeep < 0 || c.offloadLocalKeep > 720*time.Hour {
			return errors.New("OASA_OFFLOAD_LOCAL_KEEP must be a duration between 0s and 720h, e.g. 1h")
		}
	}
	c.offloadCache = 1 << 30
	if value := strings.TrimSpace(get("OASA_OFFLOAD_CACHE")); value != "" {
		if c.offloadCache, err = server.ParseSize(value); err != nil {
			return errors.New("OASA_OFFLOAD_CACHE must be a size of at least 64MiB, e.g. 1GiB")
		}
	}
	return nil
}

var telegramSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

func parseIDs(value string, positive bool) (map[int64]bool, error) {
	result := make(map[int64]bool)
	if value == "" {
		return result, nil
	}
	for _, field := range strings.Split(value, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
		if err != nil || id == 0 || positive && id < 0 {
			return nil, errors.New("invalid Telegram ID list")
		}
		result[id] = true
	}
	return result, nil
}

// directories parses OASA_STREAM_DIRECTORIES: unset means every supported
// directory, "none" disables directory search.
func directories(value string) ([]string, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	switch value {
	case "":
		return []string{"radio-browser", "rcast", "onlinestream"}, nil
	case "none":
		return nil, nil
	}
	var result []string
	seen := map[string]bool{}
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if field != "radio-browser" && field != "rcast" && field != "onlinestream" {
			return nil, errors.New("OASA_STREAM_DIRECTORIES accepts radio-browser, rcast, onlinestream or none")
		}
		if !seen[field] {
			seen[field] = true
			result = append(result, field)
		}
	}
	return result, nil
}

// encoderEffort returns the effort chooser for the recorders. "auto" measures
// this machine's Opus speed once at startup.
func encoderEffort(ctx context.Context, cfg config) (func(int) recorder.Effort, float64) {
	if cfg.encoderEffort != "auto" {
		level, _ := strconv.Atoi(cfg.encoderEffort)
		fixed, _ := recorder.FixedEffort(level)
		log.Printf("encoder effort: %s", fixed.Reason)
		return func(int) recorder.Effort { return fixed }, 0
	}
	adaptive, err := recorder.NewAdaptiveEffort(ctx, cfg.ffmpeg)
	if err != nil {
		log.Printf("encoder benchmark failed, assuming a slow machine: %v", err)
	} else {
		log.Printf("encoder benchmark: %d cores, Opus level 10 runs %.0fx real time on one core", adaptive.Cores, adaptive.Speed)
	}
	return adaptive.For, adaptive.Speed
}

func envBool(get func(string) string, key string, fallback bool) (bool, error) {
	value := get(key)
	if value == "" {
		return fallback, nil
	}
	result, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return result, nil
}

// startupSettings returns the environment configuration. If that is not
// valid on its own but is together with the settings saved in the web
// interface, it returns the effective configuration.
func startupSettings() (config, error) {
	cfg, envErr := settings()
	if envErr == nil || cfg.storage == "" {
		return cfg, envErr
	}
	saved, err := readSettings(context.Background(), cfg.storage)
	if err != nil || len(saved) == 0 {
		return cfg, envErr
	}
	effective, err := settingsFrom(oasasettings.Effective(saved, os.Getenv))
	if err != nil {
		return cfg, envErr
	}
	effective.saved = saved
	log.Printf("the environment alone is not a valid configuration (%v); starting with the saved settings", envErr)
	return effective, nil
}

func main() {
	// Needs no settings, so it also answers when they are broken.
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println("oasa", server.Version())
		return
	}
	cfg, err := startupSettings()
	if err == nil && len(os.Args) > 1 && os.Args[1] == "config" {
		err = configCommand(context.Background(), cfg, os.Args[2:], os.Stdout)
	} else if err == nil && len(os.Args) > 1 && os.Args[1] == "repair-flac" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		// The command runs FFmpeg and ffprobe, so it needs the paths that the
		// worker uses.
		effective, problem := withSavedSettings(ctx, cfg)
		if problem != "" {
			log.Print(problem)
		}
		err = repairFLACCommand(ctx, effective, os.Args[2:], os.Stdout)
	} else if err == nil && len(os.Args) > 1 && os.Args[1] == "backup" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = localBackup(ctx, cfg, os.Args[2:], time.Now(), os.Stdout)
	} else if err == nil && len(os.Args) == 3 && os.Args[1] == "move-storage" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = moveStorage(ctx, cfg, os.Args[2], os.Stdout)
	} else if err == nil && len(os.Args) == 3 && os.Args[1] == "delete-old-storage" {
		err = deleteOldStorage(context.Background(), cfg, os.Args[2], os.Stdin, os.Stdout)
	} else if err == nil && len(os.Args) == 2 && (os.Args[1] == "add-user" || os.Args[1] == "remove-user") {
		err = userCommand(context.Background(), cfg, os.Args[1], os.Stdout)
	} else if err == nil && len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "migrate-user" {
			err = errors.New("usage: oasa [version | backup DIR [--keep N] | migrate-user | add-user | remove-user | repair-flac [--apply] | move-storage NEWDIR | delete-old-storage OLDDIR | config export [--include-secrets] | config import FILE [--dry-run]]")
		} else {
			err = migrateUser(cfg)
			if err == nil {
				log.Print("legacy user migrated")
			}
		}
	} else if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = serve(ctx, cfg)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

// readSettings reads the settings saved in the web interface. It waits while
// another writer keeps the database locked: that says nothing about the
// settings, and the environment alone would turn off what they configure.
func readSettings(ctx context.Context, storage string) (map[string]string, error) {
	for {
		saved, err := server.ReadSettings(ctx, storage)
		if !server.DatabaseBusy(err) || ctx.Err() != nil {
			return saved, err
		}
		log.Printf("reading the saved settings: %v; trying again", err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

// withSavedSettings returns the configuration with the settings saved in the
// web interface. If they cannot be used, it returns envCfg and the reason.
func withSavedSettings(ctx context.Context, envCfg config) (config, string) {
	saved, err := readSettings(ctx, envCfg.storage)
	if err != nil {
		return envCfg, "The saved settings cannot be read; the environment settings are used: " + err.Error()
	}
	if len(saved) == 0 {
		return envCfg, ""
	}
	cfg, err := settingsFrom(oasasettings.Effective(saved, os.Getenv))
	if err != nil {
		return envCfg, "The saved settings are invalid; the environment settings are used: " + err.Error()
	}
	cfg.saved = saved
	return cfg, ""
}

// serve runs the worker with the effective settings (saved in the web
// interface, then the environment, then defaults) and starts it again when
// the settings page applies changes. If the saved settings are invalid or
// fail at startup, it runs with the environment alone and reports why.
func serve(ctx context.Context, envCfg config) (result error) {
	log.Printf("OASA %s starting", server.Version())
	if err := restoreIfNeeded(ctx, envCfg); err != nil {
		return err
	}
	// Held from before the database is first opened until the last run has
	// ended, restarts included.
	lock, err := server.AcquireLock(envCfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	var previous *server.Server
	var startupError error // of the saved settings; nil: use them
	for {
		cfg, loadError := envCfg, ""
		if startupError == nil {
			cfg, loadError = withSavedSettings(ctx, envCfg)
		} else {
			loadError = "The saved settings failed at startup; the environment settings are used. The reason given: " + startupError.Error()
		}
		if loadError != "" {
			log.Print(loadError)
		}
		listener, err := net.Listen("tcp", cfg.listen)
		if err != nil && cfg.listen != envCfg.listen {
			loadError = "The saved listen address cannot be used (" + err.Error() + "); the environment settings are used"
			log.Print(loadError)
			cfg = envCfg
			listener, err = net.Listen("tcp", cfg.listen)
		}
		if err != nil {
			return err
		}
		runCtx, cancel := context.WithCancel(ctx)
		var restarting atomic.Bool
		started := time.Now()
		err = run(runCtx, cfg, listener, runHooks{locked: true, loadError: loadError, previous: &previous,
			restart: func() { restarting.Store(true); cancel() }, restarting: restarting.Load})
		cancel()
		listener.Close()
		switch {
		case ctx.Err() != nil:
			return err
		case restarting.Load():
			if err != nil {
				log.Printf("stopping for the settings change: %v", err)
			}
			log.Printf("applying the saved settings")
			startupError = nil
		case server.DatabaseBusy(err):
			// The settings are not at fault: start again with the same ones.
			log.Printf("starting: %v; trying again", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
		case err != nil && startupError == nil && loadError == "" && time.Since(started) < time.Minute:
			startupError = err
		default:
			return err
		}
	}
}

func migrateUser(cfg config) (result error) {
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	db, err := server.OpenDatabase(context.Background(), cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	return server.MigrateLegacyUser(context.Background(), db, os.Getenv("OASA_LEGACY_IDENTIFIER"),
		os.Getenv("OASA_LEGACY_PASSWORD"), os.Getenv("OASA_NEW_PASSWORD"))
}

// runHooks connect one run to the settings loop in main.
type runHooks struct {
	// locked means that the caller holds the storage lock.
	locked bool
	// restart applies saved settings by ending this run; main starts the
	// next one.
	restart   func()
	loadError string
	// previous is the server of the last run, whose sessions are kept.
	previous **server.Server
	// restarting reports an in-process settings restart, which skips the
	// shutdown backup.
	restarting func() bool
}

// staleTemporaryFiles match, below the storage directory, the temporary
// copies that only their creator removes, so a killed process leaves them.
var staleTemporaryFiles = []string{
	".restore-*.db*", ".restore-*.enc", // a database backup being restored
	"recordings/*/.hydrate-*", "recordings/*/run-*/.hydrate-*", "recordings/*/offloaded/*/*/*/.hydrate-*", // a segment being downloaded
	"recordings/*/run-*/.final-*.flac", // a finished FLAC segment being rewritten
	"exports/daily/*/.tag-*",           // a day file being tagged
	"exports/.archiver-export-*",       // a clip being made
	"exports/.archiver-copy-*",         // the parts of a clip in the original format
	"exports/.tag-*",                   // a clip being tagged
	"exports/.transcribe-plan/piece-*", // audio being checked for speech
}

// removeStaleTemporaryFiles removes what a killed process left behind. It
// must run under the storage lock and before the recorders and workers: a
// file in use cannot be told by its age, because a download sets the
// segment's original time on it.
func removeStaleTemporaryFiles(storage string) {
	removed := 0
	for _, pattern := range staleTemporaryFiles {
		names, _ := fs.Glob(os.DirFS(storage), pattern)
		for _, name := range names {
			path := filepath.Join(storage, name)
			if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() && !info.IsDir() {
				continue
			}
			if err := os.RemoveAll(path); err != nil {
				log.Printf("removing a temporary file of an interrupted run: %v", err)
				continue
			}
			removed++
		}
	}
	if removed > 0 {
		log.Printf("removed %d temporary files of an interrupted run", removed)
	}
}

func run(ctx context.Context, cfg config, listener net.Listener, hooks runHooks) (result error) {
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return errors.New("experimental server only listens on a loopback address")
	}
	for _, binary := range []string{cfg.ffmpeg, cfg.ffprobe} {
		if _, err := exec.LookPath(binary); err != nil {
			return fmt.Errorf("media tool %q is unavailable: %w", binary, err)
		}
	}
	if !hooks.locked {
		lock, err := server.AcquireLock(cfg.storage)
		if err != nil {
			return err
		}
		defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	}
	if to, moved, err := server.MovedTo(cfg.storage); err != nil {
		return err
	} else if moved {
		return fmt.Errorf("this data directory was moved to %s; set OASA_STORAGE to it (or delete .oasa-moved-to.json to keep using this copy)", to)
	}
	db, err := server.OpenDatabase(ctx, cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	if err := server.Bootstrap(ctx, db, cfg.adminID, cfg.adminPassword); err != nil {
		return err
	}
	recordings, exports := filepath.Join(cfg.storage, "recordings"), filepath.Join(cfg.storage, "exports")
	for _, dir := range []string{recordings, exports} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	removeStaleTemporaryFiles(cfg.storage)
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	manager := recorder.NewManager(workerCtx, db, recordings, cfg.ffmpeg, cfg.ffprobe)
	var opusSpeed float64
	manager.Effort, opusSpeed = encoderEffort(workerCtx, cfg)
	manager.Limits = cfg.limits
	manager.AllowPrivate = cfg.streamFinderPrivate
	app := server.New(db, recordings, exports, cfg.secureCookies)
	cfg.tuning.apply(app, manager)
	app.FFmpeg, app.FFprobe, app.Recorders = cfg.ffmpeg, cfg.ffprobe, manager
	app.Storage = cfg.storage
	configureBackups(app, cfg)
	// New segments wake the offload worker; a failing destination never
	// affects recording.
	manager.OnIndexed = func(int64) { app.WakeOffload() }
	app.Language = cfg.language
	app.Limits = installLimits(cfg)
	// usage-caps: one meter counts what OASA receives, sends and stores; the
	// recorders, the destinations, Archive.org uploads, the web fetchers,
	// the responses and Telegram documents all report to it.
	app.Usage = server.NewUsageMeter(db, cfg.usage)
	app.Usage.OnHeld = app.Limits.NoteCapHeld
	manager.StartGate = app.Usage.StartGate
	for _, store := range cfg.destinations {
		if metered, ok := store.(destination.Meterable); ok {
			metered.SetMeter(app.Usage)
		}
	}
	app.Settings = &server.SettingsHooks{Restart: hooks.restart, LoadError: hooks.loadError,
		Running: oasasettings.Lookup(cfg.saved, os.Getenv),
		Validate: func(get func(string) string) error {
			if (strings.TrimSpace(get("OASA_WORKERS_AI_ACCOUNT")) == "") != (get("OASA_WORKERS_AI_TOKEN") == "") {
				return errors.New("OASA_WORKERS_AI_ACCOUNT and OASA_WORKERS_AI_TOKEN must be configured together")
			}
			c, err := settingsFrom(get)
			if err != nil {
				return err
			}
			return checkStartup(c)
		}}
	if hooks.previous != nil {
		app.AdoptSessions(*hooks.previous)
		*hooks.previous = app
	}
	app.OpusSpeed = opusSpeed
	app.DeclaredSlugs = make(map[string]bool, len(cfg.stations))
	for _, spec := range cfg.stations {
		app.DeclaredSlugs[spec.Slug] = true
	}
	app.DailyGrace = cfg.dailyGrace
	app.ArchiveUpdates = server.ArchiveUpdatePolicy{Days: cfg.archiveUpdateDays, MetadataPerDay: cfg.archiveMetadataLimit, HourGrace: cfg.hourGrace}
	app.ArchivePacing = server.ArchivePacing{MinInterval: cfg.archiveMinInterval, ItemSpacing: cfg.archiveItemSpacing, DailyFileCap: cfg.archiveDailyFileCap,
		MinRateKbps: cfg.archiveMinKbps}
	app.MinFree, app.RetentionDelete = cfg.minFree, cfg.retentionDelete
	app.ArchiveIndexes = cfg.archiveIndexes
	app.ArchiveRemoteDelete, app.TelegramManage = cfg.archiveRemoteDelete, cfg.telegramManage
	if cfg.streamFinder {
		fetcher := streamfind.NewFetcher(cfg.streamFinderPrivate)
		// The scraping User-Agent is the finder's default for station pages
		// and directory APIs; a station form's User-Agent still wins.
		fetcher.Hosts = app.Limits.Hosts()
		fetcher.UserAgent = cfg.scraperUserAgent
		fetcher.OnBytes = app.Usage.InboundCounter("finder")
		app.StreamFinder = streamfind.NewFinder(fetcher, cfg.ffprobe, cfg.streamDirectories)
		app.StreamFinder.OnlinestreamUserAgent = cfg.onlinestreamUA
		app.StreamFinder.Parallel = app.Limits.Config().FinderParallel
	}
	if cfg.epg {
		filesDir := filepath.Join(cfg.storage, "epg")
		if err := os.MkdirAll(filesDir, 0700); err != nil {
			return err
		}
		// A separate fetcher, so the stream finder's private-network
		// setting does not apply to programme sources.
		fetcher := streamfind.NewFetcher(cfg.epgPrivate)
		fetcher.UserAgent = cfg.scraperUserAgent
		if fetcher.UserAgent == "" {
			fetcher.UserAgent = "oasa-epg/1.0"
		}
		// The same per-host bucket as the stream finder.
		fetcher.Hosts = app.Limits.Hosts()
		fetcher.OnBytes = app.Usage.InboundCounter("epg")
		app.EPG = &server.EPGConfig{Fetcher: fetcher, Refresh: cfg.epgRefresh, DaysAhead: cfg.epgDaysAhead, RetryMax: cfg.epgRetryMax, FilesDir: filesDir}
	}
	if cfg.archiveAccess != "" {
		client, err := internetarchive.New(cfg.archiveAccess, cfg.archiveSecret)
		if err != nil {
			return err
		}
		client.Throttle = app.Usage.CountUpload(archiveThrottle(app.Limits))
		client.Collection = cfg.archiveCollection
		app.Archive = client
		// Only a fingerprint of the access key is kept, to end an
		// authentication pause when the keys change.
		sum := sha256.Sum256([]byte(cfg.archiveAccess))
		app.ArchiveKeyFingerprint = hex.EncodeToString(sum[:8])
	}
	app.Destinations = make(map[string]server.Destination, len(cfg.destinations))
	destinationNames := make(map[string]bool, len(cfg.destinations))
	for name, store := range cfg.destinations {
		app.Destinations[name] = store
		// OASA_UPLOAD_KBPS is shared by the parallel uploads to this
		// destination (OASA_UPLOAD_PARALLEL).
		if throttle := app.Limits.UploadThrottle(name); throttle != nil {
			if limited, ok := store.(destination.Limitable); ok {
				limited.SetUploadLimit(throttle.Reader)
			}
		}
		destinationNames[name] = true
		info := store.Info()
		log.Printf("private copies: %s", info.Label)
		if name == destination.NameFTP && !info.Encrypted {
			log.Printf("FTP destination without TLS: the password and audio are sent unencrypted")
		}
	}
	app.Transcribers = make(map[string]transcribe.Engine)
	if cfg.whisperCLI != "" {
		engine, err := transcribe.NewWhisperCPP(cfg.whisperCLI, cfg.whisperModel, cfg.whisperThreads)
		if err != nil {
			return err
		}
		app.Transcribers["local"] = engine
	}
	if cfg.transcribeURL != "" {
		engine, err := transcribe.NewOpenAICompatible(cfg.transcribeURL, cfg.transcribeKey, cfg.transcribeModel)
		if err != nil {
			return err
		}
		app.Transcribers["cloud"] = engine
		log.Printf("external transcription is configured: audio of requested ranges is sent to the configured provider")
	}
	if err := setupTranscription(app, db, cfg); err != nil {
		return err
	}
	if err := setupLLM(app, cfg); err != nil {
		return err
	}
	var inbox *telegram.Inbox
	var dispatcher *telegram.Dispatcher
	var poller *telegram.Poller
	var alerts server.LivenessNotifier
	if cfg.telegramToken != "" {
		users, err := parseIDs(cfg.telegramUsers, true)
		if err != nil {
			return err
		}
		chats, err := parseIDs(cfg.telegramChats, false)
		if err != nil {
			return err
		}
		admins, err := parseIDs(cfg.telegramAdmins, true)
		if err != nil {
			return err
		}
		for admin := range admins {
			if !users[admin] {
				return errors.New("Telegram admins must also be allowed users")
			}
		}
		inbox = &telegram.Inbox{DB: db, Secret: cfg.telegramSecret, BotName: cfg.telegramBot,
			AllowedUsers: users, AllowedChats: chats, Admins: admins, Polling: cfg.telegramMode == "polling", Downloads: cfg.telegramDownloads,
			LLMUsers: cfg.llm.users, AdminOnly: cfg.telegramAdminOnly}
		if err := inbox.Init(ctx); err != nil {
			return err
		}
		client, err := telegram.NewClient(cfg.telegramToken)
		if err != nil {
			return err
		}
		client.SetPacer(app.Limits.TelegramPacer())
		client.OnUpload = app.Usage.OutboundCounter("telegram")
		if app.LLM != nil {
			app.LLM.Notify = client.SendMessage
		}
		if cfg.telegramAlertChats != "" {
			alertChats, err := parseIDs(cfg.telegramAlertChats, false)
			if err != nil {
				return err
			}
			if alerts, err = telegram.NewAlerter(client, alertChats, chats); err != nil {
				return err
			}
		}
		webhookURL := cfg.telegramWebhookURL
		if webhookURL == "" && cfg.publicURL != "" {
			webhookURL = cfg.publicURL + "/telegram/webhook"
		}
		app.Telegram = &server.TelegramControl{Client: client, Mode: cfg.telegramMode, WebhookURL: webhookURL, Secret: cfg.telegramSecret}
		if alerts != nil {
			app.Telegram.Alerts = alerts
		}
		if cfg.telegramMode == "polling" {
			poller = &telegram.Poller{Inbox: inbox, Client: client}
			log.Printf("Telegram: polling for updates (no webhook is used)")
		}
		dispatcher = &telegram.Dispatcher{Inbox: inbox, Language: cfg.language, FileLimit: cfg.telegramFileLimit,
			RateLimit: app.Limits.Telegram(),
			Handler: &server.TelegramCommands{Recorders: manager, PublicURL: cfg.publicURL, Exports: exports, Language: cfg.language,
				Transcribers: app.Transcribers, FileLimit: cfg.telegramFileLimit, DailyBudget: cfg.telegramDailyFiles,
				Downloads: cfg.telegramDownloads, Limits: app.Limits, LLM: app.LLM, Destinations: destinationNames,
				Backups: func() bool { return app.Backups != nil }, Offload: func() bool { return app.Offload != nil },
				Manage: cfg.telegramManage, ArchiveRemoteDelete: cfg.archiveRemoteDelete,
				App: app, AllowSecrets: cfg.telegramAllowSecrets, ShareLinkLength: cfg.shareLinkLength,
				ClipFormat: cfg.clipFormat, ClipPadding: cfg.clipPadding}, Sender: client}
	}
	var appHandler http.Handler = app
	if cfg.backendSecret != "" {
		appHandler, err = server.BackendHandler(app, cfg.backendSecret)
		if err != nil {
			return err
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", appHandler)
	if inbox != nil && !inbox.Polling {
		mux.Handle("/telegram/webhook", server.ConfirmBackend(inbox, cfg.backendSecret))
		if cfg.telegramWorkerSecret != "" {
			worker, err := telegram.WorkerHandler(inbox, cfg.telegramWorkerSecret)
			if err != nil {
				return err
			}
			mux.Handle("/internal/telegram/enqueue", worker)
		}
	}
	if len(cfg.stations) > 0 {
		if err := server.SyncStations(ctx, db, cfg.stations, time.Now()); err != nil {
			return err
		}
		log.Printf("%d stations declared in OASA_STATIONS are in place", len(cfg.stations))
	}
	observerService, err := startObserver(ctx, cfg, db, app, manager)
	if err != nil {
		return err
	}
	if err := app.PrepareUsage(ctx); err != nil {
		log.Printf("usage caps: %v", err)
	}
	// A station with a saved start request is started here too, before the
	// workers: the daily archive waits for recorders that are recovering.
	rows, err := db.QueryContext(ctx, `SELECT s.id FROM stations s LEFT JOIN go_station_intents i ON i.station_id=s.id
		WHERE COALESCE(i.desired,s.auto_start AND ?)=1 AND s.id NOT IN (SELECT station_id FROM go_station_maintenance) ORDER BY s.id`, cfg.autoStart)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := manager.Start(id); err != nil {
			log.Printf("station %d could not start: %v", id, err)
			if errors.Is(err, recorder.ErrCapReached) || errors.Is(err, recorder.ErrCapacity) {
				// Refused only for now: with a saved start request it
				// is tried again until there is room.
				if err := server.KeepRecordingIntent(ctx, db, id); err != nil {
					log.Printf("station %d: the start request could not be saved: %v", id, err)
				}
			}
		}
	}
	if err := app.ResetUnservedJobs(ctx); err != nil && ctx.Err() == nil {
		log.Printf("interrupted jobs: %v", err)
	}
	// The error channel is sized from the list of workers, so a worker
	// added later can never block shutdown.
	workersToRun := []worker{
		{"daily archive", func() error { return app.RunDailyArchive(workerCtx, 30*time.Second) }},
		{"exports", func() error { return app.RunExports(workerCtx) }},
		{"recorder intents", func() error { return app.RunRecorderIntents(workerCtx) }},
		{"liveness", func() error { return app.RunLiveness(workerCtx, 30*time.Second, alerts) }},
		{"retention", func() error { return app.RunRetention(workerCtx, 2*time.Minute, time.Hour) }},
		{"management", func() error { return app.RunManagement(workerCtx) }},
	}
	if app.Archive != nil {
		workersToRun = append(workersToRun, worker{"archive uploads", func() error { return app.RunArchiveUploads(workerCtx) }})
	}
	if len(app.Transcribers) > 0 {
		workersToRun = append(workersToRun, worker{"transcripts", func() error { return app.RunTranscripts(workerCtx) }})
		workersToRun = append(workersToRun, worker{"transcription planner", func() error { return app.RunTranscriptionPlanner(workerCtx, time.Minute) }})
	}
	workersToRun = append(workersToRun, worker{"search index", func() error { return app.RunSearchIndex(workerCtx, 30*time.Second) }})
	if app.LLM != nil && len(app.LLM.Providers) > 0 {
		workersToRun = append(workersToRun, worker{"llm", func() error { return app.RunLLM(workerCtx) }})
		workersToRun = append(workersToRun, worker{"llm planner", func() error { return app.RunLLMPlanner(workerCtx, time.Minute) }})
	}
	if poller != nil {
		workersToRun = append(workersToRun, worker{"telegram poller", func() error { return poller.Run(workerCtx) }})
	}
	if dispatcher != nil {
		workersToRun = append(workersToRun, worker{"telegram dispatcher", func() error { return dispatcher.Run(workerCtx) }})
	}
	if app.EPG != nil {
		workersToRun = append(workersToRun, worker{"programme guide", func() error { return app.RunEPG(workerCtx, time.Minute) }})
	}
	if observerService != nil {
		workersToRun = append(workersToRun, worker{"server observer", func() error { return observerService.Run(workerCtx) }})
	}
	if pending, err := server.DestinationWorkPending(ctx, db); err != nil {
		return err
	} else if len(app.Destinations) > 0 || pending {
		workersToRun = append(workersToRun, worker{"destination uploads", func() error { return app.RunDestinationUploads(workerCtx) }})
	}
	if app.Backups != nil {
		workersToRun = append(workersToRun, worker{"backups", func() error { return app.RunBackups(workerCtx, alerts) }})
	}
	// Segments stored only at a destination are downloaded for playback and jobs
	// as long as it is configured; this worker also removes those copies again.
	if app.Offload != nil || len(app.Destinations) > 0 {
		workersToRun = append(workersToRun, worker{"offload", func() error { return app.RunOffload(workerCtx, alerts) }})
	}
	workersToRun = append(workersToRun, worker{"usage", func() error { return app.RunUsage(workerCtx, alerts) }})
	exits := make(chan workerExit, len(workersToRun))
	pending := make(map[string]bool, len(workersToRun))
	for _, w := range workersToRun {
		pending[w.name] = true
		go func() { exits <- workerExit{name: w.name, err: keepRunning(workerCtx, w)} }()
	}
	httpServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(listener) }()
	select {
	case <-ctx.Done():
	case result = <-serveErrors:
		if errors.Is(result, http.ErrServerClosed) {
			result = nil
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer shutdownCancel()
	stopErr := manager.StopAll(shutdownCtx)
	// Unfinished downloads and stalled players must not use up the time of
	// the workers and of the shutdown backup.
	httpCtx, httpCancel := context.WithTimeout(shutdownCtx, httpGrace)
	httpErr := httpServer.Shutdown(httpCtx)
	httpCancel()
	if errors.Is(httpErr, context.DeadlineExceeded) {
		log.Printf("closing the HTTP connections still open after %s", httpGrace)
		httpErr = httpServer.Close()
	}
	result = errors.Join(result, httpErr, stopErr)
	slow, workerErr := awaitWorkers(shutdownCtx, exits, pending)
	result = errors.Join(result, workerErr)
	if (len(slow) > 0 || stopErr != nil) && hooks.restarting != nil && hooks.restarting() {
		// An in-process settings restart starts the next run right after
		// this one returns: it must not overlap workers or recorders of this
		// run, so the slow ones are waited for (bounded) and named in the
		// log. A plain shutdown gives up below, as the process exits.
		if len(slow) > 0 {
			log.Printf("settings restart: waiting for slow workers: %s", strings.Join(slow, ", "))
		}
		if stopErr != nil {
			log.Printf("settings restart: waiting for slow recorders: %v", stopErr)
		}
		restartCtx, restartCancel := context.WithTimeout(context.Background(), restartGrace-shutdownGrace)
		stopErr = manager.StopAll(restartCtx)
		slow, workerErr = awaitWorkers(restartCtx, exits, pending)
		restartCancel()
		result = errors.Join(result, workerErr)
		if len(slow) > 0 || stopErr != nil {
			still := slow
			if stopErr != nil {
				still = append(still, stopErr.Error())
			}
			log.Printf("settings restart: still running after %s, starting the next run anyway: %s", restartGrace, strings.Join(still, "; "))
		}
	}
	if len(slow) > 0 {
		return errors.Join(result, shutdownCtx.Err())
	}
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := app.FlushUsage(flushCtx); err != nil {
		log.Printf("usage caps: %v", err)
	}
	flushCancel()
	// A best-effort backup after the recorders and queues stopped; not on an
	// in-process settings restart.
	if app.Backups != nil && (hooks.restarting == nil || !hooks.restarting()) {
		backupCtx, backupCancel := context.WithTimeout(shutdownCtx, 20*time.Second)
		if err := app.ShutdownBackup(backupCtx); err != nil {
			log.Printf("shutdown backup: %v", err)
		}
		backupCancel()
	}
	return result
}

// configureBackups sets up database backups and segment offload. A
// destination that is not configured is shown as an error in the status;
// recording continues.
func configureBackups(app *server.Server, cfg config) {
	store := func(name string) (destination.Store, error) {
		if s := cfg.destinations[name]; s != nil {
			return s, nil
		}
		return nil, fmt.Errorf("the destination %s is not configured", name)
	}
	if cfg.backupDestination != "" {
		s, err := store(cfg.backupDestination)
		if err != nil {
			log.Printf("backups: %v", err)
		}
		app.Backups = &server.BackupConfig{Store: s, Destination: cfg.backupDestination, Interval: cfg.backupInterval,
			Keep: cfg.backupKeep, Key: cfg.backupKey, OnShutdown: cfg.backupOnShutdown, Err: err}
	}
	app.OffloadCache = cfg.offloadCache
	if cfg.offloadDestination != "" {
		s, err := store(cfg.offloadDestination)
		if err != nil {
			log.Printf("offload: %v", err)
		}
		app.Offload = &server.OffloadConfig{Store: s, Destination: cfg.offloadDestination, DeleteLocal: cfg.offloadDeleteLocal,
			LocalKeep: cfg.offloadLocalKeep, CacheBytes: cfg.offloadCache, DeleteRemote: cfg.offloadDeleteRemote,
			Backfill: cfg.offloadBackfill, Err: err}
	}
}

// restoreRetry bounds the restore retries: back-off from first to most,
// for at most total.
var restoreRetry = struct{ first, most, total time.Duration }{5 * time.Second, time.Minute, 10 * time.Minute}

// restoreIfNeeded restores the database (or only the configuration) from
// OASA_RESTORE_FROM when the data directory has no database. It never
// replaces a database, and it never starts with a new, empty database while
// a restore fails: only a destination without backups allows a fresh start.
func restoreIfNeeded(ctx context.Context, cfg config) (result error) {
	if cfg.restoreFrom == "" {
		return nil
	}
	dest, key, err := backup.ParseRestoreFrom(cfg.restoreFrom)
	if err != nil {
		return err
	}
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	server.CleanRestoreStages(cfg.storage)
	missing, err := backup.DatabaseMissing(cfg.storage)
	if err != nil {
		return fmt.Errorf("restore refused: %w", err)
	}
	if !missing {
		return nil
	}
	stores, err := destination.FromLookup(os.Getenv)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	store := stores[dest]
	if store == nil {
		return fmt.Errorf("OASA_RESTORE_FROM names %s, which is not configured in the environment", dest)
	}
	validate := func(get func(string) string) error { _, err := settingsFrom(get); return err }
	configOnly := key == "config" || backup.IsConfigKey(key)
	wait := restoreRetry.first
	deadline := time.Now().Add(restoreRetry.total)
	for {
		if configOnly {
			var raw []byte
			var used string
			raw, used, err = backup.FetchConfig(ctx, store, key)
			if err == nil {
				err = server.RestoreConfigOnly(ctx, cfg.storage, raw, os.Getenv, validate)
				if err == nil {
					log.Printf("restore: configuration imported from %s:%s into a new database", dest, used)
					return nil
				}
				// A configuration that does not validate will not get better.
				return fmt.Errorf("restore: %w", err)
			}
		} else {
			var restored string
			restored, err = server.RestoreDatabase(ctx, store, dest, key, cfg.storage, os.Getenv("OASA_BACKUP_KEY"))
			if err == nil {
				log.Printf("restore: database restored from %s:%s", dest, restored)
				return nil
			}
		}
		switch {
		case errors.Is(err, backup.ErrNoBackup):
			log.Printf("restore: no backup found at %s, starting with a new database", dest)
			return nil
		case errors.Is(err, backup.ErrDatabaseExists):
			return fmt.Errorf("restore refused because the database appeared during restore: %w", err)
		}
		if ctx.Err() != nil || time.Now().Add(wait).After(deadline) {
			return fmt.Errorf("restore from %s failed; not starting without the database: %w", dest, err)
		}
		log.Printf("restore from %s failed, retrying in %s: %v", dest, wait, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, restoreRetry.most)
	}
}

// configCommand runs `oasa config export [--include-secrets]` and `oasa
// config import FILE [--dry-run]` on the data directory, offline.
func configCommand(ctx context.Context, cfg config, args []string, out io.Writer) (result error) {
	usage := errors.New("usage: oasa config export [--include-secrets] | oasa config import FILE [--dry-run]")
	if len(args) == 0 {
		return usage
	}
	var include, dryRun bool
	var file string
	switch {
	case args[0] == "export" && len(args) <= 2:
		if len(args) == 2 {
			if args[1] != "--include-secrets" {
				return usage
			}
			include = true
		}
	case args[0] == "import" && (len(args) == 2 || len(args) == 3):
		file = args[1]
		if len(args) == 3 {
			if args[2] != "--dry-run" {
				return usage
			}
			dryRun = true
		}
	default:
		return usage
	}
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	db, err := server.OpenDatabase(ctx, cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	if args[0] == "export" {
		doc, err := server.ExportConfig(ctx, db, include, time.Now())
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(doc)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	doc, err := server.ParseConfig(raw)
	if err != nil {
		return err
	}
	validate := func(get func(string) string) error { _, err := settingsFrom(get); return err }
	diff, err := server.ImportConfig(ctx, db, doc, dryRun, os.Getenv, validate, time.Now())
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(diff)
}

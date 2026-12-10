// The executable remains experimental pending sustained operational validation.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/internetarchive"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

type config struct {
	storage, listen, ffmpeg, ffprobe, adminID, adminPassword                                 string
	archiveAccess, archiveSecret                                                             string
	telegramToken, telegramSecret, telegramBot, telegramUsers, telegramChats, telegramAdmins string
	telegramWorkerSecret, telegramAlertChats, backendSecret, publicURL                       string
	secureCookies, autoStart, retentionDelete                                                bool
	whisperCLI, whisperModel, transcribeURL, transcribeKey, transcribeModel                  string
	whisperThreads                                                                           int
	minFree                                                                                  server.MinFree
	streamFinder, streamFinderPrivate                                                        bool
	streamDirectories                                                                        []string
	language                                                                                 string
	encoderEffort                                                                            string
	dailyGrace                                                                               time.Duration
	limits                                                                                   recorder.Limits
}

func settings() (config, error) {
	c := config{
		storage: os.Getenv("OASA_STORAGE"), listen: os.Getenv("OASA_LISTEN"),
		ffmpeg: os.Getenv("OASA_FFMPEG"), ffprobe: os.Getenv("OASA_FFPROBE"),
		adminID: os.Getenv("OASA_ADMIN_ID"), adminPassword: os.Getenv("OASA_ADMIN_PASSWORD"),
		archiveAccess: os.Getenv("OASA_ARCHIVE_ACCESS_KEY"), archiveSecret: os.Getenv("OASA_ARCHIVE_SECRET_KEY"),
		telegramToken: os.Getenv("OASA_TELEGRAM_TOKEN"), telegramSecret: os.Getenv("OASA_TELEGRAM_SECRET"),
		telegramBot: os.Getenv("OASA_TELEGRAM_BOT_NAME"), telegramUsers: os.Getenv("OASA_TELEGRAM_USERS"),
		telegramChats: os.Getenv("OASA_TELEGRAM_CHATS"), telegramAdmins: os.Getenv("OASA_TELEGRAM_ADMINS"),
		telegramWorkerSecret: os.Getenv("OASA_TELEGRAM_WORKER_SECRET"),
		telegramAlertChats:   os.Getenv("OASA_TELEGRAM_ALERT_CHATS"),
		backendSecret:        os.Getenv("OASA_BACKEND_SECRET"), publicURL: os.Getenv("OASA_PUBLIC_URL"),
		whisperCLI: os.Getenv("OASA_WHISPER_CLI"), whisperModel: os.Getenv("OASA_WHISPER_MODEL"),
		transcribeURL: os.Getenv("OASA_TRANSCRIBE_API_URL"), transcribeKey: os.Getenv("OASA_TRANSCRIBE_API_KEY"),
		transcribeModel: os.Getenv("OASA_TRANSCRIBE_API_MODEL"),
	}
	if c.storage == "" {
		return c, errors.New("OASA_STORAGE must be set explicitly")
	}
	if c.listen == "" {
		c.listen = "127.0.0.1:8000"
	}
	host, portText, err := net.SplitHostPort(c.listen)
	if err != nil {
		return c, errors.New("invalid OASA_LISTEN")
	}
	ip := net.ParseIP(host)
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 || (host != "localhost" && (ip == nil || !ip.IsLoopback())) {
		return c, errors.New("experimental server only listens on a loopback address")
	}
	if c.ffmpeg == "" {
		c.ffmpeg = "ffmpeg"
	}
	if c.ffprobe == "" {
		c.ffprobe = "ffprobe"
	}
	if c.secureCookies, err = envBool("OASA_SECURE_COOKIES", false); err != nil {
		return c, err
	}
	if c.autoStart, err = envBool("OASA_AUTOSTART", true); err != nil {
		return c, err
	}
	if (c.whisperCLI == "") != (c.whisperModel == "") {
		return c, errors.New("OASA_WHISPER_CLI and OASA_WHISPER_MODEL must be configured together")
	}
	if threads := os.Getenv("OASA_WHISPER_THREADS"); threads != "" {
		if c.whisperThreads, err = strconv.Atoi(threads); err != nil || c.whisperThreads < 1 || c.whisperThreads > 256 {
			return c, errors.New("OASA_WHISPER_THREADS must be between 1 and 256")
		}
	}
	if (c.transcribeURL == "") != (c.transcribeKey == "") || (c.transcribeURL == "") != (c.transcribeModel == "") {
		return c, errors.New("OASA_TRANSCRIBE_API_URL, OASA_TRANSCRIBE_API_KEY and OASA_TRANSCRIBE_API_MODEL must be configured together")
	}
	if c.retentionDelete, err = envBool("OASA_RETENTION_DELETE", false); err != nil {
		return c, err
	}
	if c.minFree, err = server.ParseMinFree(os.Getenv("OASA_DISK_MIN_FREE")); err != nil {
		return c, err
	}
	if c.language, err = i18n.Parse(os.Getenv("OASA_LANGUAGE")); err != nil {
		return c, errors.New("OASA_LANGUAGE must be en or hu")
	}
	c.encoderEffort = strings.ToLower(strings.TrimSpace(os.Getenv("OASA_ENCODER_EFFORT")))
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
		value := os.Getenv(key)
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
	if value := os.Getenv("OASA_MAX_RECORDER_CPU"); value != "" {
		percent, err := strconv.ParseFloat(value, 64)
		if err != nil || percent < 0 || percent > 100 {
			return c, errors.New("OASA_MAX_RECORDER_CPU must be a percentage from 0 (no limit) to 100")
		}
		c.limits.MaxCPUPercent = percent
	}
	c.dailyGrace = 2 * time.Hour
	if value := os.Getenv("OASA_ARCHIVE_DAILY_GRACE"); value != "" {
		if c.dailyGrace, err = time.ParseDuration(value); err != nil || c.dailyGrace < 0 || c.dailyGrace > 48*time.Hour {
			return c, errors.New("OASA_ARCHIVE_DAILY_GRACE must be a duration between 0s and 48h, e.g. 2h")
		}
	}
	if c.streamFinder, err = envBool("OASA_STREAM_FINDER", true); err != nil {
		return c, err
	}
	if c.streamFinderPrivate, err = envBool("OASA_STREAM_FINDER_ALLOW_PRIVATE", false); err != nil {
		return c, err
	}
	if c.streamDirectories, err = directories(os.Getenv("OASA_STREAM_DIRECTORIES")); err != nil {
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
	if c.telegramToken == "" && (c.telegramSecret != "" || c.telegramUsers != "" || c.telegramChats != "" ||
		c.telegramAdmins != "" || c.telegramBot != "" || c.telegramWorkerSecret != "" || c.telegramAlertChats != "") {
		return c, errors.New("Telegram configuration requires a bot token")
	}
	return c, nil
}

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
		return []string{"radio-browser", "rcast"}, nil
	case "none":
		return nil, nil
	}
	var result []string
	seen := map[string]bool{}
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if field != "radio-browser" && field != "rcast" {
			return nil, errors.New("OASA_STREAM_DIRECTORIES accepts radio-browser, rcast or none")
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

func envBool(key string, fallback bool) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	result, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", key)
	}
	return result, nil
}

func main() {
	cfg, err := settings()
	if err == nil && len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "migrate-user" {
			err = errors.New("usage: oasa [migrate-user]")
		} else {
			err = migrateUser(cfg)
			if err == nil {
				log.Print("legacy user migrated")
			}
		}
	} else if err == nil {
		var listener net.Listener
		listener, err = net.Listen("tcp", cfg.listen)
		if err == nil {
			defer listener.Close()
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			err = run(ctx, cfg, listener)
		}
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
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

func run(ctx context.Context, cfg config, listener net.Listener) (result error) {
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return errors.New("experimental server only listens on a loopback address")
	}
	for _, binary := range []string{cfg.ffmpeg, cfg.ffprobe} {
		if _, err := exec.LookPath(binary); err != nil {
			return fmt.Errorf("media tool %q is unavailable: %w", binary, err)
		}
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
	if err := server.Bootstrap(ctx, db, cfg.adminID, cfg.adminPassword); err != nil {
		return err
	}
	recordings, exports := filepath.Join(cfg.storage, "recordings"), filepath.Join(cfg.storage, "exports")
	for _, dir := range []string{recordings, exports} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	manager := recorder.NewManager(workerCtx, db, recordings, cfg.ffmpeg, cfg.ffprobe)
	var opusSpeed float64
	manager.Effort, opusSpeed = encoderEffort(workerCtx, cfg)
	manager.Limits = cfg.limits
	app := server.New(db, recordings, exports, cfg.secureCookies)
	app.FFmpeg, app.FFprobe, app.Recorders = cfg.ffmpeg, cfg.ffprobe, manager
	app.Language = cfg.language
	app.OpusSpeed = opusSpeed
	app.DailyGrace = cfg.dailyGrace
	app.MinFree, app.RetentionDelete = cfg.minFree, cfg.retentionDelete
	if cfg.streamFinder {
		app.StreamFinder = streamfind.NewFinder(streamfind.NewFetcher(cfg.streamFinderPrivate), cfg.ffprobe, cfg.streamDirectories)
	}
	if cfg.archiveAccess != "" {
		app.Archive, err = internetarchive.New(cfg.archiveAccess, cfg.archiveSecret)
		if err != nil {
			return err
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
	var inbox *telegram.Inbox
	var dispatcher *telegram.Dispatcher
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
			AllowedUsers: users, AllowedChats: chats, Admins: admins}
		if err := inbox.Init(ctx); err != nil {
			return err
		}
		client, err := telegram.NewClient(cfg.telegramToken)
		if err != nil {
			return err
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
		dispatcher = &telegram.Dispatcher{Inbox: inbox, Language: cfg.language, Handler: &server.TelegramCommands{Recorders: manager, PublicURL: cfg.publicURL, Exports: exports, Language: cfg.language,
			Transcribers: app.Transcribers}, Sender: client}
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
	if inbox != nil {
		mux.Handle("/telegram/webhook", inbox)
		if cfg.telegramWorkerSecret != "" {
			worker, err := telegram.WorkerHandler(inbox, cfg.telegramWorkerSecret)
			if err != nil {
				return err
			}
			mux.Handle("/internal/telegram/enqueue", worker)
		}
	}
	if cfg.autoStart {
		rows, err := db.QueryContext(ctx, `SELECT s.id FROM stations s LEFT JOIN go_station_intents i ON i.station_id=s.id
			WHERE COALESCE(i.desired,s.auto_start)=1 ORDER BY s.id`)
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
			}
		}
	}
	queueErrors := make(chan error, 8)
	workers := 5
	go func() { queueErrors <- app.RunDailyArchive(workerCtx, 30*time.Second) }()
	go func() { queueErrors <- app.RunExports(workerCtx) }()
	go func() { queueErrors <- app.RunRecorderIntents(workerCtx) }()
	go func() { queueErrors <- app.RunLiveness(workerCtx, 30*time.Second, alerts) }()
	go func() { queueErrors <- app.RunRetention(workerCtx, 2*time.Minute, time.Hour) }()
	if app.Archive != nil {
		workers++
		go func() { queueErrors <- app.RunArchiveUploads(workerCtx) }()
	}
	if len(app.Transcribers) > 0 {
		workers++
		go func() { queueErrors <- app.RunTranscripts(workerCtx) }()
	}
	if dispatcher != nil {
		workers++
		go func() { queueErrors <- dispatcher.Run(workerCtx) }()
	}
	httpServer := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(listener) }()
	select {
	case <-ctx.Done():
	case result = <-queueErrors:
		workers--
		if result == nil {
			result = errors.New("background queue stopped unexpectedly")
		}
	case result = <-serveErrors:
		if errors.Is(result, http.ErrServerClosed) {
			result = nil
		}
	}
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	result = errors.Join(result, httpServer.Shutdown(shutdownCtx), manager.StopAll(shutdownCtx))
	for i := 0; i < workers; i++ {
		select {
		case err := <-queueErrors:
			if !errors.Is(err, context.Canceled) {
				result = errors.Join(result, err)
			}
		case <-shutdownCtx.Done():
			return errors.Join(result, shutdownCtx.Err())
		}
	}
	return result
}

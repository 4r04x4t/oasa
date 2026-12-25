package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/internetarchive"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/transcribe"
)

const sessionCookie = "stream_archiver_session"

type session struct {
	user    User
	expires time.Time
}

type loginFailure struct {
	count int
	until time.Time
}

type RecorderManager interface {
	Start(int64) error
	Stop(context.Context, int64) error
	Snapshot(int64) (string, string, string)
	CurrentTrack(int64) (string, *metadata.Track, string)
	SetProfile(context.Context, int64, string) error
}

type ArchivePublisher interface {
	Upload(context.Context, string, string, string, internetarchive.Metadata) error
	UploadWith(context.Context, string, string, string, internetarchive.Metadata, internetarchive.UploadOptions) error
	Verify(context.Context, string, string, string, int64) (bool, error)
	ItemMetadata(context.Context, string) (internetarchive.Item, error)
	UpdateMetadata(context.Context, string, internetarchive.Metadata) (string, error)
	CheckLimit(context.Context, string) (bool, error)
	SearchSource(context.Context, string) ([]internetarchive.SearchHit, error)
}

// Destination is a private copy destination (S3 or FTP); an alias, so
// tests can pass fakes or real clients.
type Destination = destination.Store

// Server is an authenticated HTTP API backed by the legacy-compatible database.
type Server struct {
	DB         *sql.DB
	Recordings string
	Exports    string
	FFmpeg     string
	FFprobe    string
	Recorders  RecorderManager
	Archive    ArchivePublisher
	// ArchiveUpdates keeps uploaded days up to date; its zero value turns
	// automatic updates off.
	ArchiveUpdates ArchiveUpdatePolicy
	// ArchivePacing spaces Archive.org uploads; its zero value means no
	// pacing (tests and embedders).
	ArchivePacing ArchivePacing
	// ArchiveKeyFingerprint identifies the configured keys, so an
	// authentication pause ends when the keys change.
	ArchiveKeyFingerprint string
	archiveState          archiveQueueMemory
	// Destinations are the configured private destinations by name ("s3",
	// "ftp").
	Destinations map[string]Destination
	destTestBusy atomic.Bool
	// Transcribers maps "local" and, only when explicitly configured,
	// "cloud" to speech-to-text engines.
	Transcribers map[string]transcribe.Engine
	// Transcription holds the automatic-selection, budget, parallelism and
	// speech detection settings; nil means the defaults.
	Transcription *TranscriptionConfig
	// enginePauses are the engines that automatic jobs leave out for now (see
	// pauseEngine).
	enginePauseMu sync.Mutex
	enginePauses  map[string]*holdError
	// planTroubles is what the planner of automatic transcription could not
	// read, by station; only the planner uses it.
	planTroubles map[int64]planTrouble
	// LLM holds the language model providers for summaries and
	// translations; nil means none are configured.
	LLM *LLMConfig
	// transcriptChunk overrides the 10-minute transcription chunk in tests.
	transcriptChunk time.Duration
	Secure          bool
	// MinFree is the free-space threshold for the storage guard.
	MinFree MinFree
	// RetentionDelete allows retention to delete recordings; without it,
	// retention only reports what it would delete.
	RetentionDelete bool
	// StreamFinder looks up stream addresses for the station form; nil
	// disables the feature.
	StreamFinder *streamfind.Finder
	finderBusy   atomic.Bool
	// OpusSpeed is the measured Opus encoding speed (times real time on one
	// core) shown in the capacity overview; 0 if not measured.
	OpusSpeed float64
	// Settings connects the settings page to the running program; nil
	// makes settings read-only.
	Settings *SettingsHooks
	// DeclaredSlugs are the stations declared in OASA_STATIONS; their
	// declared fields are reset from the environment at every start.
	DeclaredSlugs map[string]bool
	// Telegram is set when the bot is configured.
	Telegram *TelegramControl
	// SessionLength is how long a login lasts; 0 means 12 hours.
	SessionLength time.Duration
	// ShareLinkLength is how long a new share link works when the request does
	// not say it; 0 means 24 hours.
	ShareLinkLength time.Duration
	// TrustedProxies are the proxies in front of this server whose
	// X-Forwarded-For names the visitor; without them the header is ignored.
	TrustedProxies []netip.Prefix
	// AlertGrace is added to two segment lengths before a station that records
	// nothing is reported; 0 means 2 minutes.
	AlertGrace time.Duration
	// StorageWarningHours is how early a disk that fills up is reported; 0
	// turns that off. New sets the default of 72.
	StorageWarningHours int
	// OffloadCacheKeep is how long a downloaded segment is kept, and
	// OffloadBacklog how long a segment may wait for its upload before offload
	// counts as behind; 0 means 1 hour for both.
	OffloadCacheKeep, OffloadBacklog time.Duration
	// TelegramAlerts are the kinds of alerts sent to the alert chats; nil
	// means all of them.
	TelegramAlerts []string
	// DefaultSegmentMinutes and DefaultRetentionDays are what the form of a new
	// station starts with; 0 means 30 for both.
	DefaultSegmentMinutes, DefaultRetentionDays int
	// ClipFormat is the format of clips whose request names none; empty means
	// MP3.
	ClipFormat string
	// ClipPadding is added before and after a programme clip whose request
	// names no padding.
	ClipPadding time.Duration
	// ArchiveSubjects are the Archive.org subjects of a day besides the station
	// name; nil means radio and radio recording. ArchiveExtra are further
	// metadata fields of new items.
	ArchiveSubjects []string
	ArchiveExtra    map[string]string
	// ArchiveVerifyDeadline is how long Archive.org may take to list an upload;
	// 0 means 24 hours.
	ArchiveVerifyDeadline time.Duration
	// TranscribeLanguages are the codes offered in the transcript forms; nil
	// means Hungarian, English and German.
	TranscribeLanguages []string
	// started tells the page after "Apply" whether this is still the old
	// program.
	started time.Time
	// capsMu saves and applies the caps form for one request at a time;
	// appliedCaps are the caps settings that it put into effect.
	capsMu      sync.Mutex
	appliedCaps atomic.Pointer[map[string]string]
	// DailyGrace is how long after a UTC day ends its daily archive is made
	// (default 2 hours).
	DailyGrace time.Duration
	// reindexWaitLog logs once that the daily archive waits for the re-index
	// after a restore.
	reindexWaitLog sync.Once
	// Language is the default interface language and the language of
	// operator alerts ("en" or "hu").
	Language string
	// Now overrides the wall clock in tests.
	Now            func() time.Time
	mu             sync.Mutex
	healthzMu      sync.Mutex
	healthzAt      time.Time
	healthzOK      bool
	livenessMu     sync.Mutex
	watching       map[int64]time.Time
	storageState   string
	storageAlerted bool
	retentionMu    sync.Mutex
	// revisionMu serialises day-file revisions: the management and the
	// daily worker both write them, and each picks the next number.
	revisionMu sync.Mutex
	// retryDigests are the checksums prepareDayRetry took last, by path.
	retryDigests  atomic.Pointer[map[string]dayDigest]
	retentionLast atomic.Pointer[retentionPass]
	// statfs overrides disk space reporting in tests.
	statfs        func(string) (uint64, uint64, error)
	authMu        sync.Mutex
	loginFailures map[string]loginFailure
	sessions      map[string]session
	// ArchiveIndexes writes the station archive indexes, the per-day
	// metadata files and the tags of day files and clips
	// (OASA_ARCHIVE_INDEXES).
	ArchiveIndexes bool
	indexMu        sync.Mutex
	indexPassAt    time.Time
	// EPG enables the programme guide; nil turns it off.
	EPG         *EPGConfig
	epgBusy     atomic.Bool
	epgMu       sync.Mutex
	epgTrackers map[int64]*hlsRun
	epgWG       sync.WaitGroup

	// Observer connects the observed Icecast/SHOUTcast servers.
	Observer *ObserverControl
	// Limits holds the pools and rate limiters; nil limits nothing.
	Limits *limits.Registry
	// Storage is the data directory (OASA_STORAGE); backups snapshot into
	// <Storage>/.backup.
	Storage string
	// Backups makes encrypted database backups; nil turns them off.
	Backups   *BackupConfig
	backupMem backupMemory
	// backupTick overrides the backup worker's one-minute check in tests.
	backupTick time.Duration
	// Offload copies segments to a private destination; nil turns it off.
	Offload *OffloadConfig
	// OffloadCache bounds the downloaded copies while Offload is nil.
	OffloadCache int64
	offload      offloadMemory
	// offloadPoll overrides the offload worker's 30-second poll in tests.
	offloadPoll time.Duration
	// opMu runs one archive management job step at a time.
	opMu sync.Mutex
	// managePoll overrides the management worker's 2-second poll in tests.
	managePoll time.Duration
	// ArchiveRemoteDelete lets admins delete a day's files on Archive.org
	// (OASA_ARCHIVE_REMOTE_DELETE).
	ArchiveRemoteDelete bool
	// TelegramManage allows archive management from Telegram
	// (OASA_TELEGRAM_MANAGE); shown in the status only.
	TelegramManage bool
	// Usage counts data and storage use and enforces the caps (usage-caps);
	// nil counts nothing and caps nothing.
	Usage *UsageMeter
	// usagePoll overrides the usage worker's one-minute check in tests.
	usagePoll time.Duration
}

func New(db *sql.DB, recordings, exports string, secureCookies bool) *Server {
	return &Server{DB: db, Recordings: recordings, Exports: exports, FFmpeg: "ffmpeg", FFprobe: "ffprobe", Secure: secureCookies, started: time.Now(),
		StorageWarningHours: 72, sessions: make(map[string]session), loginFailures: make(map[string]loginFailure)}
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func failure(w http.ResponseWriter, status int, detail string) {
	jsonResponse(w, status, map[string]string{"detail": detail})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dest any) error {
	return decodeJSONLimit(w, r, dest, 64*1024)
}

func decodeJSONLimit(w http.ResponseWriter, r *http.Request, dest any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func (s *Server) sameOrigin(r *http.Request) bool {
	raw := r.Header.Get("Origin")
	u, err := url.Parse(raw)
	scheme := "http"
	if s.Secure || r.TLS != nil {
		scheme = "https"
	}
	return err == nil && u.Scheme == scheme &&
		u.Host == r.Host && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

// sessionLength is how long a login lasts.
func (s *Server) sessionLength() time.Duration { return orDefault(s.SessionLength, 12*time.Hour) }

// orDefault is d, or fallback when d was not set.
func orDefault(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.believeTrustedProxies(r)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if serveWeb(w, r, s.Language) {
		return
	}
	if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		s.healthz(w)
		return
	}
	if r.URL.Path == "/api/auth/login" && r.Method == http.MethodPost {
		if !s.sameOrigin(r) {
			failure(w, http.StatusForbidden, "Invalid request origin")
			return
		}
		s.login(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/share/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		limited, done, ok := s.limitShare(w, r)
		if !ok {
			return
		}
		defer done()
		s.sharedDownload(s.countResponse(limited, usageOutWeb), r)
		return
	}
	user, ok := s.currentUser(r)
	if !ok {
		failure(w, http.StatusUnauthorized, "Login required")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.sameOrigin(r) {
		failure(w, http.StatusForbidden, "Invalid request origin")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && user.Role != "admin" && !s.llmUserRequest(r) && !selfServiceRequest(r) {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	limited, done, ok := s.limitRequest(w, r, user)
	if !ok {
		return
	}
	defer done()
	w = limited
	// usage-caps: every response counts toward the outgoing data cap.
	w = s.countResponse(w, usageOutWeb)
	switch {
	case r.URL.Path == "/api/auth/me" && r.Method == http.MethodGet:
		jsonResponse(w, http.StatusOK, map[string]any{"status": "authenticated", "user": user})
	case r.URL.Path == "/api/health" && r.Method == http.MethodGet:
		s.health(w, r, user)
	case r.URL.Path == "/api/auth/logout" && r.Method == http.MethodPost:
		s.logout(w, r)
	case r.URL.Path == "/api/auth/credentials" && r.Method == http.MethodPost:
		s.changeCredentials(w, r, user)
	case r.URL.Path == "/api/retention" && r.Method == http.MethodGet:
		s.retentionReport(w, r)
	case r.URL.Path == "/api/stations" && r.Method == http.MethodGet:
		s.stations(w, r, user)
	case r.URL.Path == "/api/stations" && r.Method == http.MethodPost:
		s.createStation(w, r, user)
	case isTrackStatsPath(r.URL.Path):
		s.trackStatsRoute(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/stations/") && r.Method == http.MethodPost:
		s.stationAction(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/stations/") && strings.HasSuffix(r.URL.Path, "/metadata-log") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.metadataLog(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/stations/") && strings.Contains(r.URL.Path, "/index.") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.stationIndexFile(w, r)
	case r.URL.Path == "/api/stream-finder" && r.Method == http.MethodPost:
		s.findStream(w, r)
	case r.URL.Path == "/api/settings" && r.Method == http.MethodGet:
		s.settingsPage(w, r, user)
	case r.URL.Path == "/api/settings" && r.Method == http.MethodPost:
		s.saveSettings(w, r, user)
	case r.URL.Path == "/api/settings/apply" && r.Method == http.MethodPost:
		s.applySettings(w, r)
	case r.URL.Path == "/api/telegram" && r.Method == http.MethodGet:
		s.telegramStatus(w, r, user)
	case r.URL.Path == "/api/telegram/webhook" && r.Method == http.MethodPost:
		s.registerTelegramWebhook(w, r)
	case r.URL.Path == "/api/telegram/test" && r.Method == http.MethodPost:
		s.sendTelegramTest(w, r)
	case r.URL.Path == "/api/capacity" && r.Method == http.MethodGet:
		s.capacity(w, r)
	case r.URL.Path == "/api/daily-archive" && r.Method == http.MethodGet:
		s.dailyArchiveState(w, r, user)
	case r.URL.Path == "/api/daily-archive/rules" && r.Method == http.MethodPost:
		s.saveDailyRule(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/daily-archive/days/") && r.Method == http.MethodPost:
		s.dailyDayAction(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/daily-archive/files/") && strings.HasSuffix(r.URL.Path, "/resolve") && r.Method == http.MethodPost:
		s.resolveDayFile(w, r)
	case r.URL.Path == "/api/uploads/overview" && r.Method == http.MethodGet:
		s.uploadsOverviewRequest(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/uploads/jobs/") && r.Method == http.MethodPost:
		s.uploadJobRequest(w, r, user)
	case r.URL.Path == "/api/archiveorg/pause" && r.Method == http.MethodPost:
		s.pauseArchiveQueueRequest(w, r)
	case r.URL.Path == "/api/archiveorg/resume" && r.Method == http.MethodPost:
		s.resumeArchiveQueue(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/archiveorg/jobs/") && r.Method == http.MethodPost:
		s.archiveJobAction(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/daily-archive/files/") && strings.HasSuffix(r.URL.Path, "/share") && r.Method == http.MethodPost:
		s.createDayFileShare(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/daily-archive/files/") && strings.HasSuffix(r.URL.Path, "/download") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.downloadDayFile(w, r)
	case r.URL.Path == "/api/timeshift/timeline" && r.Method == http.MethodGet:
		s.timeline(w, r)
	case r.URL.Path == "/api/coverage" && r.Method == http.MethodGet:
		s.coverage(w, r)
	case r.URL.Path == "/api/epg/sources" && r.Method == http.MethodGet:
		s.listEPGSources(w, r, user)
	case r.URL.Path == "/api/epg/sources" && r.Method == http.MethodPost:
		s.createEPGSource(w, r)
	case r.URL.Path == "/api/epg/test" && r.Method == http.MethodPost:
		s.testEPGSource(w, r, 0)
	case strings.HasPrefix(r.URL.Path, "/api/epg/sources/") && (r.Method == http.MethodPost || r.Method == http.MethodDelete):
		s.epgSourceAction(w, r, user)
	case r.URL.Path == "/api/epg/programmes" && r.Method == http.MethodGet:
		s.listProgrammes(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/epg/programmes/") && strings.HasSuffix(r.URL.Path, "/clip") && r.Method == http.MethodPost:
		s.clipProgramme(w, r)
	case r.URL.Path == "/api/timeshift/resolve" && r.Method == http.MethodGet:
		s.resolve(w, r)
	case r.URL.Path == "/api/timeshift/tracks/export" && r.Method == http.MethodGet:
		s.exportTracks(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/timeshift/segment/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.segment(w, r)
	case r.URL.Path == "/api/audit" && r.Method == http.MethodGet:
		s.auditLog(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/manage/") && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		s.manageAction(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/rename") && r.Method == http.MethodPost:
		s.renameExport(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/delete") && r.Method == http.MethodPost:
		s.deleteExport(w, r, user)
	case r.URL.Path == "/api/exports" && r.Method == http.MethodGet:
		s.listExports(w, r)
	case r.URL.Path == "/api/exports/slice" && r.Method == http.MethodPost:
		s.createExport(w, r)
	case r.URL.Path == "/api/exports/options" && r.Method == http.MethodGet:
		s.exportOptions(w, r)
	case r.URL.Path == "/api/destinations" && r.Method == http.MethodGet:
		s.destinationsState(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/destinations/") && strings.HasSuffix(r.URL.Path, "/test") && r.Method == http.MethodPost:
		s.testDestination(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/destinations/") && strings.HasSuffix(r.URL.Path, "/objects") && r.Method == http.MethodGet:
		s.listDestinationObjects(w, r, user)
	case r.URL.Path == "/api/uploads" && r.Method == http.MethodGet:
		s.uploadsList(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/send") && r.Method == http.MethodPost:
		s.sendExport(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/segments/") && strings.HasSuffix(r.URL.Path, "/send") && r.Method == http.MethodPost:
		s.sendSegment(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/destination-uploads/") && r.Method == http.MethodPost:
		s.destinationUploadAction(w, r, user)
	case r.URL.Path == "/api/archiveorg/jobs" && r.Method == http.MethodGet:
		s.archiveJobs(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/segments/") && strings.HasSuffix(r.URL.Path, "/publish") && r.Method == http.MethodPost:
		s.publishSegment(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/publish") && r.Method == http.MethodPost:
		s.publishExport(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/download") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.downloadExport(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/exports/") && strings.HasSuffix(r.URL.Path, "/share") && r.Method == http.MethodPost:
		s.createShare(w, r)
	case r.URL.Path == "/api/transcripts" && r.Method == http.MethodGet:
		s.listTranscripts(w, r)
	case r.URL.Path == "/api/transcripts" && r.Method == http.MethodPost:
		s.createTranscript(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/transcripts/"):
		s.transcriptAction(w, r)
	case r.URL.Path == "/api/search" || strings.HasPrefix(r.URL.Path, "/api/transcription/"):
		s.transcriptionAPI(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/llm/"):
		s.llmAPI(w, r, user)
	case r.URL.Path == "/api/shares" && r.Method == http.MethodGet:
		s.listShares(w, r, user)
	case strings.HasPrefix(r.URL.Path, "/api/shares/") && r.Method == http.MethodDelete:
		s.revokeShare(w, r)
	case r.URL.Path == "/api/observer" || strings.HasPrefix(r.URL.Path, "/api/observer/"):
		s.observerAPI(w, r, user)
	case r.URL.Path == "/api/backups" && r.Method == http.MethodGet:
		s.backupsStatus(w, r, user)
	case r.URL.Path == "/api/backups/run" && r.Method == http.MethodPost:
		s.requestBackup(w, r, user)
	case r.URL.Path == "/api/offload/retry" && r.Method == http.MethodPost:
		s.retryOffload(w, r)
	case r.URL.Path == "/api/offload/reindex" && r.Method == http.MethodPost:
		s.requestReindex(w, r)
	case r.URL.Path == "/api/config/export" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		s.exportConfig(w, r, user)
	case r.URL.Path == "/api/config/import" && r.Method == http.MethodPost:
		s.importConfig(w, r, user)
	case r.URL.Path == "/api/usage" || strings.HasPrefix(r.URL.Path, "/api/usage/"):
		s.usageAPI(w, r, user)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Identifier string `json:"identifier"`
		Password   string `json:"password"`
	}
	if err := decodeJSON(w, r, &request); err != nil || len(request.Identifier) > 256 || len(request.Password) > 1024 {
		failure(w, http.StatusBadRequest, "Invalid login details")
		return
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	host := clientIP(r)
	now := time.Now()
	for key, value := range s.loginFailures {
		if !now.Before(value.until) {
			delete(s.loginFailures, key)
		}
	}
	keys := loginKeys(host, request.Identifier)
	if len(s.loginFailures) >= maxLoginFailureKeys {
		if _, ok := s.loginFailures[host]; !ok {
			s.noteLoginLimited(w, now.Add(time.Minute))
			failure(w, http.StatusTooManyRequests, "Too many failed logins")
			return
		}
	}
	if until, limited := s.loginLimited(keys); limited {
		s.noteLoginLimited(w, until)
		failure(w, http.StatusTooManyRequests, "Too many failed logins; try again later")
		return
	}
	user, err := authenticate(r.Context(), s.DB, request.Identifier, request.Password)
	if errors.Is(err, sql.ErrNoRows) {
		s.noteLoginFailure(keys, now)
		failure(w, http.StatusUnauthorized, "Wrong identifier or password")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "Authentication failed")
		return
	}
	for _, key := range keys {
		delete(s.loginFailures, key)
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		failure(w, http.StatusInternalServerError, "The session cannot be created")
		return
	}
	token := base64.RawURLEncoding.EncodeToString(random)
	length := s.sessionLength()
	expires := time.Now().Add(length)
	s.mu.Lock()
	// One account must not fill the table and lock out the others, so a login
	// too many ends the account's oldest one.
	mine, oldest := 0, ""
	for key, existing := range s.sessions {
		if time.Now().After(existing.expires) {
			delete(s.sessions, key)
		} else if existing.user.ID == user.ID {
			mine++
			if oldest == "" || existing.expires.Before(s.sessions[oldest].expires) {
				oldest = key
			}
		}
	}
	if mine >= maxSessionsPerUser {
		delete(s.sessions, oldest)
	}
	if len(s.sessions) >= 1000 {
		s.mu.Unlock()
		failure(w, http.StatusServiceUnavailable, "Too many sessions")
		return
	}
	s.sessions[token] = session{user: user, expires: expires}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: s.Secure,
		SameSite: http.SameSiteStrictMode, Expires: expires, MaxAge: int(length / time.Second)})
	jsonResponse(w, http.StatusOK, map[string]any{"status": "success", "user": user})
}

func (s *Server) currentUser(r *http.Request) (User, bool) {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return User{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.sessions[cookie.Value]
	if !ok || time.Now().After(value.expires) {
		delete(s.sessions, cookie.Value)
		return User{}, false
	}
	return value.user, true
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		delete(s.sessions, cookie.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	jsonResponse(w, http.StatusOK, map[string]string{"status": "success"})
}

// selfServiceRequest reports whether a signed-in user of any role may send
// this request: logging out and changing their own credentials.
func selfServiceRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == "/api/auth/logout" || r.URL.Path == "/api/auth/credentials")
}

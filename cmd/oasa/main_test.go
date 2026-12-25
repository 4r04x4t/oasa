package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/server"
)

func TestLocalStartupAndGracefulShutdown(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config{storage: t.TempDir(), ffmpeg: ffmpeg, ffprobe: ffprobe,
		adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, listener, runHooks{}) }()
	stopped := false
	defer func() {
		cancel()
		if !stopped {
			select {
			case <-done:
			case <-time.After(35 * time.Second):
				t.Error("server did not stop")
			}
		}
	}()
	base := "http://" + listener.Addr().String()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(base + "/api/stations")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("anonymous status=%d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not ready: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	req, err := http.NewRequest(http.MethodPost, base+"/api/auth/login",
		strings.NewReader(`{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", base)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login=%d", resp.StatusCode)
	}
	if lock, err := server.AcquireLock(cfg.storage); err == nil {
		server.ReleaseLock(lock)
		t.Fatal("concurrent storage owner accepted")
	}
	cancel()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("server did not stop")
	}
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		t.Fatalf("storage lock not released: %v", err)
	}
	if err := server.ReleaseLock(lock); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsRejectsRemoteBind(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	t.Setenv("OASA_LISTEN", "0.0.0.0:8000")
	if _, err := settings(); err == nil {
		t.Fatal("experimental server accepted remote bind")
	}
}

func TestSettingsRequireCompleteTranscriptionConfig(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"model without executable": {"OASA_WHISPER_MODEL": "/tmp/model.bin"},
		"invalid threads":          {"OASA_WHISPER_CLI": "whisper-cli", "OASA_WHISPER_MODEL": "/tmp/m", "OASA_WHISPER_THREADS": "0"},
		"key without endpoint":     {"OASA_TRANSCRIBE_API_KEY": "test-key-123", "OASA_TRANSCRIBE_API_MODEL": "m"},
		"endpoint without model":   {"OASA_TRANSCRIBE_API_URL": "https://example.test/v1", "OASA_TRANSCRIBE_API_KEY": "test-key-123"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OASA_STORAGE", t.TempDir())
			for key, value := range env {
				t.Setenv(key, value)
			}
			if _, err := settings(); err == nil {
				t.Fatal("incomplete transcription configuration accepted")
			}
		})
	}
}

func TestSettingsRejectsAlertChatsWithoutTelegram(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	t.Setenv("OASA_TELEGRAM_ALERT_CHATS", "12345")
	if _, err := settings(); err == nil {
		t.Fatal("alert chats accepted without a Telegram bot token")
	}
}

func TestEncoderAndDailyArchiveSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || c.encoderEffort != "auto" || c.dailyGrace != 2*time.Hour || c.archiveCollection != "opensource_audio" {
		t.Fatalf("defaults: %q %s %v", c.encoderEffort, c.dailyGrace, err)
	}
	for key, values := range map[string][]string{
		"OASA_ENCODER_EFFORT":      {"11", "-1", "fast"},
		"OASA_ARCHIVE_DAILY_GRACE": {"49h", "-1h", "two hours"},
		"OASA_ARCHIVE_COLLECTION":  {"bad name", "-x", "a/b"},
	} {
		for _, value := range values {
			t.Setenv(key, value)
			if _, err := settings(); err == nil {
				t.Errorf("%s=%q accepted", key, value)
			}
		}
		t.Setenv(key, "")
	}
	t.Setenv("OASA_ENCODER_EFFORT", "5")
	t.Setenv("OASA_ARCHIVE_DAILY_GRACE", "30m")
	t.Setenv("OASA_ARCHIVE_COLLECTION", "my_station_archive")
	if c, err = settings(); err != nil || c.encoderEffort != "5" || c.dailyGrace != 30*time.Minute || c.archiveCollection != "my_station_archive" {
		t.Fatalf("explicit: %q %s %v", c.encoderEffort, c.dailyGrace, err)
	}
}

func TestRecorderLimitSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || c.limits.MaxRecorders != 0 || c.limits.MaxCPUPercent != 80 || c.limits.MaxInputKbps != 0 {
		t.Fatalf("defaults: %+v %v", c.limits, err)
	}
	t.Setenv("OASA_MAX_RECORDERS", "6")
	t.Setenv("OASA_MAX_RECORDER_CPU", "50")
	t.Setenv("OASA_MAX_INPUT_KBPS", "2000")
	if c, err = settings(); err != nil || c.limits.MaxRecorders != 6 || c.limits.MaxCPUPercent != 50 || c.limits.MaxInputKbps != 2000 {
		t.Fatalf("explicit: %+v %v", c.limits, err)
	}
	for key, value := range map[string]string{"OASA_MAX_RECORDERS": "-1", "OASA_MAX_RECORDER_CPU": "101", "OASA_MAX_INPUT_KBPS": "lots"} {
		t.Setenv(key, value)
		if _, err := settings(); err == nil {
			t.Errorf("%s=%q accepted", key, value)
		}
		t.Setenv(key, "")
	}
}

func TestLanguageSetting(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	if c, err := settings(); err != nil || c.language != "en" {
		t.Fatalf("default language: %q %v", c.language, err)
	}
	t.Setenv("OASA_LANGUAGE", "HU")
	if c, err := settings(); err != nil || c.language != "hu" {
		t.Fatalf("Hungarian: %q %v", c.language, err)
	}
	t.Setenv("OASA_LANGUAGE", "xx")
	if _, err := settings(); err == nil || err.Error() != "OASA_LANGUAGE must be one of: "+strings.Join(i18n.Codes(), ", ") {
		t.Fatalf("unsupported language: %v", err)
	}
}

func TestStreamFinderSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || !c.streamFinder || c.streamFinderPrivate || strings.Join(c.streamDirectories, ",") != "radio-browser,rcast,onlinestream" || c.onlinestreamUA != "" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	t.Setenv("OASA_STREAM_DIRECTORIES", " rcast , rcast ")
	if c, err = settings(); err != nil || strings.Join(c.streamDirectories, ",") != "rcast" {
		t.Fatalf("one directory: %v %v", c.streamDirectories, err)
	}
	t.Setenv("OASA_STREAM_DIRECTORIES", "onlinestream, rcast")
	t.Setenv("OASA_ONLINESTREAM_USER_AGENT", " Example-Finder/1.0 (+https://example.org) ")
	if c, err = settings(); err != nil || strings.Join(c.streamDirectories, ",") != "onlinestream,rcast" || c.onlinestreamUA != "Example-Finder/1.0 (+https://example.org)" {
		t.Fatalf("onlinestream: %v %q %v", c.streamDirectories, c.onlinestreamUA, err)
	}
	t.Setenv("OASA_ONLINESTREAM_USER_AGENT", "Böngésző/1.0")
	if _, err = settings(); err == nil {
		t.Fatal("invalid onlinestream User-Agent accepted")
	}
	t.Setenv("OASA_ONLINESTREAM_USER_AGENT", "")
	t.Setenv("OASA_STREAM_DIRECTORIES", "none")
	if c, err = settings(); err != nil || len(c.streamDirectories) != 0 {
		t.Fatalf("none: %v %v", c.streamDirectories, err)
	}
	t.Setenv("OASA_STREAM_DIRECTORIES", "fmstream")
	if _, err = settings(); err == nil {
		t.Fatal("unsupported directory accepted")
	}
	t.Setenv("OASA_STREAM_DIRECTORIES", "")
	t.Setenv("OASA_STREAM_FINDER", "maybe")
	if _, err = settings(); err == nil {
		t.Fatal("invalid boolean accepted")
	}
}

func TestInvalidTelegramConfigDoesNotStartStations(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	var requests atomic.Int64
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer stream.Close()
	dir := t.TempDir()
	db, err := server.OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(name,slug,stream_url,auto_start,created_at)
			VALUES('Test','test',?,1,'2026-01-01')`, stream.URL); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config{storage: dir, ffmpeg: ffmpeg, ffprobe: ffprobe, autoStart: true,
		telegramToken: "token", telegramSecret: "invalid"}
	if err := run(context.Background(), cfg, listener, runHooks{}); err == nil {
		t.Fatal("invalid Telegram configuration accepted")
	}
	time.Sleep(100 * time.Millisecond)
	if requests.Load() != 0 {
		t.Fatal("station started before configuration validation")
	}
	lock, err := server.AcquireLock(dir)
	if err != nil {
		t.Fatalf("storage lock not released: %v", err)
	}
	if err := server.ReleaseLock(lock); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsRetentionAndDiskGuard(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	cfg, err := settings()
	if err != nil || cfg.retentionDelete || cfg.minFree != (server.MinFree{}) {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	t.Setenv("OASA_RETENTION_DELETE", "true")
	t.Setenv("OASA_DISK_MIN_FREE", "20GiB")
	if cfg, err = settings(); err != nil || !cfg.retentionDelete || cfg.minFree.Bytes != 20<<30 {
		t.Fatalf("configured: %+v %v", cfg, err)
	}
	for key, value := range map[string]string{"OASA_RETENTION_DELETE": "yes please", "OASA_DISK_MIN_FREE": "lots"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			if _, err := settings(); err == nil {
				t.Fatalf("%s=%q accepted", key, value)
			}
		})
	}
}

func TestTelegramDownloadSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || c.telegramDownloads != "admins" || c.telegramFileLimit != 50_000_000 || c.telegramDailyFiles != 1_000_000_000 {
		t.Fatalf("defaults: %q %d %d %v", c.telegramDownloads, c.telegramFileLimit, c.telegramDailyFiles, err)
	}
	t.Setenv("OASA_TELEGRAM_DOWNLOADS", " USERS ")
	t.Setenv("OASA_TELEGRAM_FILE_LIMIT_MB", "20")
	t.Setenv("OASA_TELEGRAM_DAILY_FILES_MB", "0")
	if c, err = settings(); err != nil || c.telegramDownloads != "users" || c.telegramFileLimit != 20_000_000 || c.telegramDailyFiles != 0 {
		t.Fatalf("explicit: %q %d %d %v", c.telegramDownloads, c.telegramFileLimit, c.telegramDailyFiles, err)
	}
	for key, values := range map[string][]string{
		"OASA_TELEGRAM_DOWNLOADS":      {"all", "yes"},
		"OASA_TELEGRAM_FILE_LIMIT_MB":  {"0", "51", "x", "1.5"},
		"OASA_TELEGRAM_DAILY_FILES_MB": {"-1", "1000001", "lots"},
	} {
		for _, value := range values {
			lookup := map[string]string{"OASA_STORAGE": t.TempDir(), key: value}
			// The settings page saves through the same validation.
			if _, err := settingsFrom(func(k string) string { return lookup[k] }); err == nil {
				t.Errorf("%s=%q accepted", key, value)
			}
		}
	}
}

func TestDestinationSettings(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{"OASA_STORAGE": t.TempDir(),
			"OASA_S3_ENDPOINT": "https://s3.eu-central-1.amazonaws.com", "OASA_S3_BUCKET": "my-bucket",
			"OASA_S3_ACCESS_KEY": "test-access", "OASA_S3_SECRET_KEY": "test-secret",
			"OASA_FTP_URL": "ftp://ftp.example.test/archive", "OASA_FTP_USER": "u", "OASA_FTP_PASSWORD": "test-password"}
	}
	load := func(env map[string]string) (config, error) {
		return settingsFrom(func(k string) string { return env[k] })
	}
	cfg, err := load(base())
	if err != nil || cfg.destinations["s3"] == nil || cfg.destinations["ftp"] == nil {
		t.Fatalf("full configuration: %v", err)
	}
	if info := cfg.destinations["ftp"].Info(); !info.Encrypted || info.Grade != "size" {
		t.Fatalf("FTP defaults: %+v", info)
	}
	station := `[{"slug":"a","name":"A","url":"https://a.example/","archive":{"destinations":["ftp"]%s}}]`
	for name, change := range map[string]map[string]string{
		"partial S3":          {"OASA_S3_SECRET_KEY": ""},
		"public http":         {"OASA_S3_ENDPOINT": "http://s3.example.com"},
		"partial FTP":         {"OASA_FTP_PASSWORD": ""},
		"implicit FTPS":       {"OASA_FTP_URL": "ftps://ftp.example.test/"},
		"bandwidth":           {"OASA_DESTINATION_KBPS": "x"},
		"unconfigured s3":     {"OASA_S3_ENDPOINT": "", "OASA_S3_BUCKET": "", "OASA_S3_ACCESS_KEY": "", "OASA_S3_SECRET_KEY": "", "OASA_STATIONS": `[{"slug":"a","name":"A","url":"https://a.example/","archive":{"destinations":["s3"]}}]`},
		"FTP size and delete": {"OASA_STATIONS": strings.Replace(station, "%s", "", 1)},
	} {
		env := base()
		for k, v := range change {
			env[k] = v
		}
		_, err := load(env)
		if err == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		if name == "unconfigured s3" && !strings.Contains(err.Error(), "OASA_STATIONS station 1: destination s3 is not configured") ||
			name == "FTP size and delete" && !strings.Contains(err.Error(), "keep_day_files") {
			t.Errorf("%s: %v", name, err)
		}
	}
	env := base()
	env["OASA_FTP_TLS"] = "none"
	env["OASA_STATIONS"] = strings.Replace(station, "%s", `,"keep_day_files":true`, 1)
	if cfg, err := load(env); err != nil || cfg.destinations["ftp"].Info().Encrypted {
		t.Fatalf("plain FTP with kept day files: %v", err)
	}
	env["OASA_FTP_VERIFY"] = "download"
	env["OASA_STATIONS"] = strings.Replace(station, "%s", `,"delete_recordings":true`, 1)
	if _, err := load(env); err != nil {
		t.Fatalf("FTP download verification with deletion: %v", err)
	}
}

func TestArchiveUpdateSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || c.archiveUpdateDays != 14 || c.archiveMetadataLimit != 50 || c.hourGrace != 15*time.Minute ||
		c.archiveMinInterval != 30*time.Second || c.archiveItemSpacing != 2*time.Minute || c.archiveDailyFileCap != 1000 || c.archiveMinKbps != 200 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for key, values := range map[string][]string{
		"OASA_ARCHIVE_UPDATE_DAYS":    {"-1", "400", "x"},
		"OASA_ARCHIVE_METADATA_LIMIT": {"abc", "1001"},
		"OASA_ARCHIVE_HOUR_GRACE":     {"7h", "-1m"},
		"OASA_ARCHIVE_MIN_INTERVAL":   {"2h"},
		"OASA_ARCHIVE_ITEM_SPACING":   {"x"},
		"OASA_ARCHIVE_DAILY_FILE_CAP": {"0", "4501"},
		"OASA_ARCHIVE_MIN_KBPS":       {"7", "1000001", "fast"},
	} {
		for _, value := range values {
			t.Setenv(key, value)
			if _, err := settings(); err == nil {
				t.Errorf("%s=%q accepted", key, value)
			}
		}
		t.Setenv(key, "")
	}
	t.Setenv("OASA_ARCHIVE_UPDATE_DAYS", "0")
	t.Setenv("OASA_ARCHIVE_DAILY_FILE_CAP", "4500")
	t.Setenv("OASA_ARCHIVE_MIN_KBPS", "8")
	if c, err = settings(); err != nil || c.archiveUpdateDays != 0 || c.archiveDailyFileCap != 4500 || c.archiveMinKbps != 8 {
		t.Fatalf("explicit: %v", err)
	}
}

// A process that is killed leaves the temporary copies it was writing: a
// downloaded segment, a rewritten FLAC segment, a tagged day file, and the
// decrypted backup of a restore. The next start removes them and nothing else.
func TestStartRemovesTemporaryCopiesOfAKilledProcess(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	storage := t.TempDir()
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	stale := []string{
		"recordings/test/run-1/.hydrate-0123456789abcdef",
		"recordings/test/offloaded/2026/03/01/.hydrate-0123456789abcdef",
		"recordings/test/run-1/.final-123456.flac",
		"exports/daily/test/.tag-123456.flac",
		"exports/.archiver-export-123456",
		"exports/.archiver-copy-123456/part-0000.mp3",
		"exports/.tag-123456.mp3",
		"exports/.transcribe-plan/piece-123456/audio.wav",
		".restore-0123456789abcdef.db",
		".restore-0123456789abcdef.enc",
	}
	kept := []string{"recordings/test/run-1/segment-000000000.flac", "recordings/test/run-1/run.json", "exports/daily/test/test-20260301.flac",
		"exports/go-finished.mp3", "notes.db"}
	old := time.Now().Add(-72 * time.Hour)
	for _, name := range append(append([]string{}, stale...), kept...) {
		path := filepath.Join(storage, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config{storage: storage, ffmpeg: "ffmpeg", ffprobe: "ffprobe", encoderEffort: "5", autoStart: true,
		adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, listener, runHooks{}) }()
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Get("http://" + listener.Addr().String() + "/api/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	left := func() (names []string) {
		for _, name := range stale {
			if _, err := os.Lstat(filepath.Join(storage, name)); err == nil {
				names = append(names, name)
			}
		}
		return names
	}
	for deadline := time.Now().Add(15 * time.Second); len(left()) > 0 && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	for _, name := range left() {
		t.Errorf("left after a restart: %s", name)
	}
	for _, name := range kept {
		if _, err := os.Stat(filepath.Join(storage, name)); err != nil {
			t.Errorf("a file that is not temporary is gone: %v", err)
		}
	}
}

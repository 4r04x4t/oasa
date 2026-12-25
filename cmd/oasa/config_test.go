package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/server"
	oasasettings "onlineaudiostreamarchiver/internal/settings"
)

// secretFreeExport saves settings and one station in a new data directory
// and returns its default configuration export, as written to a file.
func secretFreeExport(t *testing.T, saved map[string]string) string {
	t.Helper()
	source := t.TempDir()
	env := map[string]string{"OASA_STORAGE": source}
	if _, err := settingsFrom(oasasettings.Lookup(saved, func(k string) string { return env[k] })); err != nil {
		t.Fatalf("the exporting server's settings must be valid: %v", err)
	}
	db, err := server.OpenDatabase(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range saved {
		if _, err := db.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES(?,?,'x')`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO stations(name,slug,stream_url,created_at) VALUES('Export Radio','export-radio','https://c.example/','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	var out bytes.Buffer
	if err := configCommand(context.Background(), config{storage: source}, []string{"export"}, &out); err != nil {
		t.Fatal(err)
	}
	for key, value := range saved {
		if d, _ := oasasettings.Find(key); d.Kind == oasasettings.Secret && strings.Contains(out.String(), value) {
			t.Fatalf("the default export contains %s", key)
		}
	}
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

// checkImportedConfig checks that the station and the plain setting arrived
// and that the settings saved in storage are valid at the next start.
func checkImportedConfig(t *testing.T, storage string) {
	t.Helper()
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	var stations int
	err = db.QueryRow(`SELECT count(*) FROM stations WHERE slug='export-radio'`).Scan(&stations)
	db.Close()
	if err != nil || stations != 1 {
		t.Errorf("the station was not imported: %d %v", stations, err)
	}
	saved, err := server.ReadSettings(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	if saved["OASA_MAX_RECORDERS"] != "3" {
		t.Errorf("a complete setting was not imported: %v", saved)
	}
	if _, err := settingsFrom(oasasettings.Lookup(saved, os.Getenv)); err != nil {
		t.Errorf("the imported settings are refused at the next start: %v", err)
	}
}

// A setting group of which only the secret is missing must not make the
// default (secret-free) export useless: the stations and all other settings
// are still imported on a new server.
func TestSecretFreeExportImportsOnANewServer(t *testing.T) {
	for name, saved := range map[string]map[string]string{
		"telegram": {"OASA_TELEGRAM_TOKEN": "123456:abcdefghijklmnopqrstuvwxyzABCDEFGHI", "OASA_TELEGRAM_MODE": "polling",
			"OASA_TELEGRAM_USERS": "1001", "OASA_TELEGRAM_CHATS": "1001"},
		"ftp": {"OASA_FTP_URL": "ftp://ftp.example/oasa", "OASA_FTP_USER": "oasa", "OASA_FTP_PASSWORD": "ftp-password-1"},
		"s3": {"OASA_S3_ENDPOINT": "https://s3.example", "OASA_S3_BUCKET": "bucket", "OASA_S3_REGION": "us-east-1",
			"OASA_S3_ACCESS_KEY": "s3-access-key-1", "OASA_S3_SECRET_KEY": "s3-secret-key-1"},
		"transcription": {"OASA_TRANSCRIBE_API_URL": "https://api.example/v1/audio/transcriptions",
			"OASA_TRANSCRIBE_API_KEY": "transcribe-key-1", "OASA_TRANSCRIBE_API_MODEL": "whisper-1"},
		"backup":     {"OASA_BACKUP_DESTINATION": "s3", "OASA_BACKUP_KEY": strings.Repeat("k", 40)},
		"workers ai": {"OASA_WORKERS_AI_ACCOUNT": strings.Repeat("a", 32), "OASA_WORKERS_AI_TOKEN": "workers-ai-token-0123456789"},
		"stations copied to s3": {"OASA_S3_ENDPOINT": "https://s3.example", "OASA_S3_BUCKET": "bucket",
			"OASA_S3_ACCESS_KEY": "s3-access-key-1", "OASA_S3_SECRET_KEY": "s3-secret-key-1",
			"OASA_STATIONS": `[{"slug":"a","name":"A","url":"https://a.example/","archive":{"upload":false,"destinations":["s3"]}}]`},
	} {
		t.Run(name, func(t *testing.T) {
			saved["OASA_MAX_RECORDERS"] = "3"
			file := secretFreeExport(t, saved)
			target := t.TempDir()
			t.Setenv("OASA_STORAGE", target)
			var out bytes.Buffer
			if err := configCommand(context.Background(), config{storage: target}, []string{"import", file}, &out); err != nil {
				t.Fatalf("the default export cannot be imported: %v", err)
			}
			var diff server.ConfigDiff
			if err := json.Unmarshal(out.Bytes(), &diff); err != nil {
				t.Fatal(err)
			}
			skipped := 0
			for _, change := range diff.Settings {
				if change.Action == "skip" {
					skipped++
					if change.To != saved[change.Key] {
						t.Errorf("the skipped %s is listed as %q, want %q", change.Key, change.To, saved[change.Key])
					}
				}
			}
			if skipped == 0 {
				t.Error("the settings that were not imported are not listed")
			}
			checkImportedConfig(t, target)
		})
	}
}

// The same document is stored next to every backup, for
// OASA_RESTORE_FROM=s3:config. The restore must create the database.
func TestConfigOnlyRestoreAcceptsExportWithoutBotToken(t *testing.T) {
	file := secretFreeExport(t, map[string]string{"OASA_TELEGRAM_TOKEN": "123456:abcdefghijklmnopqrstuvwxyzABCDEFGHI",
		"OASA_TELEGRAM_MODE": "polling", "OASA_TELEGRAM_USERS": "1001", "OASA_TELEGRAM_CHATS": "1001", "OASA_MAX_RECORDERS": "3"})
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_, store, storage := restoreEnv(t)
	t.Setenv("OASA_RESTORE_FROM", "s3:config")
	s, m := sha256.Sum256(raw), md5.Sum(raw)
	if _, err := store.Put(context.Background(), backup.ConfigKey(backup.Key(time.Now())), file, destination.Fingerprint{
		Size: int64(len(raw)), SHA256: hex.EncodeToString(s[:]), MD5: hex.EncodeToString(m[:]),
	}, func(destination.MultipartState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatalf("the worker cannot start from its own configuration export: %v", err)
	}
	checkImportedConfig(t, storage)
}

// A document that names the webhook mode must not take a running bot's
// polling mode away when this server has no webhook secret, and a server
// that has the secrets imports the whole group.
func TestSecretFreeExportOnAServerWithItsOwnSecrets(t *testing.T) {
	const token = "123456:abcdefghijklmnopqrstuvwxyzABCDEFGHI"
	file := secretFreeExport(t, map[string]string{"OASA_TELEGRAM_TOKEN": token, "OASA_TELEGRAM_MODE": "webhook",
		"OASA_TELEGRAM_SECRET": "webhook-secret-0123456789", "OASA_TELEGRAM_USERS": "1001,1002", "OASA_TELEGRAM_CHATS": "1001",
		"OASA_MAX_RECORDERS": "3"})
	target := t.TempDir()
	for key, value := range map[string]string{"OASA_STORAGE": target, "OASA_TELEGRAM_TOKEN": token, "OASA_TELEGRAM_MODE": "polling",
		"OASA_TELEGRAM_USERS": "1001", "OASA_TELEGRAM_CHATS": "1001"} {
		t.Setenv(key, value)
	}
	if err := configCommand(context.Background(), config{storage: target}, []string{"import", file}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	checkImportedConfig(t, target)
	saved, err := server.ReadSettings(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if mode, ok := saved["OASA_TELEGRAM_MODE"]; ok || saved["OASA_TELEGRAM_USERS"] != "1001,1002" {
		t.Errorf("mode %q, users %q", mode, saved["OASA_TELEGRAM_USERS"])
	}
}

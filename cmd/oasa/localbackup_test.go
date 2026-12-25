package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/server"
)

func TestLocalBackupCopiesTheLiveDatabaseAndKeepsTheNewest(t *testing.T) {
	ctx := context.Background()
	cfg := config{storage: t.TempDir()}
	db, err := server.OpenDatabase(ctx, cfg.storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() // stays open: the service is running
	dir := filepath.Join(t.TempDir(), "backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Two older copies, and a file of the operator's that must stay.
	for _, name := range []string{"oasa-20260101T000000Z.db", "oasa-20260102T000000Z.db", "mine.db"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := localBackup(ctx, cfg, []string{dir, "--keep", "2"}, now, io.Discard); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := []string{"mine.db", "oasa-20260102T000000Z.db", "oasa-20260203T040506Z.db"}
	if !slices.Equal(names, want) {
		t.Fatalf("files: %q, want %q", names, want)
	}
	copied := filepath.Join(dir, "oasa-20260203T040506Z.db")
	if err := backup.ValidateDatabase(ctx, copied); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(copied); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("the copy holds secrets: mode %v, %v", info.Mode().Perm(), err)
	}
}

func TestLocalBackupNeedsADatabase(t *testing.T) {
	cfg := config{storage: t.TempDir()}
	if err := localBackup(context.Background(), cfg, []string{t.TempDir()}, time.Now(), io.Discard); err == nil {
		t.Fatal("a folder without a database was backed up")
	}
	if _, err := os.Stat(filepath.Join(cfg.storage, "data.db")); !os.IsNotExist(err) {
		t.Fatalf("a database was created: %v", err)
	}
	for _, args := range [][]string{nil, {"a", "--keep", "0"}, {"a", "b"}} {
		if err := localBackup(context.Background(), cfg, args, time.Now(), io.Discard); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

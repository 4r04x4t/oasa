package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
)

func TestRestoreConfigOnlyConcurrent(t *testing.T) {
	storage := t.TempDir()
	config := []byte(`{"oasa_config":1,"settings":{"OASA_BACKUP_INTERVAL":"1h"},"stations":[]}`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ready, release := make(chan struct{}, 2), make(chan struct{})
	results := make(chan error, 2)
	validate := func(func(string) string) error {
		ready <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for range 2 {
		go func() {
			results <- RestoreConfigOnly(ctx, storage, config, func(string) string { return "" }, validate)
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("restores did not reach validation")
		}
	}
	close(release)
	succeeded, refused := 0, 0
	for range 2 {
		switch err := <-results; {
		case err == nil:
			succeeded++
		case errors.Is(err, backup.ErrDatabaseExists):
			refused++
		default:
			t.Fatalf("unexpected restore error: %v", err)
		}
	}
	if succeeded != 1 || refused != 1 {
		t.Fatalf("succeeded=%d refused=%d", succeeded, refused)
	}
	if err := backup.ValidateDatabase(ctx, filepath.Join(storage, "data.db")); err != nil {
		t.Fatalf("restored database invalid: %v", err)
	}
}

func TestRestoreConfigOnlyDoesNotModifyConcurrentDatabase(t *testing.T) {
	storage := t.TempDir()
	path := filepath.Join(storage, "data.db")
	config := []byte(`{"oasa_config":1,"settings":{"OASA_BACKUP_INTERVAL":"1h"},"stations":[]}`)
	validate := func(func(string) string) error {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, writeErr := f.Write([]byte("existing fixture"))
		return errors.Join(writeErr, f.Close())
	}
	err := RestoreConfigOnly(context.Background(), storage, config, func(string) string { return "" }, validate)
	if !errors.Is(err, backup.ErrDatabaseExists) {
		t.Fatalf("concurrent database: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "existing fixture" {
		t.Fatalf("existing database changed: %q, %v", got, err)
	}
}

func TestRestoreConfigOnlyPublishesValidDatabase(t *testing.T) {
	storage := t.TempDir()
	config := []byte(`{"oasa_config":1,"settings":{"OASA_BACKUP_INTERVAL":"1h"},"stations":[]}`)
	err := RestoreConfigOnly(context.Background(), storage, config, func(string) string { return "" },
		func(func(string) string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(storage)
	if err != nil || len(entries) != 1 || entries[0].Name() != "data.db" {
		t.Fatalf("restore left staging files: %v, %v", entries, err)
	}
	db, err := OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var interval, integrity string
	if err := db.QueryRow(`SELECT value FROM go_settings WHERE key='OASA_BACKUP_INTERVAL'`).Scan(&interval); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		t.Fatal(err)
	}
	if interval != "1h" || integrity != "ok" {
		t.Fatalf("interval=%q integrity=%q", interval, integrity)
	}
}

func TestRestoreConfigOnlyCleansFailedStage(t *testing.T) {
	storage := t.TempDir()
	config := []byte(`{"oasa_config":1,"settings":{"OASA_BACKUP_INTERVAL":"1h"},"stations":[]}`)
	refused := errors.New("synthetic validation failure")
	err := RestoreConfigOnly(context.Background(), storage, config, func(string) string { return "" },
		func(func(string) string) error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("validation error: %v", err)
	}

	entries, err := os.ReadDir(storage)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed restore left files: %v, %v", entries, err)
	}
}

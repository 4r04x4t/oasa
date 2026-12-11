package backup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDatabaseMissingRefusesDanglingSidecars(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			sidecar := filepath.Join(dir, "data.db"+suffix)
			if err := os.Symlink(filepath.Join(dir, "missing"), sidecar); err != nil {
				t.Fatal(err)
			}
			if missing, err := DatabaseMissing(dir); err == nil || missing {
				t.Fatalf("dangling sidecar accepted: missing=%v err=%v", missing, err)
			}
		})
	}
}

func TestPublishRestoredDatabaseNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data.db")
	plain := filepath.Join(dir, "restore.db")
	if err := os.WriteFile(plain, []byte("restored fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if missing, err := DatabaseMissing(dir); err != nil || !missing {
		t.Fatalf("initial check: missing=%v err=%v", missing, err)
	}
	if err := os.WriteFile(target, []byte("existing fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := publishRestoredDatabase(plain, target); !errors.Is(err, ErrDatabaseExists) {
		t.Fatalf("publish over concurrently created database: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "existing fixture" {
		t.Fatalf("existing database changed: %q, %v", got, err)
	}
	if got, err := os.ReadFile(plain); err != nil || string(got) != "restored fixture" {
		t.Fatalf("staged database changed: %q, %v", got, err)
	}
}

func TestPublishRestoredDatabaseConcurrent(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "data.db")
	paths := []string{filepath.Join(dir, "first.db"), filepath.Join(dir, "second.db")}
	for i, path := range paths {
		if err := os.WriteFile(path, []byte{byte('a' + i)}, 0600); err != nil {
			t.Fatal(err)
		}

	}
	start := make(chan struct{})
	results := make(chan error, len(paths))
	for _, path := range paths {
		go func() {
			<-start
			results <- publishRestoredDatabase(path, target)
		}()
	}
	close(start)
	succeeded, refused := 0, 0
	for range paths {
		switch err := <-results; {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrDatabaseExists):
			refused++
		default:
			t.Fatalf("unexpected publication error: %v", err)
		}
	}
	if succeeded != 1 || refused != 1 {
		t.Fatalf("succeeded=%d refused=%d", succeeded, refused)
	}
	if got, err := os.ReadFile(target); err != nil || (string(got) != "a" && string(got) != "b") {
		t.Fatalf("published database=%q err=%v", got, err)
	}
}

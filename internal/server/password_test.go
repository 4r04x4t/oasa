package server

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLegacyPasswordHash(t *testing.T) {
	got, err := passwordHash("sample-passphrase", "0123456789abcdef0123456789abcdef")
	if err != nil || got != "59e0d3ec1981b97bd85f0c781fb87bd025008b3bd27da83fc71cfc130135e560" {
		t.Fatalf("legacy hash=%q error=%v", got, err)
	}
}

func TestBootstrapAndExistingCredentials(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Bootstrap(ctx, db, "", ""); err == nil {
		t.Fatal("accepted missing administrator credentials")
	}
	const identifier = "TEST-IDENTITY-01"
	const password = "test-passphrase-long"
	if err := Bootstrap(ctx, db, identifier, password); err != nil {
		t.Fatal(err)
	}
	user, err := authenticate(ctx, db, identifier, password)
	if err != nil || user.Identifier != identifier || user.Role != "admin" {
		t.Fatalf("user=%+v error=%v", user, err)
	}
	if _, err := authenticate(ctx, db, identifier, "wrong"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unexpected authentication result: %v", err)
	}
	if err := Bootstrap(ctx, db, "NEW-IDENTITY--01", "different-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(ctx, db, identifier, password); err != nil {
		t.Fatalf("existing user changed: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "data.db"))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("database permissions=%v error=%v", info, err)
	}
}

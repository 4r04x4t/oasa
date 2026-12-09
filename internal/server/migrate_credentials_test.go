package server

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestLegacyUserNeedsOfflinePasswordRotation(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	salt := "existing-test-salt"
	hash, err := passwordHash("old-passphrase-long", salt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(identifier,password_hash,salt,role,created_at)
		VALUES('TEST-IDENTITY-01',?,?,'admin','2026-01-01')`, hash, salt); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(ctx, db, "", ""); err == nil {
		t.Fatal("unmigrated admin allowed startup")
	}
	if _, err := authenticate(ctx, db, "TEST-IDENTITY-01", "old-passphrase-long"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unmigrated user logged in: %v", err)
	}
	if err := MigrateLegacyUser(ctx, db, "TEST-IDENTITY-01", "wrong", "new-passphrase-long"); err == nil {
		t.Fatal("migration accepted wrong password")
	}
	var preserved string
	if err := db.QueryRow("SELECT password_hash FROM users WHERE identifier='TEST-IDENTITY-01'").Scan(&preserved); err != nil || preserved != hash {
		t.Fatal("failed migration changed legacy credentials")
	}
	if err := MigrateLegacyUser(ctx, db, "TEST-IDENTITY-01", "old-passphrase-long", "new-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if err := Bootstrap(ctx, db, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticate(ctx, db, "TEST-IDENTITY-01", "new-passphrase-long"); err != nil {
		t.Fatalf("new credentials rejected: %v", err)
	}
	if _, err := authenticate(ctx, db, "TEST-IDENTITY-01", "old-passphrase-long"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old password still accepted: %v", err)
	}
	if err := MigrateLegacyUser(ctx, db, "TEST-IDENTITY-01", "new-passphrase-long", "different-passphrase"); err == nil {
		t.Fatal("migrated user was migrated again")
	}
}

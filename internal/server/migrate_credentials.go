package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// MigrateLegacyUser is an offline operator action. It preserves the legacy
// user row and requires a new password before enabling it in the Go service.
func MigrateLegacyUser(ctx context.Context, db *sql.DB, identifier, currentPassword, newPassword string) error {
	if db == nil || len(currentPassword) > 1024 || len(newPassword) < 12 || len(newPassword) > 1024 ||
		newPassword == currentPassword || strings.TrimSpace(identifier) == "" {
		return errors.New("invalid credential migration inputs")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	var hash, salt string
	var approved int
	err = tx.QueryRowContext(ctx, `SELECT u.id,u.password_hash,u.salt,
		EXISTS(SELECT 1 FROM go_approved_users a WHERE a.user_id=u.id)
		FROM users u WHERE u.identifier=?`, strings.TrimSpace(identifier)).Scan(&id, &hash, &salt, &approved)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("legacy user not found")
		}
		return fmt.Errorf("read legacy user: %w", err)
	}
	if approved != 0 {
		return errors.New("user already migrated")
	}
	actual, err := passwordHash(currentPassword, salt)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(hash)) != 1 {
		return errors.New("legacy credentials are invalid")
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	newSalt := hex.EncodeToString(random)
	newHash, err := passwordHash(newPassword, newSalt)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE users SET password_hash=?,salt=? WHERE id=? AND password_hash=? AND salt=?", newHash, newSalt, id, hash, salt)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("legacy credentials changed during migration")
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO go_approved_users(user_id) VALUES(?)", id); err != nil {
		return err
	}
	return tx.Commit()
}

package server

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const legacyIterations = 100000

func passwordHash(password, salt string) (string, error) {
	hash, err := pbkdf2.Key(sha256.New, password, []byte(salt), legacyIterations, 32)
	if err != nil {
		return "", err
	}

	return hex.EncodeToString(hash), nil
}

// Bootstrap creates one administrator only when the database has no users.
// Credentials must be supplied explicitly; existing users are never changed.
func Bootstrap(ctx context.Context, db *sql.DB, identifier, password string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&count); err != nil {
		return err
	}
	if count != 0 {
		var admins int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users u JOIN go_approved_users a ON a.user_id=u.id
			WHERE u.role='admin'`).Scan(&admins); err != nil {
			return err
		}
		if admins == 0 {
			return errors.New("existing users require explicit offline credential migration before startup")
		}
		return tx.Commit()
	}
	identifier = strings.TrimSpace(identifier)
	if utf8.RuneCountInString(identifier) != 16 || len(password) < 12 || len(password) > 1024 {
		return errors.New("first administrator requires a 16-character identifier and password of at least 12 bytes")
	}
	if err := insertUser(ctx, tx, identifier, password, "admin"); err != nil {
		return fmt.Errorf("create administrator: %w", err)
	}
	return tx.Commit()
}

// insertUser adds a user who can log in; the caller has checked the
// identifier and the password.
func insertUser(ctx context.Context, tx *sql.Tx, identifier, password, role string) error {
	saltBytes := make([]byte, 16)
	if _, err := rand.Read(saltBytes); err != nil {
		return err
	}
	salt := hex.EncodeToString(saltBytes)
	hash, err := passwordHash(password, salt)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO users (identifier,password_hash,salt,role,created_at)
		VALUES (?,?,?,?,?)`, identifier, hash, salt, role, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO go_approved_users(user_id) VALUES(?)", id)
	return err
}

type User struct {
	ID         int64  `json:"id"`
	Identifier string `json:"identifier"`
	Role       string `json:"role"`
}

func authenticate(ctx context.Context, db *sql.DB, identifier, password string) (User, error) {
	var user User
	var hash, salt string
	err := db.QueryRowContext(ctx, `SELECT u.id,u.identifier,u.role,u.password_hash,u.salt FROM users u
		JOIN go_approved_users a ON a.user_id=u.id WHERE u.identifier=?`, strings.TrimSpace(identifier)).
		Scan(&user.ID, &user.Identifier, &user.Role, &hash, &salt)
	if errors.Is(err, sql.ErrNoRows) {
		// Still perform the KDF to reduce account enumeration timing differences.
		_, err = passwordHash(password, "00000000000000000000000000000000")
		if err != nil {
			return User{}, err
		}
		return User{}, sql.ErrNoRows
	}
	if err != nil {
		return User{}, err
	}
	actual, err := passwordHash(password, salt)
	if err != nil {
		return User{}, err
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(hash)) != 1 {
		return User{}, sql.ErrNoRows
	}
	if _, err := db.ExecContext(ctx, "UPDATE users SET last_login=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), user.ID); err != nil {
		return User{}, err
	}
	return user, nil
}

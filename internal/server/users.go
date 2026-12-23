package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Users besides the administrator are added and removed offline, with the
// commands oasa add-user and oasa remove-user.

// AddViewer adds a user without administrator rights.
func AddViewer(ctx context.Context, db *sql.DB, identifier, password string) error {
	identifier = strings.TrimSpace(identifier)
	if utf8.RuneCountInString(identifier) != 16 || len(password) < 12 || len(password) > 1024 {
		return errors.New("a user needs a 16-character identifier and a password of 12 to 1024 bytes")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var admins, used int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM users u JOIN go_approved_users a ON a.user_id=u.id WHERE u.role='admin'),
		(SELECT count(*) FROM users WHERE identifier=?)`, identifier).Scan(&admins, &used); err != nil {
		return err
	}
	if admins == 0 {
		// The service creates its administrator only in an empty database.
		return errors.New("there is no administrator yet; start the service once first")
	}
	if used > 0 {
		return errors.New("this identifier is already in use")
	}
	if err := insertUser(ctx, tx, identifier, password, "viewer"); err != nil {
		return fmt.Errorf("create user: %w", err)
	}
	if err := writeAudit(ctx, tx, time.Now(), auditEntry{ActorKind: "cli", Actor: cliActor(), Action: "user.add", ObjectKind: "user",
		ObjectID: identifier, Outcome: "completed"}); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveUser takes the login of a user who is not an administrator. The row
// stays, so that the identifier is never given to somebody else.
func RemoveUser(ctx context.Context, db *sql.DB, identifier string) error {
	identifier = strings.TrimSpace(identifier)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM go_approved_users WHERE user_id IN
		(SELECT id FROM users WHERE identifier=? AND COALESCE(role,'admin')<>'admin')`, identifier)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errors.New("there is no such user without administrator rights")
	}
	if err := writeAudit(ctx, tx, time.Now(), auditEntry{ActorKind: "cli", Actor: cliActor(), Action: "user.remove", ObjectKind: "user",
		ObjectID: identifier, Outcome: "completed"}); err != nil {
		return err
	}
	return tx.Commit()
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"onlineaudiostreamarchiver/internal/server"
)

// userCommand adds or removes a web user without administrator rights
// (oasa add-user, oasa remove-user) while the service is stopped. Identifier
// and password come from the environment, so that they are not in the process
// list or the shell history.
func userCommand(ctx context.Context, cfg config, command string, out io.Writer) (result error) {
	lock, err := server.AcquireLock(cfg.storage)
	if err != nil {
		return fmt.Errorf("stop the service first: %w", err)
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	db, err := server.OpenDatabase(ctx, cfg.storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	identifier := os.Getenv("OASA_USER_ID")
	if command == "remove-user" {
		if err := server.RemoveUser(ctx, db, identifier); err != nil {
			return err
		}
		fmt.Fprintln(out, "The user can no longer log in.")
		return nil
	}
	if err := server.AddViewer(ctx, db, identifier, os.Getenv("OASA_USER_PASSWORD")); err != nil {
		return err
	}
	fmt.Fprintln(out, "The user was added without administrator rights.")
	return nil
}

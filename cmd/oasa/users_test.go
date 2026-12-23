package main

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/server"
)

// TestUserCommands runs `oasa add-user` and `oasa remove-user` as separate
// processes: they give a colleague a login without administrator rights and
// take it back, offline, and never touch an administrator.
func TestUserCommands(t *testing.T) {
	if command := os.Getenv("OASA_TEST_USER_COMMAND"); command != "" {
		os.Args = []string{"oasa", command}
		main()
		return
	}
	dir := t.TempDir()
	ctx := context.Background()
	db, err := server.OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Bootstrap(ctx, db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(command, id, password string) (string, error) {
		c := exec.Command(os.Args[0], "-test.run=^TestUserCommands$")
		c.Env = append(os.Environ(), "OASA_TEST_USER_COMMAND="+command, "OASA_STORAGE="+dir, "OASA_USER_ID="+id, "OASA_USER_PASSWORD="+password)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	// role returns the role of a user who can log in, "" for anybody else.
	role := func(id string) string {
		t.Helper()
		db, err := server.OpenDatabase(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var role string
		if err := db.QueryRow(`SELECT u.role FROM users u JOIN go_approved_users a ON a.user_id=u.id WHERE u.identifier=?`, id).
			Scan(&role); err != nil && err != sql.ErrNoRows {
			t.Fatal(err)
		}
		return role
	}
	if out, err := run("add-user", "TEST-LISTENER-01", "listener-passphrase"); err != nil {
		t.Fatalf("add-user: %v: %s", err, out)
	}
	if got := role("TEST-LISTENER-01"); got != "viewer" {
		t.Fatalf("role of the new user: %q, want viewer", got)
	}
	for name, c := range map[string][3]string{
		"existing user":         {"add-user", "TEST-LISTENER-01", "another-passphrase"},
		"existing admin":        {"add-user", "TEST-IDENTITY-01", "another-passphrase"},
		"short identifier":      {"add-user", "listener", "another-passphrase"},
		"short password":        {"add-user", "TEST-LISTENER-02", "short"},
		"removing the admin":    {"remove-user", "TEST-IDENTITY-01", ""},
		"removing an unknown":   {"remove-user", "TEST-LISTENER-09", ""},
		"removing with no name": {"remove-user", "", ""},
	} {
		if out, err := run(c[0], c[1], c[2]); err == nil {
			t.Errorf("%s was accepted: %s", name, out)
		}
	}
	if out, err := run("remove-user", "TEST-LISTENER-01", ""); err != nil {
		t.Fatalf("remove-user: %v: %s", err, out)
	}
	if listener, admin := role("TEST-LISTENER-01"), role("TEST-IDENTITY-01"); listener != "" || admin != "admin" {
		t.Errorf("after the removal: listener %q, administrator %q", listener, admin)
	}
}

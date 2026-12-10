package server

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestConfirmPasswordIsRateLimitedAndLeavesLastLogin(t *testing.T) {
	s, _ := epgServer(t)
	admin := s.sessions["admin"].user
	ctx := context.Background()
	if err := s.confirmPassword(ctx, admin, adminPassword); err != nil {
		t.Fatalf("right password: %v", err)
	}
	var lastLogin sql.NullString
	s.DB.QueryRow(`SELECT last_login FROM users WHERE id=?`, admin.ID).Scan(&lastLogin)
	if lastLogin.Valid {
		t.Fatal("confirming a password changed last_login")
	}
	if err := s.confirmPassword(ctx, User{ID: 12345}, adminPassword); !errors.Is(err, errConfirmWrong) {
		t.Fatalf("unknown user: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := s.confirmPassword(ctx, admin, "wrong"); !errors.Is(err, errConfirmWrong) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := s.confirmPassword(ctx, admin, adminPassword); !errors.Is(err, errConfirmLimited) {
		t.Fatalf("after 5 failures: %v", err)
	}
	if err := s.confirmPassword(ctx, admin, ""); !errors.Is(err, errConfirmLimited) {
		t.Fatalf("empty password while limited: %v", err)
	}
}

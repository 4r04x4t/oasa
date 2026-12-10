package server

import (
	"context"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/telegram"
)

func TestTelegramRefreshQueuesInTx(t *testing.T) {
	s, _, _ := uploadingFixture(t, "")
	ctx := context.Background()
	for _, language := range []string{"en", "hu"} {
		h := &TelegramCommands{Language: language}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "refresh", Argument: "1:2026-03-01"})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"en": "has been queued", "hu": "sorba állítva"}[language]
		if !strings.Contains(reply, want) {
			t.Fatalf("%s reply %q", language, reply)
		}
		// Rolled back: no request stays.
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		var rows int
		_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_metadata WHERE refresh_requested_at!=''`).Scan(&rows)
		if rows != 0 {
			t.Fatal("refresh request survived the rollback")
		}
	}
	h := &TelegramCommands{Language: "en"}
	tx, _ := s.DB.BeginTx(ctx, nil)
	if _, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "refresh", Argument: "1:2026-03-01"}); err != nil {
		t.Fatal(err)
	}
	reply, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "refresh", Argument: "1:2026-03-05"})
	if err != nil || !strings.Contains(reply, "has not been uploaded") {
		t.Fatalf("unknown day: %q %v", reply, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var forced int
	_ = s.DB.QueryRow(`SELECT forced FROM go_daily_archive_metadata WHERE refresh_requested_at!=''`).Scan(&forced)
	if forced != 1 {
		t.Fatal("refresh not stored")
	}
	// /day shows the description state and the item link.
	tx, _ = s.DB.BeginTx(ctx, nil)
	defer tx.Rollback()
	day, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "day", Argument: "1:2026-03-01", UserID: 1, ChatID: 1})
	if err != nil || !strings.Contains(day, "Archive.org description: checking") || !strings.Contains(day, "archive.org/details/testradio-20260301") {
		t.Fatalf("/day: %q %v", day, err)
	}
}

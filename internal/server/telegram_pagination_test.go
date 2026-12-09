package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/telegram"
)

func TestTelegramHistoryPagination(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Test','test','https://invalid.example','2026-01-01')"); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 11; i++ {
		if _, err := db.Exec("INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,?,?,?,'2026-01-01')",
			fmt.Sprintf("Track-%02d", i), "2026-01-01T00:00:00Z", i); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	h := &TelegramCommands{}
	first, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "history", Argument: "1"})
	if err != nil || !strings.Contains(first, "Track-11") || strings.Contains(first, "Track-01") {
		t.Fatalf("first page: %q, %v", first, err)
	}
	second, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "history", Argument: "1:2"})
	if err != nil || !strings.Contains(second, "Track-01") || strings.Contains(second, "Track-11") {
		t.Fatalf("second page: %q, %v", second, err)
	}
}

package server

import (
	"context"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

func TestTelegramSendQueuesACopy(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	h := &TelegramCommands{Language: "en", Destinations: map[string]bool{"s3": true}, Now: f.s.Now}
	tx, err := f.s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for argument, want := range map[string]string{"go-clip1 ftp": "This destination is not configured.", "go-none s3": "Completed clip not found."} {
		if reply, err := h.queueSend(ctx, tx, argument); err != nil || reply != want {
			t.Fatalf("%s: %q %v", argument, reply, err)
		}
	}
	if reply, err := h.queueSend(ctx, tx, "go-clip1 s3"); err != nil || reply != "The copy has been queued." {
		t.Fatalf("send: %q %v", reply, err)
	}
	if reply, _ := h.queueSend(ctx, tx, "go-clip1 s3"); reply != "This clip is already being copied there." {
		t.Fatalf("duplicate: %q", reply)
	}
	var deleteLocal int
	if err := tx.QueryRow(`SELECT delete_local FROM go_destination_uploads`).Scan(&deleteLocal); err != nil || deleteLocal != 0 {
		t.Fatalf("the bot may only copy: %d %v", deleteLocal, err)
	}
	jobs, err := h.handleText(ctx, tx, telegram.AcceptedUpdate{Command: "jobs"})
	if err != nil || !strings.Contains(jobs, "S3 copy clips/radio/2026-03-01/go-clip1.mp3: pending") {
		t.Fatalf("jobs: %q %v", jobs, err)
	}
	if !strings.Contains(h.help(), "/send JOB s3|ftp") {
		t.Fatal("help has no /send line")
	}
	if i18n.T("hu", "/send JOB s3|ftp - private copy of a clip (admin)") == "/send JOB s3|ftp - private copy of a clip (admin)" ||
		i18n.T("hu", "%s copy %s: %s") == "%s copy %s: %s" {
		t.Fatal("the /send help line or the copy line has no Hungarian translation")
	}
}

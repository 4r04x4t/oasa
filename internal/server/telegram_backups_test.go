package server

import (
	"context"
	"strings"
	"testing"
)

// /backups is admin-only, like GET /api/backups: the last backup's time
// and size and the last failure text are not shown to other allowed users.
func TestTelegramBackupsReportIsAdminOnly(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO go_backups(destination,status,size_bytes,error,created_at,updated_at)
		VALUES('s3','verified',123456,'','2026-12-09T01:00:00Z','2026-12-09T01:00:00Z'),
		('s3','failed',0,'bucket unreachable','2026-12-10T01:00:00Z','2026-12-10T01:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	h := &TelegramCommands{Backups: func() bool { return true }}
	if reply := handleReply(t, db, h, as(viewer, "backups", ""), nil); reply.Text != "Backup status is shown to admins only." ||
		strings.Contains(reply.Text, "bucket unreachable") {
		t.Fatalf("viewer: %q", reply.Text)
	}
	if reply := handleReply(t, db, &TelegramCommands{Language: "hu"}, as(viewer, "backups", ""), nil); reply.Text != "A mentések állapotát csak admin láthatja." {
		t.Fatalf("Hungarian viewer: %q", reply.Text)
	}
	reply := handleReply(t, db, h, as(admin, "backups", ""), nil)
	if !strings.Contains(reply.Text, "Last backup: 2026-12-09T01:00:00Z") || !strings.Contains(reply.Text, "bucket unreachable") {
		t.Fatalf("admin: %q", reply.Text)
	}
	if help := h.help(); !strings.Contains(help, "\n/backups - backups and offload (admin)\n") {
		t.Fatalf("help: %q", help)
	}
}

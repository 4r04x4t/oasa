package server

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

func tgHandle(t *testing.T, s *Server, h *TelegramCommands, update telegram.AcceptedUpdate) string {
	t.Helper()
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	reply, err := h.Handle(context.Background(), tx, update)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return reply
}

func treeSnapshot(t *testing.T, root string) string {
	t.Helper()
	var names []string
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !strings.Contains(path, "data.db") {
			names = append(names, path+":"+info.ModTime().String())
		}
		return nil
	})
	sort.Strings(names)
	return strings.Join(names, "\n")
}

func TestTelegramManagementTwoSteps(t *testing.T) {
	s := manageServer(t)
	now := manageNow
	h := &TelegramCommands{Language: "en", Now: func() time.Time { return now }}
	base := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", base)
	range1 := telegram.AcceptedUpdate{ID: 500, UserID: 10, ChatID: 20, Command: "delete_range", Argument: "1 2026-12-01T05:00:00Z 2026-12-01T07:00:00Z", Admin: true}
	if reply := tgHandle(t, s, h, range1); !strings.Contains(reply, "turned off") {
		t.Fatalf("off: %s", reply)
	}
	h.Manage = true
	before := treeSnapshot(t, filepath.Dir(s.Recordings))
	reply := tgHandle(t, s, h, range1)
	if !strings.Contains(reply, "Delete 1 recordings") || !strings.Contains(reply, "/confirm op-tg500") {
		t.Fatalf("request: %s", reply)
	}
	if status, _, _ := opState(t, s, "op-tg500"); status != "awaiting_confirmation" {
		t.Fatal(status)
	}
	confirm := func(user, chat int64) string {
		return tgHandle(t, s, h, telegram.AcceptedUpdate{ID: 501, UserID: user, ChatID: chat, Command: "confirm", Argument: "op-tg500", Admin: true})
	}
	if reply := confirm(11, 20); reply != "Nothing to confirm." {
		t.Fatalf("other user: %s", reply)
	}
	if reply := confirm(10, 21); reply != "Nothing to confirm." {
		t.Fatalf("other chat: %s", reply)
	}
	now = manageNow.Add(11 * time.Minute)
	if reply := confirm(10, 20); reply != "Nothing to confirm." {
		t.Fatalf("expired: %s", reply)
	}
	now = manageNow.Add(time.Minute)
	if reply := confirm(10, 20); reply != "Confirmed; the operation is queued." {
		t.Fatalf("confirm: %s", reply)
	}
	if after := treeSnapshot(t, filepath.Dir(s.Recordings)); after != before {
		t.Fatal("Telegram handlers changed files")
	}
	if status, _, _ := opState(t, s, "op-tg500"); status != "pending" ||
		count(t, s, `SELECT count(*) FROM go_audit_log WHERE op_id='op-tg500' AND outcome='confirmed' AND actor_kind='telegram'`) != 1 {
		t.Fatal("not queued or not audited")
	}
	drainOps(t, s)
	if status, _, message := opState(t, s, "op-tg500"); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	// An unconfirmed request expires.
	clipFixture(t, s, "go-c1", "completed")
	reply = tgHandle(t, s, h, telegram.AcceptedUpdate{ID: 600, UserID: 10, ChatID: 20, Command: "delete_clip", Argument: "go-c1", Admin: true})
	if !strings.Contains(reply, "Morning") {
		t.Fatalf("clip: %s", reply)
	}
	s.Now = func() time.Time { return manageNow.Add(time.Hour) }
	if err := s.managementPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := opState(t, s, "op-tg600"); status != "cancelled" {
		t.Fatalf("not expired: %s", status)
	}
	if count(t, s, `SELECT count(*) FROM export_jobs WHERE status='completed'`) != 1 {
		t.Fatal("an unconfirmed clip deletion changed the clip")
	}
	if reply := tgHandle(t, s, h, telegram.AcceptedUpdate{ID: 700, UserID: 10, ChatID: 20, Command: "ops", Admin: true}); !strings.Contains(reply, "op-tg500 range-delete completed") {
		t.Fatalf("ops: %s", reply)
	}
}

// /help lists /confirm and /cancel_op, which the management flow accepts.
func TestTelegramHelpListsConfirmAndCancelOp(t *testing.T) {
	for language, want := range map[string]string{"en": "/confirm, /cancel_op - confirm or withdraw the pending deletion (admin)",
		"hu": "/confirm, /cancel_op - a függő törlés megerősítése vagy visszavonása (admin)"} {
		help := (&TelegramCommands{Language: language}).help()
		if !strings.Contains(help, "\n"+want+"\n") {
			t.Errorf("%s help lacks %q:\n%s", language, want, help)
		}
	}
}

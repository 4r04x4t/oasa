package telegram

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestReadyReplyIsNotSentAfterAuthorizationRevoked(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{20: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inbox.accept(ctx, 1, 10, 20, "help", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE go_telegram_inbox SET status='ready',reply='private data' WHERE update_id=1"); err != nil {
		t.Fatal(err)
	}
	delete(inbox.AllowedChats, 20)
	sender := &fakeSender{}
	dispatch := &Dispatcher{Inbox: inbox, Handler: &fakeHandler{}, Sender: sender}
	if err := dispatch.process(ctx); err != nil {
		t.Fatal(err)
	}
	var status, reply string
	if err := db.QueryRow("SELECT status,reply FROM go_telegram_inbox WHERE update_id=1").Scan(&status, &reply); err != nil || status != "failed" || reply != "" || sender.calls != 0 {
		t.Fatalf("status=%s reply=%q sends=%d err=%v", status, reply, sender.calls, err)
	}
}

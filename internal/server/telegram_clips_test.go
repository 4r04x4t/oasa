package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

func TestTelegramClipAndShareAreDurableAndAdminOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	exports := filepath.Join(dir, "exports")
	if err := os.Mkdir(exports, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01');
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(1,'part.mp3','part.mp3','2026-01-01T00:00:00Z','2026-01-01T00:00:05Z','completed','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	inbox := &telegram.Inbox{DB: db, Secret: "test-webhook-secret", AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{10: true, 20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	messenger := localMessenger{messages: make(chan string, 3)}
	dispatcher := &telegram.Dispatcher{Inbox: inbox, Handler: &TelegramCommands{Exports: exports, PublicURL: "https://example.test"}, Sender: messenger}
	done := make(chan error, 1)
	go func() { done <- dispatcher.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("dispatcher: %v", err)
		}
	}()
	send := func(payload string) int {
		req := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(payload))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, req)
		return w.Code
	}
	command := `/clip 1 2026-01-01T00:00:01Z 2026-01-01T00:00:03Z`
	viewer := `{"update_id":86,"message":{"from":{"id":11},"chat":{"id":20,"type":"private"},"text":"` + command + `"}}`
	if code, _ := inbox.Accept(ctx, []byte(viewer)); code != http.StatusForbidden {
		t.Fatalf("viewer clip=%d", code)
	}
	admin := `{"update_id":87,"message":{"from":{"id":10},"chat":{"id":20,"type":"private"},"text":"` + command + `"}}`
	for i := 0; i < 2; i++ {
		if code := send(admin); code != http.StatusOK {
			t.Fatalf("admin clip=%d", code)
		}
	}
	select {
	case <-messenger.messages:
	case <-time.After(5 * time.Second):
		t.Fatal("clip not dispatched")
	}
	var id, path, status string
	if err := db.QueryRow("SELECT id,output_path,status FROM export_jobs").Scan(&id, &path, &status); err != nil || status != "pending" {
		t.Fatalf("clip status=%q err=%v", status, err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM export_jobs").Scan(&count); err != nil || count != 1 {
		t.Fatalf("duplicate exports=%d err=%v", count, err)
	}
	if err := os.WriteFile(path, []byte("synthetic clip"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE export_jobs SET status='completed' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	// Share links are bearer URLs: the chat must be the admin's private chat.
	share := `{"update_id":88,"message":{"from":{"id":10},"chat":{"id":10,"type":"private"},"text":"/share ` + id + `"}}`
	if code := send(share); code != http.StatusOK {
		t.Fatalf("share=%d", code)
	}
	var reply string
	select {
	case reply = <-messenger.messages:
	case <-time.After(5 * time.Second):
		t.Fatal("share not dispatched")
	}
	_, token, ok := strings.Cut(reply, "https://example.test/share/")
	if !ok {
		t.Fatalf("missing share link: %s", reply)
	}
	app := New(db, "", exports, false)
	req := httptest.NewRequest(http.MethodGet, "/share/"+token, nil)
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "synthetic clip" {
		t.Fatalf("share download=%d %q", w.Code, w.Body)
	}
}

func TestTelegramClipFormats(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := OpenDatabase(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'AAC','aac','https://invalid.example',0,'2026-01-01'),(2,'Mixed','mixed','https://invalid.example',0,'2026-01-01');
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,status,created_at) VALUES
		(1,'a.aac','a.aac','2026-01-01T00:00:00Z','2026-01-01T00:00:05Z','completed','2026-01-01'),
		(1,'b.aac','b.aac','2026-01-01T00:00:05Z','2026-01-01T00:00:10Z','completed','2026-01-01'),
		(2,'a.mp3','a.mp3','2026-01-01T00:00:00Z','2026-01-01T00:00:05Z','completed','2026-01-01'),
		(2,'b.aac','b.aac','2026-01-01T00:00:05Z','2026-01-01T00:00:10Z','completed','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	h := &TelegramCommands{Exports: filepath.Join(dir, "exports")}
	clip := func(argument string) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		reply, err := h.queueClip(ctx, tx, argument)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	job := func(reply string) (format, bitrate, filename string) {
		t.Helper()
		id, _, ok := strings.Cut(strings.TrimPrefix(reply, "The clip has been queued: "), "\n")
		if !ok || !strings.HasPrefix(id, "go-") {
			t.Fatalf("reply %q", reply)
		}
		if err := db.QueryRow("SELECT format,bitrate,output_filename FROM export_jobs WHERE id=?", id).Scan(&format, &bitrate, &filename); err != nil {
			t.Fatal(err)
		}
		return format, bitrate, filename
	}
	const span = "2026-01-01T00:00:02Z 2026-01-01T00:00:08Z"
	if format, bitrate, filename := job(clip("1 " + span + " copy")); format != "copy" || bitrate != "" || !strings.HasSuffix(filename, ".aac") {
		t.Fatalf("copy: %s %s %s", format, bitrate, filename)
	}
	if format, bitrate, filename := job(clip("1 " + span + " opus")); format != "opus" || bitrate != "96k" || !strings.HasSuffix(filename, ".opus") {
		t.Fatalf("opus: %s %s %s", format, bitrate, filename)
	}
	// Three fields: plain /clip and inbox rows from before the upgrade.
	if format, bitrate, filename := job(clip("1 " + span)); format != "mp3" || bitrate != "192k" || !strings.HasSuffix(filename, ".mp3") {
		t.Fatalf("plain: %s %s %s", format, bitrate, filename)
	}
	var before int
	if err := db.QueryRow("SELECT count(*) FROM export_jobs").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if reply := clip("2 " + span + " copy"); reply != "The selected recordings use more than one format; choose MP3, Opus or FLAC" {
		t.Fatalf("mixed reply %q", reply)
	}
	if reply := clip("1 " + span + " wav"); reply != "Clip requests are unavailable or the request is invalid." {
		t.Fatalf("invalid format reply %q", reply)
	}
	h.Language = "hu"
	if reply := clip("2 " + span + " copy"); !strings.Contains(reply, "több formátumot") {
		t.Fatalf("Hungarian reply %q", reply)
	}
	var after int
	if err := db.QueryRow("SELECT count(*) FROM export_jobs").Scan(&after); err != nil || after != before {
		t.Fatalf("rejected clips were queued: %d -> %d", before, after)
	}
}

// /share follows the rule of /get and /day: a bearer link is only posted
// for an admin in a private chat, and never when downloads are off.
func TestTelegramShareNeedsPrivateAdminChatAndDownloads(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'R','r','https://x.example',0,'x');
		INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-1',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:01Z','completed','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	shares := func() int {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM share_tokens").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	group := telegram.AcceptedUpdate{UserID: 10, ChatID: -20, Admin: true}
	for name, tc := range map[string]struct {
		h    *TelegramCommands
		u    telegram.AcceptedUpdate
		want string
	}{
		"group chat":      {&TelegramCommands{PublicURL: "https://example.test", Downloads: "admins"}, group, "Download links are only sent in a private chat with the bot."},
		"group, users":    {&TelegramCommands{PublicURL: "https://example.test", Downloads: "users"}, group, "Download links are only sent in a private chat with the bot."},
		"downloads off":   {&TelegramCommands{PublicURL: "https://example.test", Downloads: "off"}, admin, "Downloading through the bot is turned off."},
		"not an admin":    {&TelegramCommands{PublicURL: "https://example.test", Downloads: "users"}, viewer, "Ask an admin in a private chat for a download link."},
		"Hungarian group": {&TelegramCommands{PublicURL: "https://example.test", Language: "hu"}, group, "Letöltési linket a bot csak privát csevegésben küld."},
	} {
		if reply := handleReply(t, db, tc.h, as(tc.u, "share", "go-1"), nil); reply.Text != tc.want || shares() != 0 {
			t.Errorf("%s: %q, %d share tokens", name, reply.Text, shares())
		}
	}
	h := &TelegramCommands{PublicURL: "https://example.test", Downloads: "admins"}
	reply := handleReply(t, db, h, as(admin, "share", "go-1"), nil)
	if !strings.Contains(reply.Text, "\nhttps://example.test/share/") || shares() != 1 {
		t.Fatalf("private admin: %q, %d share tokens", reply.Text, shares())
	}
}

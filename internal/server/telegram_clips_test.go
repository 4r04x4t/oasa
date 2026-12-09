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
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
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
	if code := send(viewer); code != http.StatusForbidden {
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
	share := `{"update_id":88,"message":{"from":{"id":10},"chat":{"id":20,"type":"private"},"text":"/share ` + id + `"}}`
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

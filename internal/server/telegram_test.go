package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

type localMessenger struct{ messages chan string }

func (m localMessenger) SendMessage(_ context.Context, _ int64, text string) error {
	m.messages <- text
	return nil
}
func (m localMessenger) AnswerCallback(context.Context, string) error { return nil }

func TestTelegramRecordingCommandQueuesOneDurableIntent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at)
		VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	recorder := &fakeRecorder{state: "stopped"}
	app := New(db, "", "", false)
	app.Recorders = recorder
	inbox := &telegram.Inbox{DB: db, Secret: "test-webhook-secret", AllowedUsers: map[int64]bool{10: true},
		AllowedChats: map[int64]bool{20: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	messenger := localMessenger{messages: make(chan string, 2)}
	dispatcher := &telegram.Dispatcher{Inbox: inbox, Handler: &TelegramCommands{Recorders: recorder}, Sender: messenger}
	done := make(chan error, 1)
	go func() { done <- dispatcher.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("dispatcher: %v", err)
		}
	}()
	payload := `{"update_id":42,"message":{"from":{"id":10},"chat":{"id":20,"type":"private"},"text":"/start_recording 1"}}`
	for i := 0; i < 2; i++ {
		r := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader(payload))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", inbox.Secret)
		w := httptest.NewRecorder()
		inbox.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("webhook=%d", w.Code)
		}
	}
	select {
	case message := <-messenger.messages:
		if !strings.Contains(message, "queued") {
			t.Fatalf("unexpected reply: %s", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bot command not dispatched")
	}
	if recorder.starts != 0 {
		t.Fatal("webhook directly started recording")
	}
	if err := app.reconcileRecorderIntents(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.reconcileRecorderIntents(ctx); err != nil {
		t.Fatal(err)
	}
	if recorder.starts != 1 {
		t.Fatalf("recording started %d times", recorder.starts)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM go_telegram_inbox WHERE update_id=42").Scan(&count); err != nil || count != 1 {
		t.Fatalf("inbox rows=%d err=%v", count, err)
	}
}

func TestTelegramTestErrorHint(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot can't initiate conversation with a user"}`))
	}))
	defer fakeTG.Close()
	client, err := telegram.NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetLoopbackBaseURL(fakeTG.URL); err != nil {
		t.Fatal(err)
	}
	alerter, err := telegram.NewAlerter(client, map[int64]bool{10: true}, map[int64]bool{10: true})
	if err != nil {
		t.Fatal(err)
	}
	app := New(db, "", "", false)
	app.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	app.Telegram = &TelegramControl{Client: client, Alerts: alerter}

	req := httptest.NewRequest(http.MethodPost, "http://example.test/api/telegram/test", strings.NewReader(`{}`))
	req.Header.Set("Origin", "http://example.test")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "send /start to the bot from each alert chat first") {
		t.Fatalf("telegram test response=%d %s", w.Code, w.Body.String())
	}
}

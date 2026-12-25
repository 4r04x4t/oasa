package telegram

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"

	"onlineaudiostreamarchiver/internal/settings"
)

// adminOnlyInbox has the admin 10 and the user 11, both in chat 20.
func adminOnlyInbox(t *testing.T, commands ...string) *Inbox {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	i := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{20: true},
		Admins: map[int64]bool{10: true}, AdminOnly: map[string]bool{}}
	for _, command := range commands {
		i.AdminOnly[command] = true
	}
	if err := i.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return i
}

var examples = map[string]string{"now": "/now 1", "history": "/history 1", "archives": "/archives 1", "timeline": "/timeline 1", "jobs": "/jobs",
	"clips": "/clips", "days": "/days 1", "day": "/day 1 2026-12-01", "metalog": "/metalog 1 2026-12-01", "transcript": "/transcript tr-abcdefghijklmnopqrstuvwx",
	"search": "/search news", "programmes": "/programmes 1", "top": "/top 1", "plays": "/plays 1 song", "usage": "/usage", "uploads": "/uploads",
	"stream": "/stream 1", "servers": "/servers", "server": "/server 1", "mount": "/mount 1", "stations": "/stations"}

// Each command of the setting is open to every allowed user until it is
// chosen, and then to admins only. The others stay as they are.
func TestAdminOnlyCommands(t *testing.T) {
	d, _ := settings.Find("OASA_TELEGRAM_ADMIN_ONLY")
	open, id := adminOnlyInbox(t), 0
	send := func(i *Inbox, user int64, text string) int {
		id++
		code, _ := i.Accept(context.Background(), fmt.Appendf(nil,
			`{"update_id":%d,"message":{"from":{"id":%d},"chat":{"id":20,"type":"private"},"text":%q}}`, id, user, text))
		return code
	}
	if len(d.Choices) != len(examples) {
		t.Errorf("%d choices, %d examples", len(d.Choices), len(examples))
	}
	for _, command := range d.Choices {
		text := examples[command]
		if name, _, ok := parseCommand(text, ""); !ok || name != command {
			t.Errorf("the example of %s is read as %q %v", command, name, ok)
		}
		kept := adminOnlyInbox(t, command)
		if a, b, c := send(open, 11, text), send(kept, 11, text), send(kept, 10, text); a != http.StatusOK || b != http.StatusForbidden || c != http.StatusOK {
			t.Errorf("%s: a user without the setting %d, with it %d, an admin %d", command, a, b, c)
		}
		if code := send(kept, 11, "/help"); code != http.StatusOK {
			t.Errorf("%s: /help is refused too: %d", command, code)
		}
	}
	var queued int
	if err := open.DB.QueryRow(`SELECT count(*) FROM go_telegram_inbox`).Scan(&queued); err != nil || queued != len(d.Choices) {
		t.Errorf("%d commands queued %v", queued, err)
	}
	if send(adminOnlyInbox(t), 11, "/share go-x") != http.StatusForbidden {
		t.Error("an empty setting opened an admin command")
	}
}

// The buttons of a chosen command must not work either, and a command that
// waited while the setting changed is not answered.
func TestAdminOnlyCoversButtonsAndWaitingCommands(t *testing.T) {
	ctx := context.Background()
	i := adminOnlyInbox(t, "search", "history")
	for id, c := range []struct {
		user int64
		data string
		want int
	}{{11, "splay:1:1700000000", http.StatusForbidden}, {10, "splay:1:1700000000", http.StatusOK}, {11, "history:1:2", http.StatusForbidden},
		{11, "now:1", http.StatusOK}} {
		code, _ := i.Accept(ctx, fmt.Appendf(nil, `{"update_id":%d,"callback_query":{"id":"c","from":{"id":%d},"data":%q,
			"message":{"chat":{"id":20,"type":"private"}}}}`, id+1, c.user, c.data))
		if code != c.want {
			t.Errorf("user %d, %s: %d, want %d", c.user, c.data, code, c.want)
		}
	}
	waiting := adminOnlyInbox(t)
	if err := waiting.accept(ctx, 1, 11, 20, "stream", "1", ""); err != nil {
		t.Fatal(err)
	}
	waiting.AdminOnly["stream"] = true
	sender := &recordedSender{}
	d := &Dispatcher{Inbox: waiting, Sender: sender, Handler: replyByCommand{"stream": {Text: "https://secret.example/live?token=1"}}}
	if err := d.process(ctx); err != nil || len(sender.sent) != 0 {
		t.Errorf("sent %q %v", sender.sent, err)
	}
}

type buttonSender struct {
	recordedSender
	buttons [][]InlineButton
}

func (s *buttonSender) SendMessageWithButtons(_ context.Context, _ int64, text string, buttons [][]InlineButton) error {
	s.sent, s.buttons = append(s.sent, text), buttons
	return nil
}

func TestButtonsOfAdminOnlyCommandsAreLeftOut(t *testing.T) {
	ctx := context.Background()
	names := func(user int64, only ...string) [][]string {
		t.Helper()
		i := adminOnlyInbox(t, only...)
		if err := i.accept(ctx, 1, user, 20, "now", "1", ""); err != nil {
			t.Fatal(err)
		}
		sender := &buttonSender{}
		d := &Dispatcher{Inbox: i, Sender: sender, Handler: replyByCommand{"now": {Text: "a song"}}}
		if err := d.process(ctx); err != nil || len(sender.sent) != 1 {
			t.Fatalf("sent %q %v", sender.sent, err)
		}
		var rows [][]string
		for _, row := range sender.buttons {
			var texts []string
			for _, button := range row {
				texts = append(texts, button.Data)
			}
			rows = append(rows, texts)
		}
		return rows
	}
	all := [][]string{{"now:1", "history:1", "archives:1"}, {"days:1", "programmes:1"}}
	for _, c := range []struct {
		user int64
		only []string
		want [][]string
	}{
		{11, nil, all}, {10, []string{"history", "days", "programmes"}, all},
		{11, []string{"history", "days", "programmes"}, [][]string{{"now:1", "archives:1"}}},
		{11, []string{"history", "archives", "days", "programmes", "stream"}, [][]string{{"now:1"}}},
	} {
		if got := names(c.user, c.only...); !reflect.DeepEqual(got, c.want) {
			t.Errorf("user %d, %v: %v, want %v", c.user, c.only, got, c.want)
		}
	}
}

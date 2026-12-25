package telegram

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseUploadCommands(t *testing.T) {
	for text, want := range map[string][2]string{
		"/uploads":                          {"uploads", ""},
		"/ia":                               {"ia", ""},
		"/ia_pause":                         {"ia_pause", ""},
		"/ia_resume":                        {"ia_resume", ""},
		"/apply":                            {"apply", ""},
		"/stream 4":                         {"stream", "4"},
		"/ia_station 4":                     {"ia_station", "4"},
		"/ia_confirm_rights 4":              {"ia_confirm_rights", "4"},
		"/ia_set 4 destinations ia,s3":      {"ia_set", "4 destinations ia,s3"},
		"/ia_set 4 prefix my-radio.archive": {"ia_set", "4 prefix my-radio.archive"},
		"/ia_retry abc_DEF-1":               {"ia_retry", "abc_DEF-1"},
		"/ia_skip go-1":                     {"ia_skip", "go-1"},
		"/ia_keys ACCESS SECRET":            {"ia_keys", "ACCESS SECRET"},
		// Malformed key messages are still accepted, so they get deleted.
		"/ia_keys":             {"ia_keys", ""},
		"/ia_keys only-one":    {"ia_keys", ""},
		"/ia_keys a b c":       {"ia_keys", ""},
		"/ia_station 4@bot":    {"", ""},
		"/stream 04":           {"", ""},
		"/ia_set 4 Upload on":  {"", ""},
		"/ia_set 4 upload o n": {"", ""},
		"/ia_set 4 upload":     {"", ""},
		"/ia_retry a/b":        {"", ""},
		"/uploads 1":           {"", ""},
	} {
		command, argument, ok := parseCommand(text, "")
		if want[0] == "" {
			if ok {
				t.Errorf("%s accepted as %q %q", text, command, argument)
			}
			continue
		}
		if !ok || command != want[0] || argument != want[1] {
			t.Errorf("%s: %q %q %v", text, command, argument, ok)
		}
	}
	if name, argument, ok := parseCallback("ia_rights:12"); !ok || name != "ia_rights" || argument != "12" {
		t.Errorf("ia_rights callback: %q %q %v", name, argument, ok)
	}
	if _, _, ok := parseCallback("ia_rights:x"); ok {
		t.Error("invalid ia_rights callback accepted")
	}
	inbox := &Inbox{}
	for _, open := range []string{"uploads", "stream"} {
		if inbox.adminOnly(open) {
			t.Errorf("/%s should be open to allowed users", open)
		}
	}
	for _, admin := range []string{"ia", "ia_station", "ia_set", "ia_confirm_rights", "ia_rights", "ia_pause", "ia_resume", "ia_retry",
		"ia_skip", "ia_keys", "apply"} {
		if !inbox.adminOnly(admin) {
			t.Errorf("/%s must be admin-only", admin)
		}
	}
}

func TestStreamReplyMarksTheAddressAsCode(t *testing.T) {
	text := "Rádió Ö:\nhttps://stream.example/live"
	entities := replyEntities("stream", text)
	// "Rádió Ö:\n" is 9 UTF-16 code units (and 12 bytes).
	if len(entities) != 1 || entities[0].Type != "code" || entities[0].Offset != 9 || entities[0].Length != len("https://stream.example/live") {
		t.Fatalf("entities: %+v", entities)
	}
	if replyEntities("now", text) != nil || replyEntities("stream", "no address") != nil {
		t.Fatal("unexpected entities")
	}
}

// secretSender records deletions and replies.
type secretSender struct {
	events   []string
	entities []MessageEntity
}

func (s *secretSender) SendMessage(_ context.Context, _ int64, text string) error {
	s.events = append(s.events, "send:"+text)
	return nil
}
func (s *secretSender) AnswerCallback(context.Context, string) error { return nil }
func (s *secretSender) DeleteMessage(_ context.Context, chat, message int64) error {
	s.events = append(s.events, fmt.Sprintf("delete:%d:%d", chat, message))
	return nil
}
func (s *secretSender) SendMessageWithEntities(_ context.Context, _ int64, text string, entities []MessageEntity) error {
	s.events = append(s.events, "code:"+text)
	s.entities = entities
	return nil
}

type secretHandler struct {
	sender *secretSender
	seen   []string
}

func (h *secretHandler) Handle(_ context.Context, _ *sql.Tx, u AcceptedUpdate) (string, error) {
	h.seen = append(h.seen, u.Argument)
	h.sender.events = append(h.sender.events, "handle:"+u.Command)
	if u.Command == "stream" {
		return "Radio:\nhttps://stream.example/live", nil
	}
	return "saved", nil
}

func TestSecretMessageIsDeletedBeforeTheCommandRunsAndNotKept(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{10: true, 11: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	body := func(id, user int64, text string) []byte {
		return []byte(fmt.Sprintf(`{"update_id":%d,"message":{"message_id":77,"from":{"id":%d},"chat":{"id":%d,"type":"private"},"text":%q}}`,
			id, user, user, text))
	}
	if status, _ := inbox.Accept(ctx, body(1, 11, "/ia_keys ACCESSKEY1 SECRETKEY1")); status != http.StatusForbidden {
		t.Fatalf("non-admin keys: %d", status)
	}
	if status, _ := inbox.Accept(ctx, body(2, 10, "/ia_keys ACCESSKEY1 SECRETKEY1")); status != http.StatusOK {
		t.Fatalf("admin keys: %d", status)
	}
	if status, _ := inbox.Accept(ctx, body(3, 11, "/stream 1")); status != http.StatusOK {
		t.Fatalf("stream: %d", status)
	}
	sender := &secretSender{}
	handler := &secretHandler{sender: sender}
	dispatch := &Dispatcher{Inbox: inbox, Handler: handler, Sender: sender}
	for i := 0; i < 4; i++ {
		if err := dispatch.process(ctx); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"delete:10:77", "handle:ia_keys", "send:saved", "handle:stream", "code:Radio:\nhttps://stream.example/live"}
	if strings.Join(sender.events, "|") != strings.Join(want, "|") {
		t.Fatalf("events: %q", sender.events)
	}
	if len(handler.seen) != 2 || handler.seen[0] != "ACCESSKEY1 SECRETKEY1" {
		t.Fatalf("handler arguments: %q", handler.seen)
	}
	var stored string
	var deleteID int64
	if err := db.QueryRow(`SELECT argument,delete_message_id FROM go_telegram_inbox WHERE update_id=2`).Scan(&stored, &deleteID); err != nil ||
		stored != "" || deleteID != 0 {
		t.Fatalf("the keys stayed in the inbox: %q %d %v", stored, deleteID, err)
	}
	if len(sender.entities) != 1 || sender.entities[0].Type != "code" {
		t.Fatalf("entities: %+v", sender.entities)
	}
}

// The bot deletes an admin's /ia_keys message even when it is malformed,
// because it holds the Archive.org secret key. The words of a malformed
// message are not stored.
func TestMalformedKeysMessageIsDeletedWhateverItsLength(t *testing.T) {
	inbox := &Inbox{BotName: "oasabot", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	for i, test := range []struct{ text, argument string }{
		{"/ia_keys ACCESSKEY1 SECRETKEY1", "ACCESSKEY1 SECRETKEY1"},
		{"/IA_keys ACCESSKEY1 SECRETKEY1", "ACCESSKEY1 SECRETKEY1"},
		{"/ia_keys ACCESSKEY1", ""},
		{"/ia_keys access: ACCESSKEY1 secret: SECRETKEY1", ""},
		{"/ia_keys@oasabot Your S3 access key: ACCESSKEY1\nYour S3 secret key: SECRETKEY1", ""},
		{"/ia_keys ACCESSKEY1 " + strings.Repeat("S", 5000), ""},
	} {
		id := i + 1
		status, message := inbox.Accept(context.Background(), []byte(fmt.Sprintf(
			`{"update_id":%d,"message":{"message_id":77,"from":{"id":10},"chat":{"id":10,"type":"private"},"text":%q}}`, id, test.text)))
		if status != http.StatusOK {
			t.Errorf("%.80q: %d %q, the message with the keys stays in the chat", test.text, status, message)
			continue
		}
		var command, argument string
		var deleteID int64
		if err := db.QueryRow(`SELECT command,argument,delete_message_id FROM go_telegram_inbox WHERE update_id=?`, id).
			Scan(&command, &argument, &deleteID); err != nil {
			t.Fatal(err)
		}
		if command != "ia_keys" || argument != test.argument || deleteID != 77 {
			t.Errorf("%.80q: queued %q %q, deleting message %d", test.text, command, argument, deleteID)
		}
	}
	if _, _, ok := parseCommand("/ia_keys@otherbot ACCESSKEY1 SECRETKEY1", "oasabot"); ok {
		t.Error("a command for another bot was accepted")
	}
}

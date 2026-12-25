package telegram

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseDownloadCommands(t *testing.T) {
	for text, want := range map[string][2]string{
		"/clips":            {"clips", "1"},
		"/clips 2":          {"clips", "2"},
		"/get go-abc_DEF":   {"get", "go-abc_DEF"},
		"/days 3":           {"days", "3"},
		"/days 3 2":         {"days", "3:2"},
		"/day 3 2026-12-09": {"day", "3:2026-12-09"},
		"/get@bot go-x":     {"get", "go-x"},
	} {
		command, argument, ok := parseCommand(text, "bot")
		if !ok || command != want[0] || argument != want[1] {
			t.Errorf("%q: %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{"/clips 0", "/clips 01", "/clips 1001", "/clips 1 2", "/get a/b", "/get", "/get " + strings.Repeat("a", 101),
		"/get a b", "/day 03 2026-12-09", "/day 3 2026-13-01", "/day 3 2026-2-1", "/day 3 2026-12-09 x", "/day 3", "/days 03",
		"/days 3 0"} {
		if command, argument, ok := parseCommand(text, "bot"); ok {
			t.Errorf("%q accepted as %q %q", text, command, argument)
		}
	}
	for data, ok := range map[string]bool{
		"get:" + strings.Repeat("a", 56): true,
		"get:" + strings.Repeat("a", 57): false,
		"get:a/b":                        false,
		"day:3:2026-12-09":               true,
		"day:3":                          false,
		"day:3:2026-12-9":                false,
		"clips:2":                        true,
		"clips:0":                        false,
		"days:3:2":                       true,
		"days:3":                         true,
	} {
		if _, _, got := parseCallback(data); got != ok {
			t.Errorf("callback %q: %v", data, got)
		}
	}
	if len("day:9223372036854775807:2026-12-09") > 64 {
		t.Fatal("day callbacks can exceed 64 bytes")
	}
}

func openInbox(t *testing.T, inbox *Inbox) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	inbox.DB = db
	if inbox.Secret == "" {
		inbox.Secret = "test-secret-123456"
	}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestDownloadPolicyAccessControl(t *testing.T) {
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true, 11: true}, AllowedChats: map[int64]bool{10: true, 11: true, 20: true},
		Admins: map[int64]bool{10: true}, Downloads: "admins"}
	openInbox(t, inbox)
	id := int64(0)
	send := func(user int64, text string) int {
		id++
		body := fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":%d},"chat":{"id":%d,"type":"private"},"text":%q}}`, id, user, user, text)
		code, _ := inbox.Accept(context.Background(), []byte(body))
		return code
	}
	for _, c := range []struct {
		user int64
		text string
		want int
	}{
		{11, "/get go-1", 403}, {10, "/get go-1", 200},
		// /day is open to every allowed user; files follow the policy.
		{11, "/day 1 2026-12-09", 200}, {11, "/clips", 200}, {11, "/days 1", 200},
	} {
		if code := send(c.user, c.text); code != c.want {
			t.Errorf("user %d %q: %d, want %d", c.user, c.text, code, c.want)
		}
	}
	inbox.Downloads = "users"
	if code := send(11, "/get go-1"); code != 200 {
		t.Errorf("viewer /get under users: %d", code)
	}
	inbox.Downloads = "off"
	if code := send(11, "/get go-1"); code != 403 {
		t.Errorf("viewer /get under off: %d", code)
	}
	for policy, cases := range map[string][4]bool{
		// admin private, admin group, viewer private, viewer group
		"admins": {true, false, false, false},
		"":       {true, false, false, false},
		"users":  {true, true, true, true},
		"off":    {false, false, false, false},
	} {
		got := [4]bool{MayDownload(policy, true, 10, 10), MayDownload(policy, true, 10, -20),
			MayDownload(policy, false, 11, 11), MayDownload(policy, false, 11, -20)}
		if got != cases {
			t.Errorf("policy %q: %v, want %v", policy, got, cases)
		}
	}
}

// fileSender is a fake Bot API: it records the order of calls and reads
// each uploaded file.
type fileSender struct {
	calls    []string
	texts    []string
	uploads  map[string]int
	docErr   func(Upload) error
	botID    int64
	fileSeen []string
}

func (s *fileSender) SendMessage(_ context.Context, _ int64, text string) error {
	s.calls = append(s.calls, "text")
	s.texts = append(s.texts, text)
	return nil
}

func (s *fileSender) SendMessageWithButtons(_ context.Context, _ int64, text string, _ [][]InlineButton) error {
	s.calls = append(s.calls, "buttons")
	s.texts = append(s.texts, text)
	return nil
}

func (s *fileSender) AnswerCallback(context.Context, string) error {
	s.calls = append(s.calls, "callback")
	return nil
}

func (s *fileSender) BotID() int64 { return s.botID }

func (s *fileSender) SendDocument(_ context.Context, _ int64, u Upload) (SentFile, error) {
	s.calls = append(s.calls, "doc:"+u.Name)
	if s.docErr != nil {
		if err := s.docErr(u); err != nil {
			return SentFile{}, err
		}
	}
	if u.FileID != "" {
		s.fileSeen = append(s.fileSeen, u.FileID)
		return SentFile{FileID: u.FileID}, nil
	}
	file, err := u.Open()
	if err != nil {
		return SentFile{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return SentFile{}, err
	}
	sum := sha256.Sum256(data)
	if s.uploads == nil {
		s.uploads = map[string]int{}
	}
	s.uploads[u.Name]++
	return SentFile{FileID: "F-" + hex.EncodeToString(sum[:4]), FileUniqueID: "U"}, nil
}

type replyHandler struct{ reply Reply }

func (h *replyHandler) Handle(context.Context, *sql.Tx, AcceptedUpdate) (string, error) {
	return h.reply.Text, nil
}

func (h *replyHandler) HandleReply(context.Context, *sql.Tx, AcceptedUpdate) (Reply, error) {
	return h.reply, nil
}

func writeFile(t *testing.T, dir, name, content string) Document {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	return Document{Path: path, Name: name, Caption: "caption " + name, Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:])}
}

func drain(t *testing.T, d *Dispatcher, times int) {
	t.Helper()
	for i := 0; i < times; i++ {
		if err := d.process(context.Background()); err != nil {
			t.Fatalf("process %d: %v", i, err)
		}
	}
}

func docStatus(t *testing.T, db *sql.DB, update int64, seq int) (status string, uploaded, attempts int) {
	t.Helper()
	if err := db.QueryRow(`SELECT status,uploaded,attempts FROM go_telegram_documents WHERE update_id=? AND seq=?`, update, seq).
		Scan(&status, &uploaded, &attempts); err != nil {
		t.Fatal(err)
	}
	return
}

func inboxStatus(t *testing.T, db *sql.DB, update int64) string {
	t.Helper()
	var status string
	if err := db.QueryRow(`SELECT status FROM go_telegram_inbox WHERE update_id=?`, update).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

func TestDispatcherSendsAttachmentsDurably(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	dir := t.TempDir()
	one, two := writeFile(t, dir, "one.txt", "first file"), writeFile(t, dir, "two.mp3", "second file content")
	handler := &replyHandler{reply: Reply{Text: "summary", Buttons: [][]InlineButton{{{Text: "1", Data: "get:go-1"}}}, Documents: []Document{one, two}}}
	sender := &fileSender{botID: 77}
	d := &Dispatcher{Inbox: inbox, Handler: handler, Sender: sender}
	if err := inbox.accept(ctx, 1, 10, 10, "day", "1:2026-12-09", "cb"); err != nil {
		t.Fatal(err)
	}
	drain(t, d, 4)
	if got := strings.Join(sender.calls, ","); got != "buttons,callback,doc:one.txt,doc:two.mp3" {
		t.Fatalf("order: %s", got)
	}
	if status := inboxStatus(t, db, 1); status != "completed" {
		t.Fatalf("inbox status %s", status)
	}
	for seq := 1; seq <= 2; seq++ {
		if status, uploaded, _ := docStatus(t, db, 1, seq); status != "sent" || uploaded != 1 {
			t.Fatalf("document %d: %s uploaded=%d", seq, status, uploaded)
		}
	}
	var cached int
	if err := db.QueryRow(`SELECT count(*) FROM go_telegram_files WHERE bot_id=77 AND sha256 IN (?,?)`, one.SHA256, two.SHA256).Scan(&cached); err != nil || cached != 2 {
		t.Fatalf("file cache: %d %v", cached, err)
	}
	// The same files again are re-sent by file ID: no upload.
	if err := inbox.accept(ctx, 2, 10, 10, "day", "1:2026-12-09", ""); err != nil {
		t.Fatal(err)
	}
	drain(t, d, 4)
	if len(sender.fileSeen) != 2 || sender.uploads["one.txt"] != 1 {
		t.Fatalf("cached sends: %v uploads %v", sender.fileSeen, sender.uploads)
	}
	if status, uploaded, _ := docStatus(t, db, 2, 1); status != "sent" || uploaded != 0 {
		t.Fatalf("cached document: %s uploaded=%d", status, uploaded)
	}
	// Cached sends do not count toward the upload budget.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	used, err := UploadedBytesSince(ctx, tx, time.Now().Add(-time.Hour))
	if err != nil || used != one.Size+two.Size {
		t.Fatalf("budget: %d %v", used, err)
	}
	if known, err := KnownFile(ctx, tx, one.SHA256, one.Size); err != nil || !known {
		t.Fatalf("known file: %v %v", known, err)
	}
	if waiting, err := WaitingDocuments(ctx, tx); err != nil || waiting != 0 {
		t.Fatalf("waiting: %d %v", waiting, err)
	}
}

func TestDispatcherDocumentCrashAndUncertainty(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	dir := t.TempDir()
	doc := writeFile(t, dir, "a.txt", "content")
	handler := &replyHandler{reply: Reply{Text: "summary", Documents: []Document{doc}}}
	sender := &fileSender{botID: 77}
	d := &Dispatcher{Inbox: inbox, Handler: handler, Sender: sender}
	queue := func(id int64) {
		if err := inbox.accept(ctx, id, 10, 10, "day", "1:2026-12-09", ""); err != nil {
			t.Fatal(err)
		}
		// Handle and send the text only.
		drain(t, d, 1)
	}
	queue(1)
	queue(2)
	queue(3)
	// 1: a crash while sending; 2: still ready after a restart.
	if _, err := db.Exec(`UPDATE go_telegram_documents SET status='sending' WHERE update_id=1`); err != nil {
		t.Fatal(err)
	}
	// 3: its text was not confirmed.
	if _, err := db.Exec(`UPDATE go_telegram_inbox SET status='delivery_uncertain' WHERE update_id=3`); err != nil {
		t.Fatal(err)
	}
	// One pass of Run (its ticker is 1 s); 50 ms was too short on a loaded
	// machine for the recovery and the first pass.
	runCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	sender.calls = nil
	if err := d.Run(runCtx); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := docStatus(t, db, 1, 1); status != "delivery_uncertain" {
		t.Fatalf("crashed document: %s", status)
	}
	if status, _, _ := docStatus(t, db, 2, 1); status != "sent" {
		t.Fatalf("resumed document: %s", status)
	}
	if status, _, _ := docStatus(t, db, 3, 1); status != "failed" {
		t.Fatalf("document after an unconfirmed text: %s", status)
	}
	if got := strings.Join(sender.calls, ","); got != "doc:a.txt" {
		t.Fatalf("sends after restart: %s", got)
	}
	// A generic error: delivery_uncertain, no notice, no retry.
	sender.calls, sender.texts = nil, nil
	sender.docErr = func(Upload) error { return errors.New("connection reset") }
	if _, err := db.Exec(`DELETE FROM go_telegram_files`); err != nil {
		t.Fatal(err)
	}
	queue(4)
	sender.calls, sender.texts = nil, nil
	if err := d.process(ctx); err == nil {
		t.Fatal("unknown delivery not reported")
	}
	drain(t, d, 2)
	if status, _, _ := docStatus(t, db, 4, 1); status != "delivery_uncertain" || len(sender.texts) != 0 ||
		strings.Count(strings.Join(sender.calls, ","), "doc:") != 1 {
		t.Fatalf("uncertain: %s texts=%v calls=%v", status, sender.texts, sender.calls)
	}
	// A rejection: failed and exactly one notice.
	sender.calls, sender.texts = nil, nil
	sender.docErr = func(Upload) error {
		return &RejectedError{Method: "sendDocument", Status: 413, Description: "Request Entity Too Large"}
	}
	queue(5)
	sender.calls, sender.texts = nil, nil
	drain(t, d, 3)
	if status, _, _ := docStatus(t, db, 5, 1); status != "failed" || len(sender.texts) != 1 || !strings.Contains(sender.texts[0], "could not be sent") {
		t.Fatalf("rejected: %s texts=%v", status, sender.texts)
	}
	if status := inboxStatus(t, db, 5); status != "completed" {
		t.Fatalf("inbox after a rejected document: %s", status)
	}
	// A rejected cached file ID: the cache row goes and the file is uploaded once more.
	sender.docErr = nil
	queue(6)
	drain(t, d, 2)
	var fileID string
	if err := db.QueryRow(`SELECT file_id FROM go_telegram_files WHERE bot_id=77`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	rejectCached := 0
	sender.docErr = func(u Upload) error {
		if u.FileID != "" {
			rejectCached++
			return &RejectedError{Method: "sendDocument", Status: 400, Description: "wrong file identifier"}
		}
		return nil
	}
	sender.uploads = nil
	queue(7)
	drain(t, d, 3)
	if status, uploaded, attempts := docStatus(t, db, 7, 1); status != "sent" || uploaded != 1 || attempts != 2 || rejectCached != 1 ||
		sender.uploads["a.txt"] != 1 {
		t.Fatalf("re-upload: %s uploaded=%d attempts=%d rejected=%d uploads=%v", status, uploaded, attempts, rejectCached, sender.uploads)
	}
}

func TestDispatcherRefusesChangedFiles(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, doc Document){
		"deleted": func(t *testing.T, doc Document) {
			if err := os.Remove(doc.Path); err != nil {
				t.Fatal(err)
			}
		},
		"truncated": func(t *testing.T, doc Document) {
			if err := os.Truncate(doc.Path, 2); err != nil {
				t.Fatal(err)
			}
		},
		"symlink": func(t *testing.T, doc Document) {
			other := filepath.Join(filepath.Dir(doc.Path), "other")
			if err := os.WriteFile(other, []byte("CONTENT"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(doc.Path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, doc.Path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
			db := openInbox(t, inbox)
			doc := writeFile(t, t.TempDir(), "a.txt", "content")
			sender := &fileSender{botID: 77}
			d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "summary", Documents: []Document{doc}}}, Sender: sender}
			if err := inbox.accept(ctx, 1, 10, 10, "day", "1:2026-12-09", ""); err != nil {
				t.Fatal(err)
			}
			drain(t, d, 1)
			change(t, doc)
			drain(t, d, 2)
			if status, _, _ := docStatus(t, db, 1, 1); status != "failed" {
				t.Fatalf("status %s", status)
			}
			for _, call := range sender.calls {
				if strings.HasPrefix(call, "doc:") {
					t.Fatal("a changed file was sent")
				}
			}
			if len(sender.texts) != 2 || !strings.Contains(sender.texts[1], "no longer available") {
				t.Fatalf("texts: %v", sender.texts)
			}
		})
	}
}

func TestDocumentsFollowRevokedAccess(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	doc := writeFile(t, t.TempDir(), "a.txt", "content")
	sender := &fileSender{botID: 77}
	d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "clip", Documents: []Document{doc}}}, Sender: sender}
	if err := inbox.accept(ctx, 1, 10, 10, "get", "go-1", ""); err != nil {
		t.Fatal(err)
	}
	// Admin rights are dropped before the update is handled.
	delete(inbox.Admins, 10)
	drain(t, d, 1)
	if status := inboxStatus(t, db, 1); status != "failed" || len(sender.calls) != 0 {
		t.Fatalf("revoked before handling: %s %v", status, sender.calls)
	}
	// Rights are dropped after the text was sent: the document is not sent.
	inbox.Admins[10] = true
	if err := inbox.accept(ctx, 2, 10, 10, "get", "go-1", ""); err != nil {
		t.Fatal(err)
	}
	drain(t, d, 1)
	inbox.Downloads = "off"
	drain(t, d, 1)
	if status, _, _ := docStatus(t, db, 2, 1); status != "failed" || strings.Join(sender.calls, ",") != "text" {
		t.Fatalf("revoked after the text: %s %v", status, sender.calls)
	}
	var message string
	if err := db.QueryRow(`SELECT error FROM go_telegram_documents WHERE update_id=2`).Scan(&message); err != nil || message != "Authorization was revoked" {
		t.Fatalf("error %q %v", message, err)
	}
	// A ready reply whose access is revoked fails with its documents.
	inbox.Downloads = ""
	if err := inbox.accept(ctx, 3, 10, 10, "get", "go-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE go_telegram_inbox SET status='ready',reply='clip' WHERE update_id=3;
		INSERT INTO go_telegram_documents(update_id,seq,path,name,size_bytes,status,created_at,updated_at)
		VALUES(3,1,?,'a.txt',7,'ready','x','x')`, doc.Path); err != nil {
		t.Fatal(err)
	}
	delete(inbox.Admins, 10)
	drain(t, d, 1)
	if status, _, _ := docStatus(t, db, 3, 1); status != "failed" || inboxStatus(t, db, 3) != "failed" {
		t.Fatalf("ready reply after revocation: %s", inboxStatus(t, db, 3))
	}
}

func TestInboxMigrationKeepsOldRows(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE go_telegram_inbox (
		update_id INTEGER PRIMARY KEY, actor_id INTEGER NOT NULL, chat_id INTEGER NOT NULL,
		command TEXT NOT NULL, argument TEXT NOT NULL, callback_id TEXT NOT NULL,
		status TEXT NOT NULL, reply TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);
		INSERT INTO go_telegram_inbox VALUES(1,10,20,'history','42','','ready','old reply','','x');
		INSERT INTO go_telegram_inbox VALUES(2,10,20,'help','','','completed','','','x');
		INSERT INTO go_telegram_inbox VALUES(3,10,20,'help','','','pending','','','x');`); err != nil {
		t.Fatal(err)
	}
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{20: true}}
	for i := 0; i < 2; i++ {
		if err := inbox.Init(ctx); err != nil {
			t.Fatalf("Init %d: %v", i, err)
		}
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM go_telegram_inbox WHERE buttons=''`).Scan(&rows); err != nil || rows != 3 {
		t.Fatalf("rows %d %v", rows, err)
	}
	for _, table := range []string{"go_telegram_documents", "go_telegram_files"} {
		if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&rows); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
	}
	var reply, status string
	if err := db.QueryRow(`SELECT reply,status FROM go_telegram_inbox WHERE update_id=1`).Scan(&reply, &status); err != nil ||
		reply != "old reply" || status != "ready" {
		t.Fatalf("old row changed: %q %q %v", reply, status, err)
	}
	var sentButtons [][]InlineButton
	sender := &buttonRecorder{buttons: &sentButtons}
	d := &Dispatcher{Inbox: inbox, Handler: &fakeHandler{}, Sender: sender}
	if _, err := d.sendNextReply(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sentButtons) == 0 || sentButtons[0][0].Data != "now:42" || inboxStatus(t, db, 1) != "completed" {
		t.Fatalf("old ready row: %+v %s", sentButtons, inboxStatus(t, db, 1))
	}
}

type buttonRecorder struct{ buttons *[][]InlineButton }

func (b *buttonRecorder) SendMessage(context.Context, int64, string) error { return nil }
func (b *buttonRecorder) AnswerCallback(context.Context, string) error     { return nil }
func (b *buttonRecorder) SendMessageWithButtons(_ context.Context, _ int64, _ string, buttons [][]InlineButton) error {
	*b.buttons = buttons
	return nil
}

// expiredTapSender delivers messages, but Telegram no longer accepts the
// answer to the button tap; answering calls back first.
type expiredTapSender struct {
	fileSender
	answering func()
}

func (s *expiredTapSender) AnswerCallback(context.Context, string) error {
	s.answering()
	return errors.New("Telegram request rejected (HTTP 400): Bad Request: query is too old and response timeout expired or query ID is invalid")
}

// A tap that waited behind a long upload can no longer be answered. The
// reply was delivered all the same, so its file must follow, also when the
// worker is stopped at that moment.
func TestExpiredButtonTapStillSendsThePromisedFile(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		inbox := &Inbox{AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
		db := openInbox(t, inbox)
		clip := writeFile(t, t.TempDir(), "clip.mp3", "clip content")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sender := &expiredTapSender{answering: func() {
			if stopped {
				cancel()
			}
		}}
		d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "Sending as a file (0.0 MB).", Documents: []Document{clip}}}, Sender: sender}
		if err := inbox.accept(ctx, 1, 10, 10, "get", "go-1", "tap"); err != nil {
			t.Fatal(err)
		}
		if err := d.process(ctx); err != nil {
			t.Error(err)
		}
		// The next start settles what the last run left behind.
		if err := d.recover(context.Background()); err != nil {
			t.Fatal(err)
		}
		drain(t, d, 2)
		document, _, _ := docStatus(t, db, 1, 1)
		if got := strings.Join(sender.calls, ","); got != "text,doc:clip.mp3" || document != "sent" || inboxStatus(t, db, 1) != "completed" {
			t.Errorf("stopped=%v: calls %q, texts %q; update %s, document %s", stopped, got, sender.texts, inboxStatus(t, db, 1), document)
		}
	}
}

// lockingSender holds the database for a second after each message or file it
// has sent, as a long write of another part of OASA does.
type lockingSender struct {
	fileSender
	t     *testing.T
	other *sql.DB
	locks sync.WaitGroup
}

func (s *lockingSender) lock() {
	conn, err := s.other.Conn(context.Background())
	if err != nil {
		s.t.Error(err)
		return
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		s.t.Error(err)
	}
	s.locks.Add(1)
	go func() {
		defer s.locks.Done()
		defer conn.Close()
		time.Sleep(time.Second)
		if _, err := conn.ExecContext(context.Background(), `ROLLBACK`); err != nil {
			s.t.Error(err)
		}
	}()
}

func (s *lockingSender) SendMessage(ctx context.Context, chat int64, text string) error {
	defer s.lock()
	return s.fileSender.SendMessage(ctx, chat, text)
}

func (s *lockingSender) SendDocument(ctx context.Context, chat int64, u Upload) (SentFile, error) {
	defer s.lock()
	return s.fileSender.SendDocument(ctx, chat, u)
}

// The database is locked for longer than the busy timeout just when a reply or
// its file has been sent. The file still follows, and nothing is sent twice.
func TestFileFollowsAReplySentWhileTheDatabaseIsLocked(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.db")
	open := func(timeout string) *sql.DB {
		db, err := sql.Open("sqlite3", path+"?_busy_timeout="+timeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open("100")
	inbox := &Inbox{DB: db, Secret: "test-secret-123456", AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}, Admins: map[int64]bool{10: true}}
	if err := inbox.Init(ctx); err != nil {
		t.Fatal(err)
	}
	clip := writeFile(t, t.TempDir(), "clip.mp3", "clip content")
	sender := &lockingSender{t: t, other: open("5000")}
	d := &Dispatcher{Inbox: inbox, Handler: &replyHandler{reply: Reply{Text: "Sending as a file (0.0 MB).", Documents: []Document{clip}}}, Sender: sender}
	if err := inbox.accept(ctx, 1, 10, 10, "get", "go-1", ""); err != nil {
		t.Fatal(err)
	}
	drain(t, d, 3)
	sender.locks.Wait()
	document, _, _ := docStatus(t, db, 1, 1)
	if got := strings.Join(sender.calls, ","); got != "text,doc:clip.mp3" || document != "sent" || inboxStatus(t, db, 1) != "completed" {
		t.Errorf("calls %q; update %s, document %s", got, inboxStatus(t, db, 1), document)
	}
	// A stop ends the waiting for the database soon.
	defer func(grace time.Duration) { finalWriteGrace = grace }(finalWriteGrace)
	finalWriteGrace = 100 * time.Millisecond
	stopped, stop := context.WithCancel(ctx)
	stop()
	sender.lock()
	if err := d.execFinal(stopped, `UPDATE go_telegram_inbox SET status='completed'`); err == nil {
		t.Error("the write succeeded while the database was locked")
	}
	sender.locks.Wait()
}

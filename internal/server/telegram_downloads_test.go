package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

func initTelegramInbox(t *testing.T, db *sql.DB, downloads string) *telegram.Inbox {
	t.Helper()
	inbox := &telegram.Inbox{DB: db, Secret: "test-webhook-secret", AllowedUsers: map[int64]bool{10: true, 11: true},
		AllowedChats: map[int64]bool{10: true, 11: true, -20: true}, Admins: map[int64]bool{10: true}, Downloads: downloads}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return inbox
}

// handleReply runs HandleReply in a transaction that is committed, or
// rolled back when rollback is set (after check has looked inside).
func handleReply(t *testing.T, db *sql.DB, h *TelegramCommands, u telegram.AcceptedUpdate, check func(*sql.Tx)) telegram.Reply {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, err := h.HandleReply(context.Background(), tx, u)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if check != nil {
		check(tx)
		tx.Rollback()
		return reply
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return reply
}

func hasButton(reply telegram.Reply, data string) bool {
	for _, row := range reply.Buttons {
		for _, button := range row {
			if button.Data == data {
				return true
			}
		}
	}
	return false
}

var (
	admin  = telegram.AcceptedUpdate{UserID: 10, ChatID: 10, Admin: true}
	viewer = telegram.AcceptedUpdate{UserID: 11, ChatID: 11}
)

func as(u telegram.AcceptedUpdate, command, argument string) telegram.AcceptedUpdate {
	u.Command, u.Argument = command, argument
	return u
}

func TestTelegramClipListAndGet(t *testing.T) {
	dir := t.TempDir()
	exports := filepath.Join(dir, "exports")
	if err := os.Mkdir(exports, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	content := bytes.Repeat([]byte{0xff}, 1024)
	clip := filepath.Join(exports, "go-clip1.mp3")
	if err := os.WriteFile(clip, content, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'Test','test','https://invalid.example',0,'2026-01-01');
		INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,output_filename,file_size,status,created_at)
		VALUES('go-clip1',1,'t','2026-01-01T00:00:01Z','2026-01-01T00:00:03Z','mp3',?,'go-clip1.mp3',1024,'completed','2026-01-02');
		INSERT INTO go_export_artifacts(job_id,sha256,size_bytes) VALUES('go-clip1',?,1024)`, clip, digest); err != nil {
		t.Fatal(err)
	}
	initTelegramInbox(t, db, "admins")
	h := &TelegramCommands{Exports: exports, PublicURL: "https://example.test", Downloads: "admins"}

	list := handleReply(t, db, h, as(admin, "clips", "1"), nil)
	if !hasButton(list, "get:go-clip1") || !strings.Contains(list.Text, "go-clip1 – Test, 2026-01-01 00:00:01 – 00:00:03 UTC, 0.0 MB") {
		t.Fatalf("admin list: %q %+v", list.Text, list.Buttons)
	}
	if list := handleReply(t, db, h, as(viewer, "clips", "1"), nil); hasButton(list, "get:go-clip1") || !strings.Contains(list.Text, "go-clip1") {
		t.Fatalf("viewer list: %q %+v", list.Text, list.Buttons)
	}
	if list := handleReply(t, db, h, as(admin, "clips", "2"), nil); !hasButton(list, "clips:1") || hasButton(list, "clips:3") {
		t.Fatalf("page 2: %+v", list.Buttons)
	}

	get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil)
	if len(get.Documents) != 1 || get.Documents[0].Name != "test-20260101T000001Z-20260101T000003Z.mp3" || get.Documents[0].SHA256 != digest ||
		!strings.HasPrefix(get.Documents[0].Path, exports) || !strings.Contains(get.Text, "Sending as a file (0.0 MB).") {
		t.Fatalf("get: %q %+v", get.Text, get.Documents)
	}

	// Over the size limit with a verified Archive.org copy: the public link.
	h.FileLimit = 100
	if _, err := db.Exec(`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('ia-1','go-clip1','test-item','clip one.mp3','t','d','verified','x','x')`); err != nil {
		t.Fatal(err)
	}
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); len(get.Documents) != 0 ||
		!strings.Contains(get.Text, "https://archive.org/download/test-item/clip%20one.mp3") || !strings.Contains(get.Text, "larger than 0 MB") {
		t.Fatalf("archive link: %q", get.Text)
	}
	if _, err := db.Exec(`DELETE FROM go_archive_jobs`); err != nil {
		t.Fatal(err)
	}
	// Without it, an admin in a private chat gets a share link, created in
	// the handler's transaction.
	shares := func(q interface {
		QueryRow(string, ...any) *sql.Row
	}) int {
		var n int
		if err := q.QueryRow(`SELECT count(*) FROM share_tokens WHERE export_id='go-clip1'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	get = handleReply(t, db, h, as(admin, "get", "go-clip1"), func(tx *sql.Tx) {
		if shares(tx) != 1 {
			t.Fatal("share not created in the transaction")
		}
	})
	if !regexp.MustCompile(`https://example\.test/share/[A-Za-z0-9_-]{43}`).MatchString(get.Text) || shares(db) != 0 {
		t.Fatalf("share link: %q (rows after rollback %d)", get.Text, shares(db))
	}
	group := admin
	group.ChatID = -20
	if get := handleReply(t, db, h, as(group, "get", "go-clip1"), nil); strings.Contains(get.Text, "/share/") ||
		!strings.Contains(get.Text, "Download links are only sent in a private chat with the bot.") || len(get.Documents) != 0 {
		t.Fatalf("group: %q", get.Text)
	}
	h.Downloads = "users"
	if get := handleReply(t, db, h, as(viewer, "get", "go-clip1"), nil); !strings.Contains(get.Text, "Ask an admin in a private chat") {
		t.Fatalf("viewer: %q", get.Text)
	}
	h.FileLimit = 0
	if get := handleReply(t, db, h, as(viewer, "get", "go-clip1"), nil); len(get.Documents) != 1 {
		t.Fatalf("viewer under users: %q", get.Text)
	}
	viewerGroup := viewer
	viewerGroup.ChatID = -20
	if get := handleReply(t, db, h, as(viewerGroup, "get", "go-clip1"), nil); len(get.Documents) != 1 {
		t.Fatalf("group under users: %q", get.Text)
	}
	h.Downloads = "admins"
	if get := handleReply(t, db, h, as(group, "get", "go-clip1"), nil); len(get.Documents) != 0 ||
		!strings.Contains(get.Text, "Files are only sent in a private chat") {
		t.Fatalf("admin group under admins: %q", get.Text)
	}
	h.FileLimit, h.PublicURL = 100, ""
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); !strings.Contains(get.Text, "The public HTTPS address is not configured.") {
		t.Fatalf("no public URL: %q", get.Text)
	}
	// A used-up budget forces the link path.
	h.FileLimit, h.PublicURL, h.DailyBudget = 0, "https://example.test", 1000
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); len(get.Documents) != 0 ||
		!strings.Contains(get.Text, "budget") || !strings.Contains(get.Text, "/share/") {
		t.Fatalf("budget: %q", get.Text)
	}
	h.DailyBudget = 0
	// 20 waiting documents.
	for i := 1; i <= 7; i++ {
		if _, err := db.Exec(`INSERT INTO go_telegram_inbox(update_id,actor_id,chat_id,command,argument,callback_id,status,created_at)
			VALUES(?,10,10,'day','1:2026-01-01','','attaching','x')`, 100+i); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 20; i++ {
		if _, err := db.Exec(`INSERT INTO go_telegram_documents(update_id,seq,path,name,size_bytes,status,created_at,updated_at)
			VALUES(?,?,?,'a.mp3',1,'ready',?,?)`, 101+i/3, 1+i%3, clip, time.Now().UTC().Format(time.RFC3339Nano),
			time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); len(get.Documents) != 0 || !strings.Contains(get.Text, "Too many files") {
		t.Fatalf("waiting: %q", get.Text)
	}
	if _, err := db.Exec(`DELETE FROM go_telegram_documents`); err != nil {
		t.Fatal(err)
	}
	h.Downloads = "off"
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); get.Text != "Downloading through the bot is turned off." {
		t.Fatalf("off: %q", get.Text)
	}
	if list := handleReply(t, db, h, as(admin, "clips", "1"), nil); hasButton(list, "get:go-clip1") {
		t.Fatal("download buttons offered while downloads are off")
	}
	h.Downloads = "admins"
	if err := os.Remove(clip); err != nil {
		t.Fatal(err)
	}
	if get := handleReply(t, db, h, as(admin, "get", "go-clip1"), nil); !strings.Contains(get.Text, "The file is not available on this server.") {
		t.Fatalf("missing: %q", get.Text)
	}
	if get := handleReply(t, db, h, as(admin, "get", "go-none"), nil); get.Text != "Completed clip not found." {
		t.Fatalf("unknown clip: %q", get.Text)
	}
	// Other export formats keep their extension in the friendly name.
	if name := exportExtension("/x/go-2.opus"); !telegramExtension.MatchString(name) {
		t.Fatalf("extension %q", name)
	}
}

// documentSink is a fake Bot API that reads every opened file and checks
// its digest.
type documentSink struct {
	mu    sync.Mutex
	texts []string
	sent  map[string]string
}

func (d *documentSink) SendMessage(_ context.Context, _ int64, text string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.texts = append(d.texts, text)
	return nil
}
func (d *documentSink) AnswerCallback(context.Context, string) error { return nil }
func (d *documentSink) SendDocument(_ context.Context, _ int64, u telegram.Upload) (telegram.SentFile, error) {
	file, err := u.Open()
	if err != nil {
		return telegram.SentFile{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return telegram.SentFile{}, err
	}
	sum := sha256.Sum256(data)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent[u.Name] = hex.EncodeToString(sum[:])
	return telegram.SentFile{FileID: "F-" + u.Name}, nil
}

func TestTelegramDayDownloadWithFFmpeg(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	inbox := initTelegramInbox(t, s.DB, "admins")
	h := &TelegramCommands{Exports: s.Exports, PublicURL: "https://example.test", Downloads: "admins"}
	days := handleReply(t, s.DB, h, as(viewer, "days", "1"), nil)
	if !hasButton(days, "day:1:2026-03-01") || !strings.Contains(days.Text, "2026-03-01 – local – 00:00:10, 2 gaps") {
		t.Fatalf("days: %q %+v", days.Text, days.Buttons)
	}
	// Viewers see the summary, not the files.
	if day := handleReply(t, s.DB, h, as(viewer, "day", "1:2026-03-01"), nil); len(day.Documents) != 0 ||
		!strings.Contains(day.Text, "File downloads: admins only.") || !strings.Contains(day.Text, "00:00:10 recorded, 2 gaps") {
		t.Fatalf("viewer day: %q", day.Text)
	}
	day := handleReply(t, s.DB, h, as(admin, "day", "1:2026-03-01"), nil)
	if len(day.Documents) != 2 || !strings.HasSuffix(day.Documents[0].Name, "-notes.txt") || !strings.HasSuffix(day.Documents[1].Name, ".flac") {
		t.Fatalf("day: %q %+v", day.Text, day.Documents)
	}
	for _, doc := range day.Documents {
		var want string
		if err := s.DB.QueryRow(`SELECT sha256 FROM go_daily_archive_files WHERE filename=?`, doc.Name).Scan(&want); err != nil || want != doc.SHA256 {
			t.Fatalf("digest of %s: %q %q %v", doc.Name, doc.SHA256, want, err)
		}
	}
	if day := handleReply(t, s.DB, h, as(admin, "day", "1:2026-03-02"), nil); day.Text != "Day not found or not archived yet." {
		t.Fatalf("unknown day: %q", day.Text)
	}

	// The whole path: inbox, dispatcher, documents.
	sink := &documentSink{sent: map[string]string{}}
	dispatcher := &telegram.Dispatcher{Inbox: inbox, Handler: h, Sender: sink}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- dispatcher.Run(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("dispatcher: %v", err)
		}
	}()
	body := `{"update_id":500,"message":{"from":{"id":10},"chat":{"id":10,"type":"private"},"text":"/day 1 2026-03-01"}}`
	if code, message := inbox.Accept(ctx, []byte(body)); code != http.StatusOK {
		t.Fatalf("accept: %d %s", code, message)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var status string
		if err := s.DB.QueryRow(`SELECT status FROM go_telegram_inbox WHERE update_id=500`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not completed: %s", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var sent int
	if err := s.DB.QueryRow(`SELECT count(*) FROM go_telegram_documents WHERE update_id=500 AND status='sent'`).Scan(&sent); err != nil || sent != 2 {
		t.Fatalf("sent documents %d %v", sent, err)
	}
	sink.mu.Lock()
	for _, doc := range day.Documents {
		if sink.sent[doc.Name] != doc.SHA256 {
			t.Errorf("%s sent with digest %q", doc.Name, sink.sent[doc.Name])
		}
	}
	sink.mu.Unlock()

	// Audio above the limit becomes a share link; the notes stay a document.
	var notesSize, audioSize int64
	var audioID string
	if err := s.DB.QueryRow(`SELECT size_bytes FROM go_daily_archive_files WHERE kind='notes'`).Scan(&notesSize); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow(`SELECT id,size_bytes FROM go_daily_archive_files WHERE kind='audio'`).Scan(&audioID, &audioSize); err != nil {
		t.Fatal(err)
	}
	h.FileLimit = audioSize - 1
	if h.FileLimit < notesSize {
		t.Fatalf("fixture sizes: notes %d audio %d", notesSize, audioSize)
	}
	day = handleReply(t, s.DB, h, as(admin, "day", "1:2026-03-01"), nil)
	token := regexp.MustCompile(`/share/([A-Za-z0-9_-]{43})`).FindStringSubmatch(day.Text)
	if len(day.Documents) != 1 || !strings.HasSuffix(day.Documents[0].Name, "-notes.txt") || token == nil {
		t.Fatalf("large audio: %q %+v", day.Text, day.Documents)
	}
	var shareID string
	if err := s.DB.QueryRow(`SELECT id FROM go_daily_share_tokens WHERE daily_file_id=?`, audioID).Scan(&shareID); err != nil {
		t.Fatal(err)
	}
	audio, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "test-20260301.flac"))
	if err != nil {
		t.Fatal(err)
	}
	get := func(header string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.test/share/"+token[1], nil)
		if header != "" {
			r.Header.Set("Range", header)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := get(""); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), audio) ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "test-20260301.flac") || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("shared day file: %d %v", w.Code, w.Header())
	}
	if w := get("bytes=0-9"); w.Code != http.StatusPartialContent || w.Body.Len() != 10 {
		t.Fatalf("range: %d %d", w.Code, w.Body.Len())
	}
	// Removed after a verified upload: the link goes to Archive.org.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status='removed',item_id='test-20260301' WHERE id=?;
		UPDATE go_daily_archive_days SET status='verified',item_id='test-20260301'`, audioID); err != nil {
		t.Fatal(err)
	}
	if w := get(""); w.Code != http.StatusFound || w.Header().Get("Location") != "https://archive.org/download/test-20260301/test-20260301.flac" {
		t.Fatalf("removed file: %d %v", w.Code, w.Header())
	}
	if day := handleReply(t, s.DB, h, as(admin, "day", "1:2026-03-01"), nil); !strings.Contains(day.Text,
		"https://archive.org/download/test-20260301/test-20260301.flac") || !strings.Contains(day.Text, "https://archive.org/details/test-20260301") {
		t.Fatalf("verified day: %q", day.Text)
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_share_tokens SET expires_at='2000-01-01T00:00:00Z'`); err != nil {
		t.Fatal(err)
	}
	if w := get(""); w.Code != http.StatusNotFound {
		t.Fatalf("expired: %d", w.Code)
	}
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	revoke := func() int {
		r := httptest.NewRequest(http.MethodDelete, "http://example.test/api/shares/"+shareID, nil)
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if code := revoke(); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	if code := revoke(); code != http.StatusNotFound {
		t.Fatalf("second revoke: %d", code)
	}
}

func TestTelegramDownloadTextsAreTranslated(t *testing.T) {
	hungarian := i18n.Dictionary(i18n.Hungarian)
	for _, key := range []string{
		"Clips (page %d)", "%s - daily archive (page %d)", "%s, %d gaps", "%s – %s (UTC): %s recorded, %d gaps", "Archive.org copy: %s",
		"The file is not available on this server.", "Invalid station or day.", "Day not found or not archived yet.",
		"Files are only sent in a private chat with the bot.", "Download links are only sent in a private chat with the bot.",
		"Ask an admin in a private chat for a download link.", "The file is larger than %d MB, the limit for Telegram.",
		"Too many files are waiting to be sent; try again later.",
		"The Telegram file budget for the last 24 hours is used up; a link is sent instead.", "Sending as a file (%s).",
		"The file %s is no longer available.", "The file %s could not be sent through Telegram.", "Downloading through the bot is turned off.",
		"File downloads are turned off.", "File downloads: admins only.", "File downloads: all allowed users.",
	} {
		if hungarian[key] == "" {
			t.Errorf("no Hungarian translation for %q", key)
		}
	}
	for _, line := range helpLines {
		if hungarian[line] == "" {
			t.Errorf("no Hungarian translation for the help line %q", line)
		}
	}
	// The whole help must fit one Telegram message in every language.
	for _, language := range i18n.Codes() {
		for _, policy := range []string{"off", "admins", "users"} {
			help := (&TelegramCommands{Language: language, Downloads: policy}).help()
			if n := telegram.Length(help); n > 3900 {
				t.Errorf("%s help is %d characters", language, n)
			}
		}
	}
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	initTelegramInbox(t, db, "admins")
	for i := 1; i <= 9; i++ {
		if _, err := db.Exec(fmt.Sprintf(`INSERT OR IGNORE INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES(1,'R','r','https://x.example',0,'x');
			INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-%d',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:01Z','completed','2026-01-0%d')`, i, i)); err != nil {
			t.Fatal(err)
		}
	}
	h := &TelegramCommands{Language: "hu", Downloads: "admins"}
	list := handleReply(t, db, h, as(admin, "clips", "1"), nil)
	if !strings.HasPrefix(list.Text, "Részletek (1. oldal)") || !hasButton(list, "get:go-9") || !hasButton(list, "clips:2") ||
		len(list.Buttons) != 3 || len(list.Buttons[0]) != 4 || list.Buttons[2][0].Text != "Következő" {
		t.Fatalf("Hungarian list: %q %+v", list.Text, list.Buttons)
	}
}

// /day sends the notes and the audio first, names every kind of file, and
// never calls a file that is on this server unavailable because the reply
// already carries three documents.
func TestTelegramDayWithMoreThanThreeFiles(t *testing.T) {
	dir := t.TempDir()
	exports := filepath.Join(dir, "exports")
	folder := filepath.Join(exports, "daily", "main")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Main','main','https://a.example/','x');
		INSERT INTO go_daily_archive_days(station_id,day,status,recorded_seconds,created_at,updated_at)
		VALUES(1,'2026-01-01','local',60,'x','x'),(1,'2026-01-02','hourly',60,'x','x')`); err != nil {
		t.Fatal(err)
	}
	add := func(day, kind, part, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,part,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES(?,1,?,?,?,?,?,'',4,'local','x','x')`, name, day, kind, part, name, filepath.Join("main", name)); err != nil {
			t.Fatal(err)
		}
	}
	add("2026-01-01", "transcript", "day", "main-20260101-transcript.txt")
	add("2026-01-01", "subtitles", "day", "main-20260101.srt")
	add("2026-01-01", "notes", "day", "main-20260101-notes.txt")
	add("2026-01-01", "audio", "day", "main-20260101.opus")
	add("2026-01-02", "notes", "day", "main-20260102-notes.txt")
	for hour := 0; hour < 5; hour++ {
		add("2026-01-02", "audio", fmt.Sprintf("h%02d", hour), fmt.Sprintf("main-20260102-%02d.opus", hour))
	}
	initTelegramInbox(t, db, "admins")
	h := &TelegramCommands{Exports: exports, Downloads: "admins", PublicURL: "https://oasa.example"}

	day := handleReply(t, db, h, as(admin, "day", "1:2026-01-01"), nil)
	sent := map[string]bool{}
	for _, doc := range day.Documents {
		sent[doc.Name] = true
	}
	if !sent["main-20260101-notes.txt"] || !sent["main-20260101.opus"] {
		t.Errorf("the notes and the audio are not both sent: %v", sent)
	}
	if n := strings.Count(day.Text, "Audio: Sending as a file"); n > 1 {
		t.Errorf("%d files are called Audio, the day has one audio file", n)
	}
	for _, reply := range []string{day.Text, handleReply(t, db, h, as(admin, "day", "1:2026-01-02"), nil).Text} {
		if strings.Contains(reply, "The file is not available on this server.") {
			t.Errorf("files that are on this server are reported as missing:\n%s", reply)
		}
	}
}

package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// fakeBotAPI serves getUpdates from a queue and records the other calls.
type fakeBotAPI struct {
	mu      sync.Mutex
	calls   []string
	offsets []int64
	batches [][]string
}

func (f *fakeBotAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.calls = append(f.calls, method)
	result := "true"
	switch method {
	case "getUpdates":
		f.offsets = append(f.offsets, int64(body["offset"].(float64)))
		result = "[]"
		if len(f.batches) > 0 {
			result = "[" + strings.Join(f.batches[0], ",") + "]"
			f.batches = f.batches[1:]
		}
	case "getMe":
		result = `{"id":1,"is_bot":true,"username":"oasa_test_bot"}`
	case "getWebhookInfo":
		result = `{"url":"https://relay.example/telegram","pending_update_count":2,"last_error_message":"Connection refused"}`
	}
	f.mu.Unlock()
	if method == "getUpdates" && result == "[]" {
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
}

func pollMessage(id, user, chat int64, text string) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":%d,"is_bot":false},"chat":{"id":%d,"type":"private"},"text":%q}}`,
		id, user, chat, text)
}

func TestPollerQueuesAllowedUpdatesAndKeepsOffset(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "poll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &Inbox{DB: db, Polling: true, AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatalf("polling inbox without webhook secret: %v", err)
	}
	api := &fakeBotAPI{batches: [][]string{{pollMessage(100, 10, 10, "/stations"), pollMessage(101, 99, 99, "/stations"), `{"update_id":102,"edited_message":{}}`},
		{pollMessage(103, 10, 10, "/help")}}}
	server := httptest.NewServer(api)
	defer server.Close()
	client, err := NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- (&Poller{Inbox: inbox, Client: client, Timeout: time.Second}).Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var queued int
		_ = db.QueryRow(`SELECT count(*) FROM go_telegram_inbox`).Scan(&queued)
		if queued == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued %d updates", queued)
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var commands []string
	rows, _ := db.Query(`SELECT update_id||':'||command FROM go_telegram_inbox ORDER BY update_id`)
	for rows.Next() {
		var c string
		_ = rows.Scan(&c)
		commands = append(commands, c)
	}
	rows.Close()
	if strings.Join(commands, " ") != "100:stations 103:help" {
		t.Fatalf("queued: %v (the unauthorized and unsupported updates must be skipped)", commands)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.calls[0] != "deleteWebhook" {
		t.Fatalf("webhook not removed before polling: %v", api.calls)
	}
	// Each poll confirms the updates handled before it.
	if api.offsets[0] != 0 || api.offsets[1] != 103 || api.offsets[2] != 104 {
		t.Fatalf("offsets: %v", api.offsets)
	}
	var saved int64
	if err := db.QueryRow(`SELECT next_offset FROM go_telegram_poll`).Scan(&saved); err != nil || saved != 104 {
		t.Fatalf("saved offset %d: %v", saved, err)
	}
}

func TestWebhookManagementCalls(t *testing.T) {
	api := &fakeBotAPI{}
	server := httptest.NewServer(api)
	defer server.Close()
	client, _ := NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	client.baseURL = server.URL
	ctx := context.Background()
	if name, err := client.BotName(ctx); err != nil || name != "oasa_test_bot" {
		t.Fatalf("getMe: %q %v", name, err)
	}
	info, err := client.WebhookInfo(ctx)
	if err != nil || info.URL != "https://relay.example/telegram" || info.PendingUpdateCount != 2 || info.LastErrorMessage != "Connection refused" {
		t.Fatalf("webhook info: %+v %v", info, err)
	}
	if err := client.SetWebhook(ctx, "http://insecure.example/hook", "secret-secret-1234"); err == nil {
		t.Fatal("non-HTTPS webhook accepted")
	}
	if err := client.SetWebhook(ctx, "https://relay.example/telegram", "short"); err == nil {
		t.Fatal("invalid secret accepted")
	}
	if err := client.SetWebhook(ctx, "https://relay.example/telegram", "secret-secret-1234"); err != nil {
		t.Fatal(err)
	}
}

// restartedQueueAPI answers getUpdates like Telegram's Bot API server: an
// offset more than 10 past the newest update is ignored (the queue is read
// from its head and nothing is confirmed), and a repeated offset within half
// a second returns one update.
type restartedQueueAPI struct {
	mu     sync.Mutex
	ids    []int64
	tail   int64
	offset int64
	last   time.Time
	polls  int
}

func (q *restartedQueueAPI) add(id int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ids, q.tail = append(q.ids, id), id+1
}

func (q *restartedQueueAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/getUpdates") {
		fmt.Fprint(w, `{"ok":true,"result":true}`)
		return
	}
	var body struct {
		Offset int64 `json:"offset"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	q.mu.Lock()
	q.polls++
	limit := 100
	if body.Offset == q.offset && time.Since(q.last) < 500*time.Millisecond {
		limit = 1
	}
	q.offset, q.last = body.Offset, time.Now()
	if body.Offset <= q.tail+10 {
		for len(q.ids) > 0 && q.ids[0] < body.Offset {
			q.ids = q.ids[1:]
		}
	}
	var out []string
	for _, id := range q.ids[:min(limit, len(q.ids))] {
		out = append(out, pollMessage(id, 10, 10, "/stations"))
	}
	q.mu.Unlock()
	if len(out) == 0 {
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(out, ","))
}

// Another bot has its own update IDs, and Telegram may restart them at a
// random number after a week without updates. The poller must follow lower
// IDs than the stored offset: otherwise nothing is ever confirmed and every
// command after the first one is lost.
func TestPollerFollowsLowerUpdateIDsAfterABotChange(t *testing.T) {
	ctx := context.Background()
	inbox := &Inbox{Polling: true, AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	db := openInbox(t, inbox)
	api := &restartedQueueAPI{}
	server := httptest.NewServer(api)
	defer server.Close()
	client, err := NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	poller := &Poller{Inbox: inbox, Client: client, Timeout: time.Second}
	if _, err := poller.offset(ctx); err != nil {
		t.Fatal(err)
	}
	if err := poller.saveOffset(ctx, 900_000_001); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- poller.Run(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for id := int64(5_000_000); id < 5_000_003; id++ {
		api.add(id)
		deadline := time.Now().Add(5 * time.Second)
		for {
			var queued int
			if err := db.QueryRow(`SELECT count(*) FROM go_telegram_inbox WHERE update_id=?`, id).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			if queued == 1 {
				break
			}
			if time.Now().After(deadline) {
				api.mu.Lock()
				defer api.mu.Unlock()
				t.Fatalf("command %d was never received: %d polls with offset %d, %d updates still unconfirmed", id, api.polls, api.offset, len(api.ids))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

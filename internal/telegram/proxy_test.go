package telegram

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestProxyWaitsForDurableWorkerAcceptance(t *testing.T) {
	const hookSecret = "test-webhook-secret"
	const workerSecret = "test-worker-secret-123456789012345"
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	inbox := &Inbox{DB: db, Secret: hookSecret, AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{20: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	worker, err := WorkerHandler(inbox, workerSecret)
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewTLSServer(worker)
	defer backend.Close()
	proxy, err := NewProxy(hookSecret, workerSecret, backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy.http.Transport = backend.Client().Transport
	payload := `{"update_id":10,"message":{"from":{"id":10},"chat":{"id":20,"type":"private"},"text":"/help"}}`
	call := func(secret string) int {
		req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(payload))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, req)
		return w.Code
	}
	if code := call("incorrect"); code != http.StatusForbidden {
		t.Fatalf("bad webhook secret=%d", code)
	}
	if code := call(hookSecret); code != http.StatusOK {
		t.Fatalf("webhook=%d", code)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM go_telegram_inbox WHERE update_id=10").Scan(&count); err != nil || count != 1 {
		t.Fatalf("durable records=%d err=%v", count, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code := call(hookSecret); code != http.StatusServiceUnavailable {
		t.Fatalf("failed worker acknowledged=%d", code)
	}
	if _, err := NewProxy(hookSecret, workerSecret, "http://example.test/"); err == nil {
		t.Fatal("plaintext worker endpoint accepted")
	}
	unrelated := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer unrelated.Close()
	proxy.workerURL = unrelated.URL
	proxy.http.Transport = unrelated.Client().Transport
	if code := call(hookSecret); code != http.StatusServiceUnavailable {
		t.Fatalf("unrelated HTTP success acknowledged=%d", code)
	}
}

func TestWorkerRejectsWrongCredential(t *testing.T) {
	inbox := &Inbox{Secret: "test-webhook-secret"}
	handler, err := WorkerHandler(inbox, "test-worker-secret-123456789012345")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("worker authorization=%d", w.Code)
	}
}

func TestRelayAcceptsPlainHTTPOnlyOnLoopback(t *testing.T) {
	worker := strings.Repeat("w", 40)
	for endpoint, ok := range map[string]bool{
		"https://worker.example/internal/telegram/enqueue": true, "http://127.0.0.1:8000/internal/telegram/enqueue": true,
		"http://worker.example/internal/telegram/enqueue": false,
	} {
		if _, err := NewProxy("webhook-secret-12345", worker, endpoint); (err == nil) != ok {
			t.Errorf("%s: accepted=%v", endpoint, err == nil)
		}
	}
}

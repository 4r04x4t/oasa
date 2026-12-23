// Package relaytest checks the serverless Telegram relays in
// deploy/serverless against the real worker endpoint.
package relaytest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"net/http/httptest"

	_ "github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/telegram"
)

const (
	webhookSecret = "webhook-secret-123456"
	workerSecret  = "worker-secret-0123456789abcdefghijkl"
)

func update(id, user int64) string {
	return fmt.Sprintf(`{"update_id":%d,"message":{"from":{"id":%d,"is_bot":false},"chat":{"id":%d,"type":"private"},"text":"/stations"}}`, id, user, user)
}

// buildRelays assembles the relay folders and returns their directory.
func buildRelays(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"node", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dist := t.TempDir()
	if out, err := exec.Command("bash", "../../deploy/serverless/build.sh", dist).CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	return dist
}

func TestServerlessRelays(t *testing.T) {
	dist := buildRelays(t)
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "inbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inbox := &telegram.Inbox{DB: db, Secret: webhookSecret, AllowedUsers: map[int64]bool{10: true}, AllowedChats: map[int64]bool{10: true}}
	if err := inbox.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	handler, err := telegram.WorkerHandler(inbox, workerSecret)
	if err != nil {
		t.Fatal(err)
	}
	worker := httptest.NewTLSServer(handler)
	defer worker.Close()
	run := func(secret, body string) map[string]int {
		t.Helper()
		cmd := exec.Command("node", "harness.mjs", dist, secret, body)
		cmd.Env = append(os.Environ(), "NODE_TLS_REJECT_UNAUTHORIZED=0", "NODE_NO_WARNINGS=1",
			"OASA_WORKER_URL="+worker.URL, "OASA_TELEGRAM_SECRET="+webhookSecret, "OASA_TELEGRAM_WORKER_SECRET="+workerSecret)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("harness: %v %s", err, out)
		}
		var results map[string]int
		if err := json.Unmarshal(out, &results); err != nil {
			t.Fatalf("harness output %q: %v", out, err)
		}
		return results
	}
	queued := func() int {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM go_telegram_inbox`).Scan(&n)
		return n
	}
	results := run(webhookSecret, update(1, 10))
	if len(results) != 7 {
		t.Fatalf("results: %v", results)
	}
	for platform, status := range results {
		if status != 200 {
			t.Errorf("%s: allowed update got %d", platform, status)
		}
	}
	if queued() != 1 {
		t.Fatalf("the same update must be queued once, got %d", queued())
	}
	// A wrong webhook secret is refused by every function relay before the
	// worker is contacted (Telegram Serverless has no webhook secret).
	results = run("wrong-secret-123456789", update(2, 10))
	for platform, status := range results {
		if platform != "telegram_serverless" && status != 403 {
			t.Errorf("%s: wrong secret got %d", platform, status)
		}
	}
	// A sender that is not allowed is refused for good, and so is an update
	// over 64 KiB. The relays acknowledge both: Telegram would repeat them and
	// hold back the later messages of the chat.
	for what, body := range map[string]string{
		"unauthorized sender": update(3, 99),
		"oversized update":    strings.Replace(update(4, 10), "/stations", strings.Repeat("a", 70_000), 1),
	} {
		for platform, status := range run(webhookSecret, body) {
			if status != 200 {
				t.Errorf("%s: %s got %d", platform, what, status)
			}
		}
	}
	if queued() != 2 {
		t.Fatalf("queued %d (update 2 only via Telegram Serverless)", queued())
	}
	// A misconfigured relay fails closed.
	cmd := exec.Command("node", "--input-type=module", "-e",
		`import { config } from "`+filepath.Join(dist, "cloudflare", "relay.mjs")+`";
		console.log(JSON.stringify([config({}), config({OASA_TELEGRAM_SECRET:"x", OASA_TELEGRAM_WORKER_SECRET:"y", OASA_WORKER_URL:"http://w"})]))`)
	out, err := cmd.Output()
	if err != nil || string(out) != "[null,null]\n" {
		t.Fatalf("misconfiguration: %s %v", out, err)
	}
}

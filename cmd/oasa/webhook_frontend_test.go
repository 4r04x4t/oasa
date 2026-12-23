package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/server"
)

// In the cloud container the bot can be configured in Settings after the
// frontend started without Telegram variables, so /telegram/webhook reaches
// the worker through the plain proxy. Telegram must get the worker's own
// answer. Only refused requests are sent, so nothing is queued or replied to.
func TestWebhookThroughThePlainFrontendGetsTheWorkersAnswer(t *testing.T) {
	needMediaTools(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config{storage: t.TempDir(), ffmpeg: "ffmpeg", ffprobe: "ffprobe", adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long",
		backendSecret: strings.Repeat("b", 48), telegramToken: "123456:" + strings.Repeat("A", 35), telegramSecret: "webhook-secret-123456",
		telegramMode: "webhook", telegramUsers: "10", telegramChats: "10", telegramDownloads: "off"}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- run(ctx, cfg, listener, runHooks{}) }()
	defer func() { cancel(); <-ended }()
	base := "http://" + listener.Addr().String()
	client := &http.Client{Timeout: 30 * time.Second}
	send := func(base, method, secret, body string) int {
		r, _ := http.NewRequest(method, base+"/telegram/webhook", strings.NewReader(body))
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
		resp, err := client.Do(r)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for deadline := time.Now().Add(2 * time.Minute); send(base, http.MethodGet, "", "") == 0; time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-ended:
			ended <- err
			t.Fatalf("the worker stopped: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker did not start")
		}
	}
	proxy, err := server.NewFrontendProxy(base, cfg.backendSecret)
	if err != nil {
		t.Fatal(err)
	}
	frontend := httptest.NewServer(proxy)
	defer frontend.Close()
	for name, request := range map[string][2]string{
		"sender not on the list": {cfg.telegramSecret, `{"update_id":1,"message":{"from":{"id":99},"chat":{"id":99,"type":"private"},"text":"/help"}}`},
		"wrong webhook secret":   {"wrong-secret-1234567", `{}`},
	} {
		direct, proxied := send(base, http.MethodPost, request[0], request[1]), send(frontend.URL, http.MethodPost, request[0], request[1])
		if direct == 0 || direct == http.StatusBadGateway || proxied != direct {
			t.Errorf("%s: the worker answers %d, through the frontend Telegram gets %d", name, direct, proxied)
		}
	}
}

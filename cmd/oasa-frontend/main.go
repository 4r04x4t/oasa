// Command oasa-frontend is a stateless HTTPS-to-worker HTTP frontend.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/telegram"
)

func handler(backendURL, backendSecret, webhookSecret, workerSecret string) (http.Handler, error) {
	proxy, err := server.NewFrontendProxy(backendURL, backendSecret)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/", proxy)
	if webhookSecret != "" || workerSecret != "" {
		if webhookSecret == "" || workerSecret == "" {
			return nil, errors.New("both Telegram forwarding secrets are required")
		}
		bot, err := telegram.NewProxy(webhookSecret, workerSecret, strings.TrimSuffix(backendURL, "/")+"/internal/telegram/enqueue")
		if err != nil {
			return nil, err
		}
		mux.Handle("/telegram/webhook", bot)
	}
	return mux, nil
}

func main() {
	h, err := handler(os.Getenv("OASA_BACKEND_URL"), os.Getenv("OASA_BACKEND_SECRET"),
		os.Getenv("OASA_TELEGRAM_SECRET"), os.Getenv("OASA_TELEGRAM_WORKER_SECRET"))
	if err != nil {
		log.Fatal(err)
	}
	address := os.Getenv("OASA_FRONTEND_LISTEN")
	if address == "" {
		address = "127.0.0.1:8080"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal(err)
	}
	defer listener.Close()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	select {
	case err = <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = srv.Shutdown(shutdown)
		cancel()
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

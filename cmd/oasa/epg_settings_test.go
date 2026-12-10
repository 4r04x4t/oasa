package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEPGAndScraperSettings(t *testing.T) {
	values := map[string]string{"OASA_STORAGE": t.TempDir()}
	get := func(k string) string { return values[k] }
	c, err := settingsFrom(get)
	if err != nil || !c.epg || c.epgPrivate || c.epgRefresh != 6*time.Hour || c.epgDaysAhead != 2 || c.scraperUserAgent != "" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	values["OASA_EPG_REFRESH"], values["OASA_EPG_DAYS_AHEAD"], values["OASA_EPG"] = "15m", "14", "false"
	values["OASA_SCRAPER_USER_AGENT"] = " MyArchive/1.0 (+https://example.org) "
	if c, err = settingsFrom(get); err != nil || c.epg || c.epgRefresh != 15*time.Minute || c.epgDaysAhead != 14 ||
		c.scraperUserAgent != "MyArchive/1.0 (+https://example.org)" {
		t.Fatalf("custom: %+v %v", c, err)
	}
	for key, bad := range map[string][]string{
		"OASA_EPG_REFRESH":        {"5m", "200h", "soon"},
		"OASA_EPG_DAYS_AHEAD":     {"15", "-1", "two"},
		"OASA_EPG_ALLOW_PRIVATE":  {"maybe"},
		"OASA_SCRAPER_USER_AGENT": {"bad\nagent", strings.Repeat("a", 257), "ünicode"},
	} {
		for _, value := range bad {
			saved := values[key]
			values[key] = value
			_, err := settingsFrom(get)
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s=%q: %v", key, value, err)
			}
			values[key] = saved
		}
	}
}

// With every optional worker the program still shuts down: the error
// channel is sized from the worker list, including the programme guide.
func TestStartupWithProgrammeGuideWorker(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cfg := config{storage: t.TempDir(), ffmpeg: ffmpeg, ffprobe: ffprobe, adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long",
		epg: true, epgRefresh: time.Hour, epgDaysAhead: 2, scraperUserAgent: "Test/1.0"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg, listener, runHooks{}) }()
	client := &http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(10 * time.Second); ; {
		resp, err := client.Get("http://" + listener.Addr().String() + "/api/health")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server not ready: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if info, err := os.Stat(filepath.Join(cfg.storage, "epg")); err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Errorf("epg folder: %v %v", info, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(35 * time.Second):
		t.Fatal("server did not stop")
	}
}

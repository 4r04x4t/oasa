package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/server"
)

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "127.0.0.1:" + strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

// Settings saved in the web interface are applied by an in-process restart:
// the worker comes back on the new address and the session survives.
func TestApplySavedSettings(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	first, second := freePort(t), freePort(t)
	t.Setenv("OASA_STORAGE", t.TempDir())
	t.Setenv("OASA_LISTEN", first)
	t.Setenv("OASA_ADMIN_ID", "TEST-IDENTITY-01")
	t.Setenv("OASA_ADMIN_PASSWORD", "test-passphrase-long")
	t.Setenv("OASA_ENCODER_EFFORT", "5")
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, envCfg) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("serve did not stop")
		}
	}()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	call := func(address, method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+address+path, strings.NewReader(body))
		req.Header.Set("Origin", "http://"+address)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	waitFor := func(address string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			if code, _ := call(address, http.MethodGet, "/api/auth/me", ""); code != 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("no server on %s", address)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitFor(first)
	if code, _ := call(first, http.MethodPost, "/api/auth/login", `{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`); code != http.StatusOK {
		t.Fatalf("login: %d", code)
	}
	body := `{"values":{"OASA_LISTEN":"` + second + `","OASA_MAX_RECORDERS":"3"},"password":"test-passphrase-long"}`
	if code, out := call(first, http.MethodPost, "/api/settings", body); code != http.StatusOK {
		t.Fatalf("save: %d %v", code, out)
	}
	if code, _ := call(first, http.MethodPost, "/api/settings/apply", `{}`); code != http.StatusAccepted {
		t.Fatalf("apply: %d", code)
	}
	waitFor(second)
	// The session cookie is per host; carry it to the new port.
	u, _ := http.NewRequest(http.MethodGet, "http://"+first+"/", nil)
	n, _ := http.NewRequest(http.MethodGet, "http://"+second+"/", nil)
	jar.SetCookies(n.URL, jar.Cookies(u.URL))
	code, out := call(second, http.MethodGet, "/api/capacity", "")
	if code != http.StatusOK {
		t.Fatalf("session lost after applying: %d", code)
	}
	if limits := out["limits"].(map[string]any); limits["max_recorders"] != float64(3) {
		t.Fatalf("new limit not applied: %v", limits)
	}
	if code, _ := call(first, http.MethodGet, "/api/auth/me", ""); code != 0 {
		t.Fatal("the old address still answers")
	}
}

// An invalid saved value (for example from an older version) must not stop
// the worker: it starts with the environment settings and says why.
func TestInvalidSavedSettingsFallBackToEnvironment(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	address := freePort(t)
	storage := t.TempDir()
	t.Setenv("OASA_STORAGE", storage)
	t.Setenv("OASA_LISTEN", address)
	t.Setenv("OASA_ADMIN_ID", "TEST-IDENTITY-01")
	t.Setenv("OASA_ADMIN_PASSWORD", "test-passphrase-long")
	t.Setenv("OASA_ENCODER_EFFORT", "5")
	envCfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_MAX_RECORDERS','-5','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, envCfg) }()
	defer func() { cancel(); <-done }()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	deadline := time.Now().Add(20 * time.Second)
	for {
		req, _ := http.NewRequest(http.MethodPost, "http://"+address+"/api/auth/login",
			strings.NewReader(`{"identifier":"TEST-IDENTITY-01","password":"test-passphrase-long"}`))
		req.Header.Set("Origin", "http://"+address)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	resp, err := client.Get("http://" + address + "/api/settings")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if message, _ := out["load_error"].(string); !strings.Contains(message, "OASA_MAX_RECORDERS") {
		t.Fatalf("load error: %v", out["load_error"])
	}
}

package server

import (
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The disk is full while Retry writes the lost text files of a day again.
// Nothing half-written keeps the next Retry from making them.
func TestRetryRebuildsLostTextsAfterAFullDisk(t *testing.T) {
	// The limit below holds for the whole process. In this one it could also hit
	// the log that go test keeps of the files the tests open, which fails the
	// package although every test has passed.
	if os.Getenv("OASA_TEST_FULL_DISK") == "" {
		child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		child.Env = append(os.Environ(), "OASA_TEST_FULL_DISK=1")
		output, err := child.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
		if strings.Contains(string(output), "--- SKIP") {
			t.Skip("skipped in the child process")
		}
		return
	}
	s, content := lostTextsDay(t)
	// No file can grow beyond 16 bytes, so each write ends halfway.
	var before syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &before); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 16, Max: before.Max}); err != nil {
		t.Fatal(err)
	}
	code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`)
	err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &before)
	signal.Reset(syscall.SIGXFSZ)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusInternalServerError {
		t.Fatalf("Retry on a full disk: %d %s", code, body)
	}
	dir := filepath.Join(s.Exports, "daily", "test")
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("left by the failed Retry: %v, %v", left, err)
	}
	retryTestDay(t, s)
	for name, want := range content {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != want {
			t.Errorf("%s was not rebuilt: %v\n%s\nwant:\n%s", name, err, data, want)
		}
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Errorf("after Retry the day is %s (%s), files %s", status, message, fileStates(t, s))
	}
}

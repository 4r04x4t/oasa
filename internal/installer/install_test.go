// Package installer tests install.sh in staging mode (--root), which makes
// no user, ownership or systemd changes.
package installer

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var script = filepath.Join("..", "..", "install.sh")

func runInstaller(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func fakeBinary(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "oasa")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n# "+content+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func readEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	env := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if key, value, ok := strings.Cut(scanner.Text(), "="); ok && !strings.HasPrefix(key, "#") {
			env[key] = value
		}
	}
	return env
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestInstallUpgradeAndUninstall(t *testing.T) {
	root := t.TempDir()
	out, err := runInstaller(t, "--root", root, "--binary", fakeBinary(t, "v1"), "--listen", "127.0.0.1:8123", "-y")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	bin := filepath.Join(root, "usr/local/bin/oasa")
	env := filepath.Join(root, "etc/oasa/oasa.env")
	unit := filepath.Join(root, "etc/systemd/system/oasa.service")
	data := filepath.Join(root, "var/lib/oasa")
	if mode(t, bin) != 0755 || mode(t, env) != 0640 || mode(t, data) != 0750 || mode(t, filepath.Dir(env)) != 0750 {
		t.Fatalf("modes: bin %v env %v data %v", mode(t, bin), mode(t, env), mode(t, data))
	}
	config := readEnv(t, env)
	if config["OASA_STORAGE"] != "/var/lib/oasa" || config["OASA_LISTEN"] != "127.0.0.1:8123" || config["OASA_LANGUAGE"] != "en" ||
		!regexp.MustCompile(`^[A-Za-z0-9]{16}$`).MatchString(config["OASA_ADMIN_ID"]) ||
		!regexp.MustCompile(`^[A-Za-z0-9]{24}$`).MatchString(config["OASA_ADMIN_PASSWORD"]) {
		t.Fatalf("configuration: %v", config)
	}
	if !strings.Contains(out, config["OASA_ADMIN_PASSWORD"]) || strings.Count(out, config["OASA_ADMIN_PASSWORD"]) != 1 {
		t.Fatal("the generated password should be shown exactly once")
	}
	unitText, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/local/bin/oasa", "EnvironmentFile=/etc/oasa/oasa.env", "ReadWritePaths=/var/lib/oasa",
		"User=oasa", "NoNewPrivileges=true", "ProtectSystem=strict"} {
		if !strings.Contains(string(unitText), want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	// A recording and a database appear; an upgrade must keep them and the
	// configuration, and replace the binary.
	for _, name := range []string{"data.db", "recordings/x/run-1/segment-000000000.mp3"} {
		path := filepath.Join(data, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(env)
	out, err = runInstaller(t, "--root", root, "--binary", fakeBinary(t, "v2"), "--language", "hu", "-y")
	if err != nil || !strings.Contains(out, "Upgrading") || !strings.Contains(out, "Keeping the existing configuration") {
		t.Fatalf("upgrade: %v\n%s", err, out)
	}
	if after, _ := os.ReadFile(env); string(after) != string(before) {
		t.Fatal("upgrade changed the configuration")
	}
	if content, _ := os.ReadFile(bin); !strings.Contains(string(content), "v2") {
		t.Fatal("upgrade did not replace the binary")
	}
	if strings.Contains(out, config["OASA_ADMIN_PASSWORD"]) {
		t.Fatal("upgrade printed the stored password")
	}
	// Uninstall removes the program, never the data or configuration.
	out, err = runInstaller(t, "--root", root, "--uninstall", "-y")
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	for _, gone := range []string{bin, unit} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still exists", gone)
		}
	}
	for _, kept := range []string{env, filepath.Join(data, "data.db"), filepath.Join(data, "recordings/x/run-1/segment-000000000.mp3")} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
}

func TestExistingDatabaseGetsNoGeneratedAdministrator(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "srv/oasa"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "srv/oasa/data.db"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runInstaller(t, "--root", root, "--binary", fakeBinary(t, "v1"), "--data-dir", "/srv/oasa", "-y")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	config := readEnv(t, filepath.Join(root, "etc/oasa/oasa.env"))
	if config["OASA_STORAGE"] != "/srv/oasa" || config["OASA_ADMIN_ID"] != "" || strings.Contains(out, "First administrator") {
		t.Fatalf("existing database: %v\n%s", config, out)
	}
}

func TestRejectedOptionsAndDryRun(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"--listen", "0.0.0.0:8000"},
		{"--listen", "192.168.1.10:8000"},
		{"--data-dir", "relative/path"},
		{"--language", "de"},
		{"--user", "Bad User"},
		{"--frobnicate"},
	} {
		if out, err := runInstaller(t, append([]string{"--root", root, "--binary", fakeBinary(t, "x"), "-y"}, args...)...); err == nil {
			t.Errorf("%v accepted:\n%s", args, out)
		}
	}
	out, err := runInstaller(t, "--root", root, "--binary", fakeBinary(t, "x"), "--dry-run")
	if err != nil || !strings.Contains(out, "$ install -m 0755") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("dry run or rejected options changed files: %v", entries)
	}
}

// The real path: build from source, install staged, start the installed
// binary with the generated configuration and log in as the generated
// administrator.
func TestBuildInstallAndStart(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	for _, tool := range []string{"go", "cc", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	root := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	address := "127.0.0.1:" + strconv.Itoa(port)
	out, err := runInstaller(t, "--root", root, "--listen", address, "-y")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	config := readEnv(t, filepath.Join(root, "etc/oasa/oasa.env"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(root, "usr/local/bin/oasa"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for key, value := range config {
		if key == "OASA_STORAGE" {
			value = filepath.Join(root, value)
		}
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	logs, _ := os.Create(filepath.Join(t.TempDir(), "oasa.log"))
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(os.Interrupt); _ = cmd.Wait() }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := http.Get("http://" + address + "/")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(logs.Name())
			t.Fatalf("installed binary did not answer: %v\n%s", err, log)
		}
		time.Sleep(200 * time.Millisecond)
	}
	body := `{"identifier":"` + config["OASA_ADMIN_ID"] + `","password":"` + config["OASA_ADMIN_PASSWORD"] + `"}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+address+"/api/auth/login", strings.NewReader(body))
	req.Header.Set("Origin", "http://"+address)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login with the generated administrator: %v %v", err, resp)
	}
	resp.Body.Close()
}

func TestDryRunShowsNoCredentials(t *testing.T) {
	out, err := runInstaller(t, "--root", t.TempDir(), "--binary", fakeBinary(t, "x"), "--dry-run")
	if err != nil || strings.Contains(out, "identifier:") || !strings.Contains(out, "would be generated") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
}

func TestEnvFileInstallAndValidation(t *testing.T) {
	root := t.TempDir()
	srcDir := t.TempDir()
	sample := "OASA_STORAGE=/var/lib/oasa\nOASA_LISTEN=127.0.0.1:8000\nOASA_ADMIN_ID=customadminid12345\n"
	samplePath := filepath.Join(srcDir, "custom.env")
	if err := os.WriteFile(samplePath, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runInstaller(t, "--root", root, "--binary", fakeBinary(t, "v1"), "--env-file", samplePath, "-y")
	if err != nil {
		t.Fatalf("install --env-file: %v\n%s", err, out)
	}
	if strings.Contains(out, "First administrator") {
		t.Fatalf("--env-file should not print generated administrator:\n%s", out)
	}
	envPath := filepath.Join(root, "etc/oasa/oasa.env")
	got, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sample || mode(t, envPath) != 0640 {
		t.Fatalf("installed env mismatch: mode=%v got=%q", mode(t, envPath), string(got))
	}
	// Re-running with --env-file keeps existing config and warns.
	otherPath := filepath.Join(srcDir, "other.env")
	if err := os.WriteFile(otherPath, []byte("OASA_LISTEN=127.0.0.1:9000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = runInstaller(t, "--root", root, "--binary", fakeBinary(t, "v2"), "--env-file", otherPath, "-y")
	if err != nil || !strings.Contains(out, "--env-file ignored") {
		t.Fatalf("upgrade with --env-file: %v\n%s", err, out)
	}
	if after, _ := os.ReadFile(envPath); string(after) != sample {
		t.Fatal("upgrade with --env-file overwrote existing config")
	}
	// Non-loopback OASA_LISTEN or missing file must be rejected.
	badPath := filepath.Join(srcDir, "bad.env")
	if err := os.WriteFile(badPath, []byte("OASA_LISTEN=0.0.0.0:8000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{badPath, filepath.Join(srcDir, "missing.env")} {
		if out, err := runInstaller(t, "--root", t.TempDir(), "--binary", fakeBinary(t, "x"), "--env-file", bad, "-y"); err == nil {
			t.Errorf("bad --env-file %s accepted:\n%s", bad, out)
		}
	}
}

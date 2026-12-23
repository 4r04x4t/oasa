package recorder

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A recorder process that is killed (kill -9, out of memory, a crash) must
// not leave its FFmpeg behind: that one would keep listening and writing
// beside the recorder of the next start. It has to be gone at the latest when
// the next start has recovered the station. The test runs itself as the
// process that is killed.
func TestKilledRecorderLeavesNoFFmpegBehind(t *testing.T) {
	station := Station{ID: 1, Slug: "station", URL: os.Getenv("OASA_TEST_KILLED_RECORDER_URL"), Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 60}
	if root := os.Getenv("OASA_TEST_KILLED_RECORDER_ROOT"); root != "" {
		db, err := sql.Open("sqlite3", filepath.Join(root, "index.db"))
		if err != nil {
			t.Fatal(err)
		}
		w := Worker{DB: db, Root: root, OnProcess: func(pid int) { fmt.Printf("\npid %d\n", pid) }}
		t.Fatal(w.Run(context.Background(), station))
	}
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	db, root, unused := salvageFixture(t)
	if err := os.Remove(unused); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "source.mp3")
	tone(t, source, "120")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 800 {
			if _, err := w.Write(data[offset:min(offset+800, len(data))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer server.Close()
	station.URL = server.URL

	child := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	child.Env = append(os.Environ(), "OASA_TEST_KILLED_RECORDER_ROOT="+root, "OASA_TEST_KILLED_RECORDER_URL="+station.URL)
	output, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := 0
	lines := bufio.NewScanner(output)
	for pid == 0 && lines.Scan() {
		if text, ok := strings.CutPrefix(lines.Text(), "pid "); ok {
			pid, _ = strconv.Atoi(text)
		}
	}
	if pid == 0 {
		_ = child.Process.Kill()
		_ = child.Wait()
		t.Fatal("the recorder did not start FFmpeg")
	}
	// The command line is empty for a zombie nobody has waited for.
	running := func() bool {
		command, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return strings.Contains(string(command), root)
	}
	defer func() {
		if running() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}()
	written := func() (n int64) {
		files, _ := filepath.Glob(filepath.Join(root, "station", "run-*", "segment-*"))
		for _, file := range files {
			if info, err := os.Stat(file); err == nil {
				n += info.Size()
			}
		}
		return n
	}
	for deadline := time.Now().Add(60 * time.Second); written() < 16000; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = child.Process.Kill()
			_ = child.Wait()
			t.Fatal("nothing was recorded")
		}
	}
	if !running() {
		t.Fatal("FFmpeg is not running before the kill")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()

	// The next start.
	next := Worker{DB: db, Root: root}
	if err := next.Recover(context.Background(), station); err != nil {
		t.Logf("recovery: %v", err)
	}
	for deadline := time.Now().Add(10 * time.Second); running(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			before := written()
			time.Sleep(3 * time.Second)
			t.Fatalf("FFmpeg %d of the killed recorder still runs after the recovery and wrote %d bytes in the last 3 s", pid, written()-before)
		}
	}
}

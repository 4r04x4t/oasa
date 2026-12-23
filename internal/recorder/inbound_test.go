package recorder

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Received bytes come from the recorder's progress reports (usage-caps):
// a copying recorder receives what it writes, a new capture restarts its
// count, a transcoding one receives the source rate, and the title
// connections count too, also after their run was replaced.
func TestInboundBytesFromRecorderProgress(t *testing.T) {
	m := &Manager{runs: map[int64]*runningStation{}}
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	copying := &runningStation{status: Status{Decision: "copy"}, metaBytes: &atomic.Int64{}}
	m.runs[1] = copying
	for i, written := range []int64{1000, 3000, 6000, 500, 1500} {
		m.countProgress(1, copying, written, start.Add(time.Duration(i)*time.Second))
	}
	// 1000 + 2000 + 3000, then a new capture: 500 + 1000.
	if got := m.InboundBytes()[1]; got != 7500 {
		t.Fatalf("copying recorder: %d bytes, want 7500", got)
	}
	copying.metaBytes.Add(200)
	if got := m.InboundBytes()[1]; got != 7700 {
		t.Fatalf("with the title connection: %d, want 7700", got)
	}
	transcoding := &runningStation{status: Status{Decision: "opus 64k", Source: &SourceInfo{BitRate: 128000}}}
	m.runs[2] = transcoding
	m.countProgress(2, transcoding, 400, start)
	m.countProgress(2, transcoding, 800, start.Add(10*time.Second))
	// 400 written first, then 10 s at 128 kbit/s = 160,000 bytes.
	if got := m.InboundBytes()[2]; got != 160400 {
		t.Fatalf("transcoding recorder: %d, want 160400", got)
	}
	// A replaced run keeps its title bytes in the station total.
	m.foldRun(1, copying)
	copying.metaBytes.Add(999)
	m.runs[1] = &runningStation{bytes: &atomic.Int64{}}
	m.runs[1].bytes.Add(50)
	if got := m.InboundBytes()[1]; got != 7750 {
		t.Fatalf("after the run was replaced: %d, want 7750", got)
	}
}

func TestStartGateRefusesBeforeAnythingStarts(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := NewManager(t.Context(), db, t.TempDir(), "ffmpeg", "ffprobe")
	m.AllowPrivate = true // the test streams are on loopback
	m.StartGate = func(int64) error { return fmt.Errorf("%w: storage", ErrCapReached) }
	if err := m.Start(1); !errors.Is(err, ErrCapReached) {
		t.Fatalf("gate: %v", err)
	}
	if len(m.runs) != 0 {
		t.Fatal("a refused start left a run behind")
	}
}

// Closed segments may be removed, rewritten or downloaded again while the
// run goes on; only audio written for the first time counts.
func TestWrittenAudioNeverShrinksOrCountsTwice(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var written writtenAudio
	expect := func(step string, want int64) {
		t.Helper()
		if got, err := written.measure(dir, ".mp3"); err != nil || got != want {
			t.Errorf("%s: %d bytes, want %d (%v)", step, got, want, err)
		}
	}
	expect("nothing yet", 0)
	write("segment-000000000.mp3", 1000)
	write("segments.csv", 50)
	expect("first segment", 1000)
	write("segment-000000001.mp3", 300)
	expect("second segment", 1300)
	if err := os.Remove(filepath.Join(dir, "segment-000000000.mp3")); err != nil {
		t.Fatal(err)
	}
	expect("local copy removed", 1300)
	write("segment-000000001.mp3", 700)
	expect("second segment grows", 1700)
	write("segment-000000000.mp3", 1000)
	expect("downloaded again", 1700)
	write("salvaged-000000001.mp3", 700)
	expect("salvaged copy", 1700)
}

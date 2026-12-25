package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// The page asks /api/timeshift/resolve for the title of every second it
// plays, so one answer must not read the station's whole segment index: its
// cost may depend on the audio around the requested moment, not on how many
// months are archived without a gap.
func TestResolveCostDoesNotGrowWithTheArchive(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(1,'Radio','radio','https://radio.example/live',5,'x')`)
	exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`, end.AddDate(0, 0, -60).Unix(), end.Unix())
	exec(`INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		VALUES(1,'Artist','Song','Artist - Song','2025-12-31T11:55:00Z',?,180,'x')`, end.Add(-12*time.Hour-5*time.Minute).Unix())
	s := New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
	// 5-minute segments without a gap, newest day first.
	add := func(from, to int) {
		t.Helper()
		exec(`WITH RECURSIVE n(i) AS (SELECT ? UNION ALL SELECT i+1 FROM n WHERE i+1<?)
			INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			SELECT 1,i||'.mp3','/recordings/radio/'||i||'.mp3',strftime('%Y-%m-%dT%H:%M:%SZ',?-i*300-300,'unixepoch'),
			strftime('%Y-%m-%dT%H:%M:%SZ',?-i*300,'unixepoch'),300,1000,'mp3','completed','x' FROM n`, from*288, to*288, end.Unix(), end.Unix())
	}
	allocations := func() float64 {
		t.Helper()
		return testing.AllocsPerRun(3, func() {
			w := httptest.NewRecorder()
			s.resolve(w, httptest.NewRequest("GET", "/api/timeshift/resolve?station_id=1&target_time=2025-12-31T12:02:00Z", nil))
			var answer struct {
				Offset float64           `json:"offset_seconds"`
				Track  map[string]string `json:"track"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || w.Code != 200 || answer.Offset != 120 || answer.Track["raw_text"] != "Artist - Song" {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
		})
	}
	add(0, 3)
	small := allocations()
	add(3, 60)
	large := allocations()
	if large > 2*small {
		t.Fatalf("one resolved second costs %.0f allocations with 3 archived days and %.0f with 60", small, large)
	}
}

// Segment boundaries of one uninterrupted recording differ by rounding:
// 1 ns apart for MP3 and FLAC, 39 us overlapping for 44.1 kHz AAC. A title
// observed before such a boundary, with verified metadata coverage across
// it, is still the current title after it. A real gap ends it.
func TestTitleContinuesAcrossRoundedSegmentBoundary(t *testing.T) {
	for _, test := range []struct {
		offset time.Duration
		status string
	}{{0, "observed"}, {time.Nanosecond, "observed"}, {312 * time.Microsecond, "observed"}, {-39 * time.Microsecond, "observed"}, {time.Second, "unknown"}} {
		t.Run(test.offset.String(), func(t *testing.T) {
			env := newClipTestEnv(t)
			start := clipBase
			for _, name := range []string{"a.mp3", "b.mp3", "c.mp3"} {
				env.addSegment(t, 1, name, start, 5*time.Minute)
				start = start.Add(5*time.Minute + test.offset)
			}
			at := clipBase.Add(4 * time.Minute)
			if _, err := env.db.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Artist - Song',?,?,'x');
				INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`, at.Format(time.RFC3339Nano), epochSeconds(at),
				epochSeconds(clipBase), epochSeconds(clipBase.Add(20*time.Minute))); err != nil {
				t.Fatal(err)
			}
			title := func(at time.Time) any {
				w := env.call(http.MethodGet, "/api/timeshift/resolve?station_id=1&target_time="+url.QueryEscape(at.Format(time.RFC3339Nano)), "", "admin")
				var out map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
					t.Fatalf("resolve %s: %d %s", at, w.Code, w.Body)
				}
				return out["track_status"]
			}
			if got := title(clipBase.Add(4*time.Minute + 30*time.Second)); got != "observed" {
				t.Fatalf("before the boundary: %v", got)
			}
			for _, after := range []time.Duration{5*time.Minute + 30*time.Second, 11 * time.Minute} {
				if got := title(clipBase.Add(after)); got != test.status {
					t.Errorf("title %v after the recording started: %v, want %s", after, got, test.status)
				}
			}
		})
	}
}

// A title sent once and never changed stays the current one for days, as long
// as neither the audio nor the title connection was interrupted.
func TestResolveKeepsATitleObservedDaysAgo(t *testing.T) {
	env := newClipTestEnv(t)
	const hours = 60
	for i := 0; i < hours; i++ {
		env.addSegment(t, 1, strconv.Itoa(i)+".mp3", clipBase.Add(time.Duration(i)*time.Hour), time.Hour)
	}
	at := clipBase.Add(30 * time.Minute)
	if _, err := env.db.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Radio One',?,?,'x');
		INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?)`, at.Format(time.RFC3339Nano), epochSeconds(at),
		epochSeconds(clipBase), epochSeconds(clipBase.Add(hours*time.Hour))); err != nil {
		t.Fatal(err)
	}
	status := func() any {
		t.Helper()
		w := env.call(http.MethodGet, "/api/timeshift/resolve?station_id=1&target_time="+
			url.QueryEscape(clipBase.Add((hours-1)*time.Hour+time.Minute).Format(time.RFC3339Nano)), "", "admin")
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("resolve: %d %s", w.Code, w.Body)
		}
		return out["track_status"]
	}
	if got := status(); got != "observed" {
		t.Errorf("without an interruption: %v, want observed", got)
	}
	if _, err := env.db.Exec(`DELETE FROM segments WHERE filename='20.mp3'`); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "unknown" {
		t.Errorf("after a gap of an hour in the audio: %v, want unknown", got)
	}
}

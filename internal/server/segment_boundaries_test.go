package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// Segments of one uninterrupted recording are indexed with a few
// nanoseconds to about 0.3 ms between them: start and length are rounded
// separately (1 ns, about half of all MP3 and FLAC boundaries), and AAC at
// 48 kHz is measured by summing rounded packet lengths (312 us). The
// timeline shows such recordings as continuous, so playback must go on to
// the next segment and clips must cross the boundary; a real gap (more than
// 50 ms) still stops both. A title that began before the boundary is still the
// title after it, but not after a gap.
func TestPlaybackAndClipsCrossRoundedSegmentBoundaries(t *testing.T) {
	for _, test := range []struct {
		gap        time.Duration
		continuous bool
	}{{0, true}, {time.Nanosecond, true}, {312 * time.Microsecond, true}, {-39 * time.Microsecond, true}, {60 * time.Millisecond, false}} {
		t.Run(test.gap.String(), func(t *testing.T) {
			env := newClipTestEnv(t)
			paths := recordFixture(t, env.rec, "s", "libmp3lame", ".mp3", "mp3", nil, 2)
			env.addSegment(t, 1, paths[0], clipBase, 2*time.Second)
			second := env.addSegment(t, 1, paths[1], clipBase.Add(2*time.Second+test.gap), 2*time.Second)

			var timeline struct {
				Gaps  []any `json:"gaps"`
				Bands []any `json:"bands"`
			}
			w := env.call(http.MethodGet, "/api/timeshift/timeline?station_id=1&from=2026-01-01T00:00:00Z&to=2026-01-01T00:00:04Z", "", "admin")
			if err := json.Unmarshal(w.Body.Bytes(), &timeline); err != nil || (len(timeline.Gaps) == 0) != test.continuous {
				t.Fatalf("timeline: %d gaps, %d bands, %v", len(timeline.Gaps), len(timeline.Bands), err)
			}

			// The page plays the segment, then asks for the audio at its end.
			resolve := func(at string) (int, map[string]any) {
				w := env.call(http.MethodGet, "/api/timeshift/resolve?station_id=1&target_time="+url.QueryEscape(at), "", "admin")
				var out map[string]any
				_ = json.Unmarshal(w.Body.Bytes(), &out)
				return w.Code, out
			}
			code, first := resolve(clipBase.Format(time.RFC3339Nano))
			if code != http.StatusOK {
				t.Fatalf("first segment: %d %v", code, first)
			}
			code, next := resolve(first["end_time"].(string))
			if !test.continuous {
				if code != http.StatusNotFound {
					t.Errorf("playback inside a real gap: %d %v", code, next)
				}
			} else if offset, _ := next["offset_seconds"].(float64); code != http.StatusOK || next["segment_id"] != float64(second) || offset < 0 || offset > 0.05 {
				t.Errorf("playback stops at the boundary: %d %v", code, next)
			}

			epoch := clipBase.Unix()
			if _, err := env.db.Exec(`INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(1,?,?);
				INSERT INTO metadata_logs(station_id,timestamp_epoch,raw_text,artist,title,timestamp,created_at) VALUES(1,?,'A - B','A','B','x','x')`,
				epoch, epoch+10, epoch+1); err != nil {
				t.Fatal(err)
			}
			wantTitle := map[bool]string{true: "observed", false: "unknown"}[test.continuous]
			if code, later := resolve(clipBase.Add(3 * time.Second).Format(time.RFC3339Nano)); code != http.StatusOK || later["track_status"] != wantTitle {
				t.Errorf("the title after the boundary: %d %v, want %s", code, later, wantTitle)
			}

			for _, format := range []string{"mp3", "copy"} {
				w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, time.Second, 3*time.Second, `"format":"`+format+`"`), "admin")
				if !test.continuous {
					if w.Code != http.StatusBadRequest {
						t.Errorf("%s clip across a real gap: %d %s", format, w.Code, w.Body)
					}
					continue
				}
				if w.Code != http.StatusAccepted {
					t.Errorf("%s clip across the boundary: %d %s", format, w.Code, w.Body)
					continue
				}
				var job map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil {
					t.Fatal(err)
				}
				if err := env.s.processNextExport(context.Background()); err != nil {
					t.Fatal(err)
				}
				var status, message string
				if err := env.db.QueryRow(`SELECT status,COALESCE(error_msg,'') FROM export_jobs WHERE id=?`, job["id"]).Scan(&status, &message); err != nil {
					t.Fatal(err)
				}
				if status != "completed" {
					t.Errorf("%s clip across the boundary: %s %s", format, status, message)
				}
			}
		})
	}
}

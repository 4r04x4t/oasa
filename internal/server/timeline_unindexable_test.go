package server

import (
	"math"
	"net/http"
	"testing"
	"time"
)

// Overlapping segments count once in the timeline's total, duplicates are
// not listed, and recorded files the recorder gave up indexing are listed
// with their reason.
func TestTimelineTotalsOverlapOnceAndListsUnindexable(t *testing.T) {
	s, db := timelineServer(t)
	// A partial overlap of 2 minutes with 00:15–00:20, and a duplicate
	// inside 00:00–00:05.
	if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
		VALUES(5,1,'b.mp3','/nonexistent/b.mp3',?,?,'completed','2026-01-01'),
		(6,1,'c.mp3','/nonexistent/c.mp3',?,?,'duplicate','2026-01-01')`,
		timelineStamp(18*time.Minute), timelineStamp(22*time.Minute), timelineStamp(time.Minute), timelineStamp(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_unindexable_segments(filepath,station_id,start_time,end_time,reason,attempts,size_bytes,mtime_ns,updated_at)
		VALUES('/rec/test/run-1/segment-000000003.flac',1,?,?,'segment media cannot be indexed: invalid duration',6,10,1,'x'),
		('/rec/test/run-1/segment-000000004.flac',1,?,?,'still retrying',2,10,1,'x')`,
		timelineStamp(30*time.Minute), timelineStamp(32*time.Minute), timelineStamp(40*time.Minute), timelineStamp(42*time.Minute)); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"station_id=1", "station_id=1&date=2026-12-09"} {
		code, body := timelineGet(t, s, query)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", query, code, body)
		}
		// 00:00–00:10, 00:12–00:22: 20 minutes, not 22.
		if total := body["total_duration_sec"].(float64); math.Abs(total-20*60) > 0.001 {
			t.Errorf("%s: total %.3f s, want 1200", query, total)
		}
		if n := body["total_segments"].(float64); n != 5 {
			t.Errorf("%s: %v segments listed, want 5 (no duplicate)", query, n)
		}
		list, _ := body["unindexable"].([]any)
		if len(list) != 1 {
			t.Fatalf("%s: unindexable %v", query, body["unindexable"])
		}
		item := list[0].(map[string]any)
		if item["file"] != "run-1/segment-000000003.flac" || item["start_time"] != timelineStamp(30*time.Minute) ||
			item["reason"] != "segment media cannot be indexed: invalid duration" {
			t.Errorf("%s: %v", query, item)
		}
	}
	if _, body := timelineGet(t, s, "station_id=1&date=2026-12-10"); len(body["unindexable"].([]any)) != 0 {
		t.Errorf("another day lists %v", body["unindexable"])
	}
}

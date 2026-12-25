package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestCoverageJoinsFilesAndKeepsGaps(t *testing.T) {
	s, db := timelineServer(t)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(2,'Empty','empty','https://e.example',5,'x')`); err != nil {
		t.Fatal(err)
	}
	get := func(from, to time.Time) (int, map[string]json.RawMessage) {
		q := url.Values{"from": {from.Format(time.RFC3339Nano)}, "to": {to.Format(time.RFC3339Nano)}}
		r := httptest.NewRequest(http.MethodGet, "http://example.test/api/coverage?"+q.Encode(), nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		var out map[string]json.RawMessage
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	ms := func(d time.Duration) int64 { return timelineDay.Add(d).UnixMilli() }
	// The window starts inside the first file and ends inside the last one.
	code, out := get(timelineDay.Add(2*time.Minute), timelineDay.Add(18*time.Minute))
	if code != http.StatusOK {
		t.Fatal(code)
	}
	var list []stationCoverage
	if err := json.Unmarshal(out["stations"], &list); err != nil || len(list) != 2 {
		t.Fatalf("%v %s", err, out["stations"])
	}
	want := [][2]int64{{ms(2 * time.Minute), ms(10 * time.Minute)}, {ms(12 * time.Minute), ms(18 * time.Minute)}}
	if got := list[0].Recorded; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("recorded %v, want %v", got, want)
	}
	if got := list[0].Titles; len(got) != 1 || got[0] != [2]int64{ms(2 * time.Minute), ms(18 * time.Minute)} {
		t.Errorf("titles %v", got)
	}
	if len(list[1].Recorded)+len(list[1].Titles) != 0 || string(out["now"]) == "" {
		t.Errorf("empty station %+v", list[1])
	}
	for _, bad := range [][2]time.Time{{timelineDay, timelineDay}, {timelineDay, timelineDay.Add(49 * time.Hour)}, {timelineDay, timelineDay.Add(-time.Hour)}} {
		if code, _ := get(bad[0], bad[1]); code != http.StatusBadRequest {
			t.Errorf("%v: %d", bad, code)
		}
	}
}

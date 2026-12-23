package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

// searchableTitle stores a track title of station 1 and indexes it.
func searchableTitle(t *testing.T, s *Server, text string, at time.Time) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,?,?,?,'x')`,
		text, at.Format(time.RFC3339), epochSeconds(at)); err != nil {
		t.Fatal(err)
	}
	if err := s.indexTitles(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func searchHits(t *testing.T, s *Server, text string, station int64) []searchHit {
	t.Helper()
	hits, err := searchIndex(context.Background(), s.DB, searchQuery{Text: text, Station: station})
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// A title moved to another station with its recording is found under that
// station at once.
func TestSearchFindsMovedTitlesUnderTheirNewStation(t *testing.T) {
	s := manageServer(t)
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-0.mp3", base)
	searchableTitle(t, s, "Movedtitle", base.Add(time.Minute))
	searchableTitle(t, s, "Stayingtitle", base.Add(time.Hour))
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ranges/reassign", `{"station_id":1,"target_station_id":2,"start":"`+
		base.Format(time.RFC3339)+`","end":"`+base.Add(15*time.Minute).Format(time.RFC3339)+`","move_metadata":true,"password":"`+adminPassword+`"}`)
	if code != http.StatusAccepted {
		t.Fatalf("reassign: %d %v", code, out)
	}
	drainOps(t, s)
	if n := count(t, s, `SELECT count(*) FROM metadata_logs WHERE raw_text='Movedtitle' AND station_id=2`); n != 1 {
		t.Fatal("the title was not moved")
	}
	for _, c := range []struct {
		text    string
		station int64
		want    int
	}{{"Movedtitle", 1, 0}, {"Movedtitle", 2, 1}, {"Stayingtitle", 1, 1}, {"Stayingtitle", 2, 0}} {
		if hits := searchHits(t, s, c.text, c.station); len(hits) != c.want {
			t.Errorf("%s in station %d: %d hits, want %d", c.text, c.station, len(hits), c.want)
		}
	}
}

// The cleanup repairs the entries of titles that an earlier version moved
// without telling the search index.
func TestSearchCleanupCorrectsTheStationOfMovedTitles(t *testing.T) {
	s := manageServer(t)
	searchableTitle(t, s, "Movedearlier", time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC))
	if _, err := s.DB.Exec(`UPDATE metadata_logs SET station_id=2`); err != nil {
		t.Fatal(err)
	}
	if err := s.cleanupSearchIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	if old, moved := len(searchHits(t, s, "Movedearlier", 1)), len(searchHits(t, s, "Movedearlier", 2)); old != 0 || moved != 1 {
		t.Errorf("hits under the old station: %d, under the new one: %d; want 0 and 1", old, moved)
	}
}

// Titles of a deleted station or a deleted range leave the search at once,
// not with the hourly cleanup.
func TestSearchForgetsDeletedTitlesAtOnce(t *testing.T) {
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for name, request := range map[string][2]string{
		"station": {"/api/stations/1/delete", `{"confirm_slug":"radio","password":"` + adminPassword + `"}`},
		"range": {"/api/manage/ranges/delete", `{"station_id":1,"start":"` + base.Format(time.RFC3339) + `","end":"` +
			base.Add(15*time.Minute).Format(time.RFC3339) + `","include_metadata":true,"password":"` + adminPassword + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := manageServer(t)
			searchableTitle(t, s, "Goneforever", base)
			if code, out := epgCall(t, s, "admin", http.MethodPost, request[0], request[1]); code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			drainOps(t, s)
			if n := count(t, s, `SELECT count(*) FROM metadata_logs`); n != 0 {
				t.Fatal("the title was not deleted")
			}
			for _, hit := range searchHits(t, s, "Goneforever", 0) {
				t.Errorf("hit of a deleted title: %q, station %d %q, %s", hit.Snippet, hit.StationID, hit.StationName, hit.TimelineURL)
			}
		})
	}
}

// searchPlan notes the plan of the full-text query that searchIndex runs.
type searchPlan struct {
	*sql.DB
	steps []string
}

func (p *searchPlan) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := p.DB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			return nil, err
		}
		p.steps = append(p.steps, step)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return p.DB.QueryContext(ctx, query, args...)
}

// The full-text match must run once, as the outermost loop. When SQLite starts
// from the station or from the times, it runs once for every indexed entry of
// the station, which takes minutes. The full-text table depends on the build
// (sqlite_fts5 tag), so the gate runs this with both.
func TestSearchMatchesTheTextOnce(t *testing.T) {
	s := manageServer(t)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	searchableTitle(t, s, "Plannedtitle", at)
	backend, err := searchBackend(context.Background(), s.DB)
	if err != nil {
		t.Fatal(err)
	}
	for name, query := range map[string]searchQuery{
		"all":                      {},
		"from":                     {From: at.Add(-time.Hour)},
		"to":                       {To: at.Add(time.Hour)},
		"from and to":              {From: at.Add(-time.Hour), To: at.Add(time.Hour)},
		"station":                  {Station: 1},
		"station with from":        {Station: 1, From: at.Add(-time.Hour)},
		"station with to":          {Station: 1, To: at.Add(time.Hour)},
		"station with from and to": {Station: 1, From: at.Add(-time.Hour), To: at.Add(time.Hour)},
	} {
		query.Text = "plannedtitle"
		plan := &searchPlan{DB: s.DB}
		hits, err := searchIndex(context.Background(), plan, query)
		if err != nil || len(hits) != 1 {
			t.Fatalf("%s: %d hits, %v", name, len(hits), err)
		}
		if len(plan.steps) == 0 || !strings.HasPrefix(plan.steps[0], "SCAN "+backend) {
			t.Errorf("%s: the text match is not the outermost loop: %s", name, strings.Join(plan.steps, " | "))
		}
	}
}

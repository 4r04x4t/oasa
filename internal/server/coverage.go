package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// GET /api/coverage?from=&to= says for every station when audio was recorded
// and when titles were received in a window of at most two days: the day bars
// of the station list. Times are milliseconds since 1970.

const (
	maxCoverage = 48 * time.Hour
	// Pauses up to these lengths are not shown in a day bar.
	coverageJoin      = 2 * time.Second
	coverageTitleJoin = time.Minute
	// longestSegment is how long before the window a segment that reaches into
	// it can have started.
	longestSegment = 2 * time.Hour
)

type stationCoverage struct {
	StationID int64      `json:"station_id"`
	Recorded  [][2]int64 `json:"recorded"`
	Titles    [][2]int64 `json:"titles"`
}

// joinRange appends [start, end), cut to the window, to list in time order, or
// extends its last range when the pause between them is at most join.
func joinRange(list [][2]int64, start, end, from, to time.Time, join time.Duration) [][2]int64 {
	if start.Before(from) {
		start = from
	}
	if end.After(to) {
		end = to
	}
	if !end.After(start) {
		return list
	}
	a, b := start.UnixMilli(), end.UnixMilli()
	if n := len(list); n > 0 && a-list[n-1][1] <= join.Milliseconds() {
		list[n-1][1] = max(list[n-1][1], b)
		return list
	}
	return append(list, [2]int64{a, b})
}

func (s *Server) stationCoverage(ctx context.Context, id int64, from, to time.Time) (stationCoverage, error) {
	c := stationCoverage{StationID: id, Recorded: [][2]int64{}, Titles: [][2]int64{}}
	segments, err := archive.SegmentsBetween(ctx, s.DB, id, from.Add(-longestSegment), to)
	if err != nil {
		return c, err
	}
	for _, segment := range segments {
		c.Recorded = joinRange(c.Recorded, segment.Start, segment.End, from, to, coverageJoin)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT start_epoch,end_epoch FROM go_metadata_coverage
		WHERE station_id=? AND end_epoch>? AND start_epoch<? ORDER BY start_epoch,id`, id, epochSeconds(from), epochSeconds(to))
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var start, end float64
		if err := rows.Scan(&start, &end); err != nil {
			return c, err
		}
		c.Titles = joinRange(c.Titles, epochTime(start), epochTime(end), from, to, coverageTitleJoin)
	}
	return c, rows.Err()
}

func (s *Server) coverage(w http.ResponseWriter, r *http.Request) {
	from, err1 := time.Parse(time.RFC3339Nano, r.URL.Query().Get("from"))
	to, err2 := time.Parse(time.RFC3339Nano, r.URL.Query().Get("to"))
	if err1 != nil || err2 != nil || !to.After(from) || to.Sub(from) > maxCoverage {
		failure(w, http.StatusBadRequest, "Invalid time range")
		return
	}
	list, err := s.allCoverage(r.Context(), from, to)
	if err != nil {
		if r.Context().Err() == nil {
			log.Printf("coverage: %v", err)
		}
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"from": from.UnixMilli(), "to": to.UnixMilli(), "now": s.clock().UnixMilli(), "stations": list})
}

func (s *Server) allCoverage(ctx context.Context, from, to time.Time) ([]stationCoverage, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM stations ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	list := make([]stationCoverage, 0, len(ids))
	for _, id := range ids {
		c, err := s.stationCoverage(ctx, id, from, to)
		if err != nil {
			return nil, err
		}
		list = append(list, c)
	}
	return list, nil
}

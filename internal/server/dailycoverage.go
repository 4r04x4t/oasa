package server

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
)

type dailyCoverageFile struct {
	id, part, kind, name, sha, md5, status, item, duplicate string
	size                                                    int64
	sameMD5                                                 bool
}

type dailyCoverageDay struct {
	segments map[int64][]timeRange
}

// dailyCoverageChecker caches a few days during cap planning. A new checker
// must be made inside the removal transaction for the final recheck.
type dailyCoverageChecker struct {
	q            rowQuerier
	station      int64
	enabled      bool
	upload       bool
	prefix       string
	destinations []string
	valid        bool
	days         map[string]dailyCoverageDay
	order        []string
}

func newDailyCoverageChecker(ctx context.Context, q rowQuerier, station int64) (*dailyCoverageChecker, error) {
	c := &dailyCoverageChecker{q: q, station: station, valid: true, days: make(map[string]dailyCoverageDay)}
	var destinations string
	err := q.QueryRowContext(ctx, `SELECT enabled,upload,item_prefix,destinations FROM go_daily_archive_rules WHERE station_id=?`, station).
		Scan(&c.enabled, &c.upload, &c.prefix, &destinations)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	for _, name := range strings.Split(destinations, ",") {
		name = strings.TrimSpace(name)
		if name != "" && !validDestinationName(name) {
			c.valid = false
		}
	}
	c.destinations = parseDestinationList(destinations)
	if c.enabled && ((!c.upload && len(c.destinations) == 0) || (c.upload && !itemPrefix.MatchString(c.prefix))) {
		c.valid = false
	}
	return c, nil
}

func (c *dailyCoverageChecker) covers(ctx context.Context, candidate retentionCandidate) (bool, error) {
	if !c.enabled {
		return true, nil
	}
	if !c.valid || !candidate.end.After(candidate.start) {
		return false, nil
	}
	day := time.Date(candidate.start.UTC().Year(), candidate.start.UTC().Month(), candidate.start.UTC().Day(), 0, 0, 0, 0, time.UTC)
	for ; day.Before(candidate.end); day = day.AddDate(0, 0, 1) {
		coverage, err := c.day(ctx, day)
		if err != nil {
			return false, err
		}
		start, end := maxTime(candidate.start, day), minTime(candidate.end, day.AddDate(0, 0, 1))
		cursor := start
		for _, span := range coverage.segments[candidate.id] {
			if !span.end.After(cursor) {
				continue
			}
			if span.start.After(cursor) {
				break
			}
			cursor = span.end
			if !cursor.Before(end) {
				break
			}
		}
		if cursor.Before(end) {
			return false, nil
		}
	}
	return true, nil
}

func (c *dailyCoverageChecker) day(ctx context.Context, day time.Time) (dailyCoverageDay, error) {
	key := day.Format(dayLayout)
	if cached, ok := c.days[key]; ok {
		return cached, nil
	}
	coverage, err := c.loadDay(ctx, day)
	if err != nil {
		return dailyCoverageDay{}, err
	}
	if len(c.order) == 4 {
		delete(c.days, c.order[0])
		c.order = c.order[1:]
	}
	c.days[key] = coverage
	c.order = append(c.order, key)
	return coverage, nil
}

func (c *dailyCoverageChecker) loadDay(ctx context.Context, day time.Time) (dailyCoverageDay, error) {
	out := dailyCoverageDay{segments: make(map[int64][]timeRange)}
	key := day.Format(dayLayout)
	var status string
	err := c.q.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, c.station, key).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if status != "verified" && status != "updating" {
		return out, nil
	}
	rows, err := c.q.QueryContext(ctx, `SELECT f.id,f.part,f.kind,f.filename,f.sha256,f.md5,f.size_bytes,f.status,f.item_id,f.duplicate_of,f.duplicate_md5
		FROM go_daily_archive_files f WHERE f.station_id=? AND f.day=? AND NOT EXISTS
		(SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day
		AND n.filename=f.filename AND n.revision>f.revision)`, c.station, key)
	if err != nil {
		return out, err
	}
	var files []dailyCoverageFile
	for rows.Next() {
		var f dailyCoverageFile
		if err := rows.Scan(&f.id, &f.part, &f.kind, &f.name, &f.sha, &f.md5, &f.size, &f.status, &f.item, &f.duplicate, &f.sameMD5); err != nil {
			return out, errors.Join(err, rows.Close())
		}
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	if len(files) == 0 {
		return out, nil
	}
	copies := make(map[string]map[string]bool)
	rows, err = c.q.QueryContext(ctx, `SELECT source_id,destination,sha256,size_bytes FROM go_destination_uploads
		WHERE source_kind='daily' AND station_id=? AND day=? AND status='verified' AND verify_grade IN ('checksum','download')`, c.station, key)
	if err != nil {
		return out, err
	}
	byID := make(map[string]dailyCoverageFile, len(files))
	for _, f := range files {
		byID[f.id] = f
	}
	for rows.Next() {
		var id, dest, sha string
		var size int64
		if err := rows.Scan(&id, &dest, &sha, &size); err != nil {
			return out, errors.Join(err, rows.Close())
		}
		f, ok := byID[id]
		if ok && f.sha != "" && f.sha == sha && f.size > 0 && f.size == size {
			if copies[id] == nil {
				copies[id] = make(map[string]bool)
			}
			copies[id][dest] = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return out, err
	}
	audio := make(map[string]dailyCoverageFile)
	for _, f := range files {
		if f.sha == "" || f.size <= 0 {
			return out, nil
		}
		switch f.status {
		case "verified", "local", "removed", "skipped_duplicate":
		default:
			return out, nil
		}
		if c.upload {
			expectedItem := c.prefix + "-" + strings.ReplaceAll(key, "-", "")
			if f.item != expectedItem || f.md5 == "" ||
				(f.status != "verified" && !(f.status == "skipped_duplicate" && f.sameMD5 && f.duplicate != "")) {
				return out, nil
			}
		}
		for _, dest := range c.destinations {
			if !copies[f.id][dest] {
				return out, nil
			}
		}
		if f.kind == "audio" {
			audio[f.part+"\x00"+f.name] = f
		}
	}
	parts, err := loadParts(ctx, c.q, c.station, key)
	if err != nil {
		return out, err
	}
	for _, p := range parts {
		f, ok := audio[p.Name+"\x00"+p.Layout.File]
		if !ok || p.Status != "verified" || p.Layout.V != 1 || p.Proof == "" ||
			p.Proof != layoutProofV1(p.LayoutData, renderedLayoutEvidence{fileID: f.id, sha256: f.sha, size: f.size}) ||
			!p.Window.start.Equal(p.Layout.Window[0]) || !p.Window.end.Equal(p.Layout.Window[1]) ||
			p.Window.start.Before(day) || p.Window.end.After(day.AddDate(0, 0, 1)) || !p.Window.end.After(p.Window.start) {
			continue
		}
		valid := true
		for _, span := range p.Layout.Spans {
			if span.Segment <= 0 || !span.End.After(span.Start) || span.Start.Before(p.Window.start) || span.End.After(p.Window.end) {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		for _, span := range p.Layout.Spans {
			out.segments[span.Segment] = append(out.segments[span.Segment], timeRange{span.Start, span.End})
		}
	}
	for id := range out.segments {
		sort.Slice(out.segments[id], func(i, j int) bool { return out.segments[id][i].start.Before(out.segments[id][j].start) })
	}
	return out, nil
}

package server

// The time zone database is built into the program: minimal containers
// (distroless, scratch, some slim images) have no /usr/share/zoneinfo, and
// time.LoadLocation would then fail for every zone but UTC. The system
// database is still preferred when it exists. Both binaries import this
// package, so both get it.
import _ "time/tzdata"

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

// A station's time zone only changes how times are shown and how typed
// times are read. Storage, API timestamps, the timeline day filter and daily
// archive days stay UTC.

var timeZoneName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

// zoneCache holds loaded zones by name: time.LoadLocation reads a file on
// every call.
var zoneCache sync.Map

// zoneWarnings remembers stored names that failed to load, so the log line
// is written once per name.
var zoneWarnings sync.Map

var (
	errUnknownTimeZone      = errors.New("unknown time zone")
	errNonexistentLocalTime = errors.New("the local time does not exist in the station's time zone")
)

// ambiguousTimeError is returned for a local time that occurs twice (when
// the clocks go back); both instants are given so the user can pick one.
type ambiguousTimeError struct{ Earlier, Later time.Time }

func (e *ambiguousTimeError) Error() string {
	return fmt.Sprintf("the local time is ambiguous: %s or %s", e.Earlier.Format(time.RFC3339), e.Later.Format(time.RFC3339))
}

// invalidTimeZone is the API error for a zone name that cannot be loaded.
const invalidTimeZone = "Unknown time zone; use an IANA name such as Europe/Budapest"

// parseTimeZone checks an IANA zone name; "" means UTC. "Local" (the
// server's own zone) is refused, because it would differ between machines.
func parseTimeZone(name string) (string, *time.Location, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "UTC" {
		return "UTC", time.UTC, nil
	}
	if len(name) > 64 || name == "Local" || !timeZoneName.MatchString(name) {
		return "", nil, errUnknownTimeZone
	}
	if cached, ok := zoneCache.Load(name); ok {
		return name, cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return "", nil, errUnknownTimeZone
	}
	zoneCache.Store(name, loc)
	return name, loc, nil
}

// loadStationZone reads a station's zone. A missing row or an empty value means UTC; a
// stored name that no longer loads (e.g. after a tzdata change) falls back to
// UTC with a log line, so replies and archiving never fail because of it.
// Only real database errors are returned.
func loadStationZone(ctx context.Context, q rowQuerier, station int64) (string, *time.Location, error) {
	var stored string
	err := q.QueryRowContext(ctx, `SELECT timezone FROM go_station_options WHERE station_id=?`, station).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "UTC", time.UTC, nil
	}
	if err != nil {
		return "", nil, err
	}
	name, loc, err := parseTimeZone(stored)
	if err != nil {
		if _, seen := zoneWarnings.LoadOrStore(stored, true); !seen {
			log.Printf("station %d: stored time zone %q cannot be loaded; using UTC", station, stored)
		}
		return "UTC", time.UTC, nil
	}
	return name, loc, nil
}

// parseStationTime reads a time typed by a user: RFC3339 with Z or an offset
// is absolute; an offset-less wall time is resolved in loc. A wall time that
// does not exist or occurs twice because of a clock change is an error.
func parseStationTime(value string, loc *time.Location) (time.Time, error) {
	parsed, local, ok := telegram.ParseTimeArgument(value)
	if !ok {
		return time.Time{}, errors.New("invalid time")
	}
	if !local {
		return parsed.UTC(), nil
	}
	return resolveWallTime(parsed, loc)
}

// resolveWallTime converts a wall clock (given as the same clock in UTC) to
// an instant in loc. The candidates are the guess minus the zone offset a
// day before, at, and a day after the guess; those whose wall clock in loc
// equals the input are the solutions. None means the time was skipped by a
// clock change; two mean it occurred twice. Go's time.Date picks one side
// of a transition without guarantee, so it is not used. Two transitions
// within 48 hours (historically very rare) could be missed. The browser
// (web/time.js) uses the same algorithm.
func resolveWallTime(wall time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil || loc == time.UTC {
		return wall.UTC(), nil
	}
	offset := func(at time.Time) time.Duration {
		_, seconds := at.In(loc).Zone()
		return time.Duration(seconds) * time.Second
	}
	var found []time.Time
	for _, probe := range []time.Time{wall.Add(-24 * time.Hour), wall, wall.Add(24 * time.Hour)} {
		candidate := wall.Add(-offset(probe))
		if !sameWallClock(candidate.In(loc), wall) {
			continue
		}
		duplicate := false
		for _, existing := range found {
			if existing.Equal(candidate) {
				duplicate = true
			}
		}
		if !duplicate {
			found = append(found, candidate.UTC())
		}
	}
	switch len(found) {
	case 0:
		return time.Time{}, errNonexistentLocalTime
	case 1:
		return found[0], nil
	}
	earlier, later := found[0], found[len(found)-1]
	for _, candidate := range found {
		if candidate.Before(earlier) {
			earlier = candidate
		}
		if candidate.After(later) {
			later = candidate
		}
	}
	return time.Time{}, &ambiguousTimeError{Earlier: earlier, Later: later}
}

func sameWallClock(at, wall time.Time) bool {
	y1, m1, d1 := at.Date()
	y2, m2, d2 := wall.Date()
	return y1 == y2 && m1 == m2 && d1 == d2 && at.Hour() == wall.Hour() && at.Minute() == wall.Minute() &&
		at.Second() == wall.Second() && at.Nanosecond() == wall.Nanosecond()
}

// offsetLabel writes a zone offset as "UTC+01:00": numeric offsets read the
// same everywhere, unlike abbreviations.
func offsetLabel(at time.Time) string {
	return "UTC" + at.Format("-07:00")
}

func isUTC(loc *time.Location) bool {
	return loc == nil || loc == time.UTC || loc.String() == "UTC"
}

func clockLayout(seconds bool) string {
	if seconds {
		return "15:04:05"
	}
	return "15:04"
}

// stationStamp shows an instant in station time with its offset, and in UTC:
// "2026-03-01 14:00:05 UTC+01:00 (13:00:05 UTC)". The UTC part repeats the
// date when it differs. For a UTC station: "2026-03-01 13:00:05 UTC".
func stationStamp(at time.Time, loc *time.Location, seconds bool) string {
	layout := clockLayout(seconds)
	utc := at.UTC()
	if isUTC(loc) {
		return utc.Format("2006-01-02 "+layout) + " UTC"
	}
	local := at.In(loc)
	utcPart := utc.Format(layout)
	if utc.Format("2006-01-02") != local.Format("2006-01-02") {
		utcPart = utc.Format("2006-01-02 " + layout)
	}
	return local.Format("2006-01-02 "+layout) + " " + offsetLabel(local) + " (" + utcPart + " UTC)"
}

// stationRange shows a time range in station time and UTC. The end date is
// shown only when it differs from the start date; when the offset changes
// within the range (a clock change), each local time carries its own.
func stationRange(start, end time.Time, loc *time.Location, seconds bool) string {
	layout := clockLayout(seconds)
	part := func(from, to time.Time) string {
		if from.Format("2006-01-02") == to.Format("2006-01-02") {
			return to.Format(layout)
		}
		return to.Format("2006-01-02 " + layout)
	}
	us, ue := start.UTC(), end.UTC()
	if isUTC(loc) {
		return us.Format("2006-01-02 "+layout) + " – " + part(us, ue) + " UTC"
	}
	ls, le := start.In(loc), end.In(loc)
	var local string
	if offsetLabel(ls) == offsetLabel(le) {
		local = ls.Format("2006-01-02 "+layout) + " – " + part(ls, le) + " " + offsetLabel(le)
	} else {
		local = ls.Format("2006-01-02 "+layout) + " " + offsetLabel(ls) + " – " + part(ls, le) + " " + offsetLabel(le)
	}
	utcStart := us.Format(layout)
	if us.Format("2006-01-02") != ls.Format("2006-01-02") {
		utcStart = us.Format("2006-01-02 " + layout)
	}
	return local + " (" + utcStart + " – " + part(us, ue) + " UTC)"
}

// dayClock is a station-time clock with its offset for the daily notes,
// "01:00:01+01:00", marked " +1d" or " -1d" when the station's calendar date
// differs from the UTC day.
func dayClock(at time.Time, loc *time.Location, utcDay time.Time) string {
	return dayClockLayout(at, loc, utcDay, "15:04:05-07:00")
}

// dayClockShort is dayClock without seconds, "01:00+01:00", for Archive.org
// descriptions.
func dayClockShort(at time.Time, loc *time.Location, utcDay time.Time) string {
	return dayClockLayout(at, loc, utcDay, "15:04-07:00")
}

func dayClockLayout(at time.Time, loc *time.Location, utcDay time.Time, layout string) string {
	local := at.In(loc)
	text := local.Format(layout)
	ly, lm, ld := local.Date()
	uy, um, ud := utcDay.UTC().Date()
	localDate := time.Date(ly, lm, ld, 0, 0, 0, 0, time.UTC)
	dayDate := time.Date(uy, um, ud, 0, 0, 0, 0, time.UTC)
	switch {
	case localDate.After(dayDate):
		text += " +1d"
	case localDate.Before(dayDate):
		text += " -1d"
	}
	return text
}

// displayZoneName is the zone shown for a stored value: empty is UTC, and a
// name that no longer loads is shown as UTC, as it is used.
func displayZoneName(stored string) string {
	name, _, err := parseTimeZone(stored)
	if err != nil {
		return "UTC"
	}
	return name
}

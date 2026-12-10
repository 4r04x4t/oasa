package server

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	_, loc, err := parseTimeZone(name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return loc
}

func TestParseTimeZone(t *testing.T) {
	for value, want := range map[string]string{"": "UTC", "UTC": "UTC", " Europe/Budapest ": "Europe/Budapest",
		"America/Argentina/Buenos_Aires": "America/Argentina/Buenos_Aires", "Etc/GMT+5": "Etc/GMT+5", "Asia/Kolkata": "Asia/Kolkata"} {
		name, loc, err := parseTimeZone(value)
		if err != nil || name != want || loc == nil {
			t.Errorf("%q => %q %v %v", value, name, loc, err)
		}
	}
	for _, value := range []string{"Local", "Europe/Nowhere", "../etc/passwd", "/etc/localtime", "europe budapest",
		"A" + strings.Repeat("b", 64), "Europe//Budapest", "Europe/Budapest/", "Mars/Olympus"} {
		if _, _, err := parseTimeZone(value); !errors.Is(err, errUnknownTimeZone) {
			t.Errorf("accepted %q: %v", value, err)
		}
	}
}

func TestParseStationTime(t *testing.T) {
	budapest := mustZone(t, "Europe/Budapest")
	utc := func(value string) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	for _, test := range []struct {
		value string
		loc   *time.Location
		want  string
	}{
		{"2026-03-01T14:00", budapest, "2026-03-01T13:00:00Z"},
		{"2026-03-01T14:00:00.250", budapest, "2026-03-01T13:00:00.25Z"},
		{"2026-07-01T14:00", budapest, "2026-07-01T12:00:00Z"},
		{"2026-03-01T14:00:00Z", budapest, "2026-03-01T14:00:00Z"},
		{"2026-03-01T15:00:00+02:00", budapest, "2026-03-01T13:00:00Z"},
		{"2026-10-25T02:30:00+01:00", budapest, "2026-10-25T01:30:00Z"},
		{"2026-03-01T14:00", mustZone(t, "America/St_Johns"), "2026-03-01T17:30:00Z"},
		{"2026-03-02T05:00", mustZone(t, "Pacific/Kiritimati"), "2026-03-01T15:00:00Z"},
		{"2026-03-29T02:30", time.UTC, "2026-03-29T02:30:00Z"},
		{"2026-10-04T03:15", mustZone(t, "Australia/Lord_Howe"), "2026-10-03T16:15:00Z"},
	} {
		got, err := parseStationTime(test.value, test.loc)
		if err != nil || !got.Equal(utc(test.want)) {
			t.Errorf("%q in %v => %v %v, want %s", test.value, test.loc, got, err, test.want)
		}
	}
	if _, err := parseStationTime("2026-03-29T02:30", budapest); !errors.Is(err, errNonexistentLocalTime) {
		t.Errorf("spring-forward gap: %v", err)
	}
	if _, err := parseStationTime("2026-10-04T02:15", mustZone(t, "Australia/Lord_Howe")); !errors.Is(err, errNonexistentLocalTime) {
		t.Errorf("30-minute gap: %v", err)
	}
	_, err := parseStationTime("2026-10-25T02:30", budapest)
	var ambiguous *ambiguousTimeError
	if !errors.As(err, &ambiguous) || !ambiguous.Earlier.Equal(utc("2026-10-25T00:30:00Z")) || !ambiguous.Later.Equal(utc("2026-10-25T01:30:00Z")) {
		t.Errorf("fall-back overlap: %v", err)
	}
	if _, err := parseStationTime("2026-03-01", budapest); err == nil {
		t.Error("a date alone was accepted")
	}
}

func TestStationStamps(t *testing.T) {
	budapest := mustZone(t, "Europe/Budapest")
	at := time.Date(2026, 3, 1, 13, 0, 5, 0, time.UTC)
	for _, test := range []struct{ got, want string }{
		{stationStamp(at, time.UTC, true), "2026-03-01 13:00:05 UTC"},
		{stationStamp(at, budapest, true), "2026-03-01 14:00:05 UTC+01:00 (13:00:05 UTC)"},
		{stationStamp(at, budapest, false), "2026-03-01 14:00 UTC+01:00 (13:00 UTC)"},
		{stationStamp(time.Date(2026, 7, 1, 13, 0, 5, 0, time.UTC), budapest, true), "2026-07-01 15:00:05 UTC+02:00 (13:00:05 UTC)"},
		{stationStamp(time.Date(2026, 2, 28, 23, 30, 0, 0, time.UTC), budapest, true), "2026-03-01 00:30:00 UTC+01:00 (2026-02-28 23:30:00 UTC)"},
		{stationStamp(at, mustZone(t, "America/St_Johns"), false), "2026-03-01 09:30 UTC-03:30 (13:00 UTC)"},
		{stationRange(at, at.Add(5*time.Minute), time.UTC, true), "2026-03-01 13:00:05 – 13:05:05 UTC"},
		{stationRange(at, at.Add(12*time.Hour), time.UTC, true), "2026-03-01 13:00:05 – 2026-03-02 01:00:05 UTC"},
		{stationRange(at, at.Add(5*time.Minute), budapest, true), "2026-03-01 14:00:05 – 14:05:05 UTC+01:00 (13:00:05 – 13:05:05 UTC)"},
		{stationRange(time.Date(2026, 10, 25, 0, 58, 0, 0, time.UTC), time.Date(2026, 10, 25, 1, 3, 0, 0, time.UTC), budapest, true),
			"2026-10-25 02:58:00 UTC+02:00 – 02:03:00 UTC+01:00 (00:58:00 – 01:03:00 UTC)"},
		{offsetLabel(at.In(mustZone(t, "Pacific/Kiritimati"))), "UTC+14:00"},
		{offsetLabel(at), "UTC+00:00"},
	} {
		if test.got != test.want {
			t.Errorf("got %q, want %q", test.got, test.want)
		}
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		at   time.Time
		loc  *time.Location
		want string
	}{
		{day.Add(time.Second), budapest, "01:00:01+01:00"},
		{day.Add(23*time.Hour + 30*time.Minute), budapest, "00:30:00+01:00 +1d"},
		{day.Add(2 * time.Hour), mustZone(t, "America/New_York"), "21:00:00-05:00 -1d"},
		{day, time.UTC, "00:00:00+00:00"},
	} {
		if got := dayClock(test.at, test.loc, day); got != test.want {
			t.Errorf("dayClock(%v) = %q, want %q", test.at, got, test.want)
		}
	}
}

func TestStationZoneStorage(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES
		(1,'Main','main','https://radio.example','x'),(2,'Main (AAC)','main-aac','https://radio.example/aac','x'),
		(3,'Other','other','https://radio.example/o','x');
		INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(2,1,'AAC')`); err != nil {
		t.Fatal(err)
	}
	zoneOf := func(id int64) string {
		t.Helper()
		name, _, err := loadStationZone(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	if zoneOf(1) != "UTC" {
		t.Fatal("a missing row must mean UTC")
	}
	now := time.Now()
	if err := setStationTimeZone(ctx, db, 1, "Europe/Budapest", now); err != nil {
		t.Fatal(err)
	}
	if zoneOf(1) != "Europe/Budapest" || zoneOf(2) != "Europe/Budapest" || zoneOf(3) != "UTC" {
		t.Fatalf("zones: %s %s %s", zoneOf(1), zoneOf(2), zoneOf(3))
	}
	if err := setStationTimeZone(ctx, db, 1, "Nowhere/Town", now); !errors.Is(err, errUnknownTimeZone) {
		t.Fatalf("invalid zone stored: %v", err)
	}
	if err := setStationTimeZone(ctx, db, 1, "UTC", now); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := db.QueryRow(`SELECT count(*) FROM go_station_options WHERE timezone<>''`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("UTC must clear the zone of the station and its streams: %d %v", stored, err)
	}
	// The User-Agent column of the same row is left alone.
	if err := setStationUserAgent(ctx, db, 3, "VLC/3.0", now); err != nil {
		t.Fatal(err)
	}
	if err := setStationTimeZone(ctx, db, 3, "Asia/Tokyo", now); err != nil {
		t.Fatal(err)
	}
	if ua, _ := storedUserAgent(t, db, 3); ua != "VLC/3.0" || zoneOf(3) != "Asia/Tokyo" {
		t.Fatalf("columns mixed up: %q %q", ua, zoneOf(3))
	}
	// A stored name that no longer loads falls back to UTC without an error.
	if _, err := db.Exec(`UPDATE go_station_options SET timezone='Mars/Olympus' WHERE station_id=3`); err != nil {
		t.Fatal(err)
	}
	if zoneOf(3) != "UTC" {
		t.Fatal("unloadable stored zone did not fall back to UTC")
	}
	if _, err := db.Exec(`DELETE FROM stations WHERE id=3`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM go_station_options WHERE station_id=3`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("station delete did not cascade: %d %v", stored, err)
	}
}

// The binaries must carry the time zone database; minimal containers have
// none.
func TestEmbeddedTZData(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go is not in PATH")
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("source location unknown")
	}
	root := filepath.Join(filepath.Dir(file), "..", "..")
	for _, pkg := range []string{"./cmd/oasa", "./cmd/oasa-frontend"} {
		command := exec.Command(goTool, "list", "-deps", pkg)
		command.Dir = root
		out, err := command.Output()
		if err != nil {
			t.Fatalf("go list %s: %v", pkg, err)
		}
		if !strings.Contains("\n"+string(out), "\ntime/tzdata\n") {
			t.Fatalf("%s does not embed time/tzdata", pkg)
		}
	}
}

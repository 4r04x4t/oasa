package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// goldenDay is a day of a UTC station without a location. Its notes and
// description must stay byte-identical across releases, so already
// published Archive.org items are not rewritten; the golden files were
// produced by the release before station time zones.
func goldenDay() dayInfo {
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	segment := archive.Segment{ID: 1, Start: day, End: day.Add(6 * time.Second)}
	later := archive.Segment{ID: 2, Start: day.Add(10 * time.Second), End: day.Add(14 * time.Second)}
	return dayInfo{station: "Test <Radio>", about: "A test station", day: "2026-03-01", format: "original", ext: ".mp3",
		source: "mp3 128 kbit/s, copy", notesName: "test-20260301-notes.txt", start: day,
		spans: []archive.Span{{Segment: segment, Length: 6 * time.Second}, {Segment: later, Length: 4 * time.Second}},
		gaps:  []archive.Gap{{Start: day.Add(6 * time.Second), End: day.Add(10 * time.Second)}, {Start: day.Add(14 * time.Second), End: day.AddDate(0, 0, 1)}},
		tracks: []dayTrack{{at: day.Add(time.Second), title: "Artist - First <song>"}, {at: day.Add(8 * time.Second), title: "During the gap"},
			{at: day.Add(11 * time.Second), title: "Artist - Second"}},
		recorded: 10 * time.Second, missing: 24*time.Hour - 10*time.Second}
}

func TestDailyNotesUTCAreUnchanged(t *testing.T) {
	d := goldenDay()
	for name, got := range map[string]string{"daily_utc_notes.golden": d.notes(), "daily_utc_description.golden": d.description()} {
		path := filepath.Join("testdata", name)
		if os.Getenv("OASA_UPDATE_GOLDEN") == "1" {
			if err := os.WriteFile(path, []byte(got), 0600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s changed:\n%s\nwant:\n%s", name, got, want)
		}
	}
	// An explicit UTC zone and an empty location change nothing either.
	explicit := goldenDay()
	explicit.zone, explicit.loc = "UTC", time.UTC
	if explicit.notes() != d.notes() || explicit.description() != d.description() {
		t.Error("an explicit UTC zone changed the output")
	}
}

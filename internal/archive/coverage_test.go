package archive

import (
	"reflect"
	"testing"
	"time"
)

func TestCoverage(t *testing.T) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return day.Add(d) }
	seg := func(id int64, from, to time.Duration) Segment {
		return Segment{ID: id, StationID: 1, Start: at(from), End: at(to)}
	}
	minute := time.Minute
	for _, test := range []struct {
		name     string
		segments []Segment
		salvaged map[int64]bool
		start    time.Time
		end      time.Time
		bands    []Band
		gaps     []Gap
	}{
		{"merge within 50 ms", []Segment{seg(1, 0, 5*minute), seg(2, 5*minute+20*time.Millisecond, 10*minute)}, nil,
			at(0), at(10 * minute), []Band{{at(0), at(10 * minute), false}}, nil},
		{"60 ms is a gap", []Segment{seg(1, 0, 5*minute), seg(2, 5*minute+60*time.Millisecond, 10*minute)}, nil,
			at(0), at(10 * minute),
			[]Band{{at(0), at(5 * minute), false}, {at(5*minute + 60*time.Millisecond), at(10 * minute), false}},
			[]Gap{{at(5 * minute), at(5*minute + 60*time.Millisecond)}}},
		{"salvaged splits and overlap is used once",
			[]Segment{seg(1, 0, 12*minute), seg(2, 12*minute, 15*minute), seg(3, 14*minute, 20*minute)}, map[int64]bool{2: true},
			at(0), at(20 * minute),
			[]Band{{at(0), at(12 * minute), false}, {at(12 * minute), at(15 * minute), true}, {at(15 * minute), at(20 * minute), false}}, nil},
		{"segment before the window is clipped", []Segment{seg(1, -2*minute, 3*minute)}, nil,
			at(0), at(10 * minute), []Band{{at(0), at(3 * minute), false}}, []Gap{{at(3 * minute), at(10 * minute)}}},
		{"no segments", nil, nil, at(0), at(24 * time.Hour), nil, []Gap{{at(0), at(24 * time.Hour)}}},
		{"window end inside a segment", []Segment{seg(1, 0, 5*minute), seg(2, 5*minute, 10*minute)}, nil,
			at(0), at(7 * minute), []Band{{at(0), at(7 * minute), false}}, nil},
		{"leading gap", []Segment{seg(1, 2*minute, 5*minute)}, nil,
			at(0), at(5 * minute), []Band{{at(2 * minute), at(5 * minute), false}}, []Gap{{at(0), at(2 * minute)}}},
	} {
		bands, gaps := Coverage(test.segments, test.salvaged, test.start, test.end)
		if !reflect.DeepEqual(bands, test.bands) || !reflect.DeepEqual(gaps, test.gaps) {
			t.Errorf("%s:\nbands %v\nwant  %v\ngaps  %v\nwant  %v", test.name, bands, test.bands, gaps, test.gaps)
		}
	}
}

func TestFractions(t *testing.T) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	bands := []Band{
		{Start: day, End: day.Add(30 * time.Minute)},
		{Start: day.Add(90 * time.Minute), End: day.Add(150 * time.Minute)},
		{Start: day.Add(3 * time.Hour), End: day.Add(4 * time.Hour)},
	}
	got := Fractions(bands, day, time.Hour, 6)
	want := []float64{0.5, 0.5, 0.5, 1, 0, 0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fractions %v, want %v", got, want)
	}
	if Fractions(bands, day, time.Hour, 0) != nil || Fractions(bands, day, 0, 3) != nil {
		t.Fatal("empty requests must return nil")
	}
}

func TestRecordedDuration(t *testing.T) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	bands := []Band{{Start: day, End: day.Add(time.Minute)}, {Start: day.Add(2 * time.Minute), End: day.Add(150 * time.Second), Salvaged: true}}
	if got := RecordedDuration(bands); got != 90*time.Second {
		t.Fatalf("recorded %v", got)
	}
	if RecordedDuration(nil) != 0 {
		t.Fatal("nil bands")
	}
}

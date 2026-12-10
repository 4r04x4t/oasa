package archive

import "time"

// Band is a continuous recorded interval. Salvaged bands come from segments
// recovered from an interrupted run.
type Band struct {
	Start, End time.Time
	Salvaged   bool
}

// Coverage returns what was recorded in [start, end) as bands, and the gaps
// in between, with the same gap rules as the daily archive (DaySpans and its
// 50 ms join tolerance). Neighbouring spans of the same kind that are at
// most joinTolerance apart form one band. segments must be sorted by start,
// as Segments returns them; salvaged maps segment IDs to their salvage flag.
func Coverage(segments []Segment, salvaged map[int64]bool, start, end time.Time) ([]Band, []Gap) {
	spans, gaps := DaySpans(segments, start, end)
	var bands []Band
	for _, span := range spans {
		from := span.Segment.Start.Add(span.Offset)
		to := from.Add(span.Length)
		kind := salvaged[span.Segment.ID]
		if n := len(bands); n > 0 && bands[n-1].Salvaged == kind && from.Sub(bands[n-1].End) <= joinTolerance {
			if to.After(bands[n-1].End) {
				bands[n-1].End = to
			}
			continue
		}
		bands = append(bands, Band{Start: from, End: to, Salvaged: kind})
	}
	return bands, gaps
}

// Fractions returns the covered fraction (0..1) of each of n consecutive
// cells of length step, the first starting at start.
func Fractions(bands []Band, start time.Time, step time.Duration, n int) []float64 {
	if n <= 0 || step <= 0 {
		return nil
	}
	out := make([]float64, n)
	for i := range out {
		cellStart := start.Add(time.Duration(i) * step)
		cellEnd := cellStart.Add(step)
		var covered time.Duration
		for _, band := range bands {
			from, to := band.Start, band.End
			if from.Before(cellStart) {
				from = cellStart
			}
			if to.After(cellEnd) {
				to = cellEnd
			}
			if to.After(from) {
				covered += to.Sub(from)
			}
		}
		out[i] = float64(covered) / float64(step)
		if out[i] > 1 {
			out[i] = 1
		}
	}
	return out
}

// RecordedDuration is the total length of bands.
func RecordedDuration(bands []Band) time.Duration {
	var total time.Duration
	for _, band := range bands {
		if band.End.After(band.Start) {
			total += band.End.Sub(band.Start)
		}
	}
	return total
}

// CoveredDuration is the time covered by segments, counting time covered
// by overlapping segments once. segments must be sorted by start.
func CoveredDuration(segments []Segment) time.Duration {
	var total time.Duration
	var end time.Time
	for _, segment := range segments {
		from := segment.Start
		if from.Before(end) {
			from = end
		}
		if segment.End.After(from) {
			total += segment.End.Sub(from)
			end = segment.End
		}
	}
	return total
}

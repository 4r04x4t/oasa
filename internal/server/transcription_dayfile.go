package server

import (
	"context"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// dayFileLines moves a day's transcript lines to their position in the
// daily archive file, which leaves out the time nothing was recorded: a
// line's new start is the UTC day start plus its position in the file, so
// SRT and VTT cue times (counted from the day start) play in step with the
// file. Lines spoken in unrecorded time are left out, as they are not in
// the file. Without any recording of the day the lines are returned as they
// are (cue times then count wall-clock time from 00:00 UTC).
func (s *Server) dayFileLines(ctx context.Context, station int64, day time.Time, lines []transcribe.TimedLine) ([]transcribe.TimedLine, error) {
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return nil, err
	}
	spans, _ := archive.DaySpans(segments, day, day.AddDate(0, 0, 1))
	return mapToDayFile(dayInfo{spans: spans}, day, lines), nil
}

func mapToDayFile(info dayInfo, day time.Time, lines []transcribe.TimedLine) []transcribe.TimedLine {
	if len(info.spans) == 0 {
		return lines
	}
	out := make([]transcribe.TimedLine, 0, len(lines))
	for _, line := range lines {
		offset := info.offset(line.Start)
		if offset < 0 {
			continue
		}
		moved := line
		moved.Start = day.Add(offset)
		moved.End = moved.Start.Add(line.End.Sub(line.Start))
		out = append(out, moved)
	}
	return out
}

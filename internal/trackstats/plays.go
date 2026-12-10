package trackstats

// Change is one stored metadata change.
type Change struct {
	ID int64
	// At is the observation time in seconds since the epoch.
	At     float64
	Raw    string
	Artist string
	Title  string
}

// Play is one counted play of a track: from the change that started it to
// the next change (or the end given to BuildPlays).
type Play struct {
	Track
	Raw   string
	Start float64
	End   float64
}

// BuildPlays turns changes, ordered by time, into plays. end closes the last
// change (normally the current time). Blank, "no title" and ignored entries
// end the previous track and are not counted. A repeated announcement of the
// same track continues it. Plays shorter than MinLength are dropped, and a
// track interrupted by less than MinLength (flapping, A→B→A) continues
// instead of counting twice.
func (o Options) BuildPlays(changes []Change, end float64) []Play {
	var candidates []Play
	for i, c := range changes {
		stop := end
		if i+1 < len(changes) {
			stop = changes[i+1].At
		}
		if stop < c.At {
			stop = c.At
		}
		track, ok := o.Identify(c.Raw, c.Artist, c.Title)
		if !ok {
			continue
		}
		if n := len(candidates); n > 0 && candidates[n-1].Key == track.Key && candidates[n-1].End == c.At {
			candidates[n-1].End = stop
			continue
		}
		candidates = append(candidates, Play{Track: track, Raw: c.Raw, Start: c.At, End: stop})
	}
	// A track interrupted by less than MinLength continues: the entries in
	// between are all shorter than that and are dropped below.
	minimum := o.MinLength.Seconds()
	var merged []Play
	for _, p := range candidates {
		joined := false
		for k := len(merged) - 1; k >= 0 && p.Start-merged[k].End < minimum; k-- {
			if merged[k].Key == p.Key {
				merged[k].End = p.End
				merged = merged[:k+1]
				joined = true
				break
			}
		}
		if !joined {
			merged = append(merged, p)
		}
	}
	var plays []Play
	for _, p := range merged {
		if p.End-p.Start >= minimum {
			plays = append(plays, p)
		}
	}
	return plays
}

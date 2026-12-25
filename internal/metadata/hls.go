package metadata

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// FetchFunc reads a URL. With rangeEnd > 0 only bytes 0..rangeEnd are
// needed (a Range request); a server that ignores Range may return more, and
// the function stops reading at the limit. It returns the final URL after
// redirects, against which relative playlist entries are resolved.
type FetchFunc func(ctx context.Context, url string, rangeEnd int64) (body []byte, finalURL string, err error)

// Variant is a stream of a master playlist.
type Variant struct {
	URL       string
	Bandwidth int64
}

// MediaPlaylist is a parsed HLS playlist. A master playlist has Variants
// and no segments.
type MediaPlaylist struct {
	Sequence int64
	Target   time.Duration
	Segments []string
	// SegmentTimes contains the programme date/time of each segment, when known.
	SegmentTimes []time.Time
	Ended        bool
	Encrypted    bool
	Variants     []Variant
	// DateRanges are the EXT-X-DATERANGE entries that carry a title
	// (X-TITLE and/or X-ARTIST; both empty when the title is cleared), at
	// most 100.
	DateRanges []DateRange
}

// DateRange is an EXT-X-DATERANGE title.
type DateRange struct {
	ID     string
	Start  time.Time
	Artist string
	Title  string
}

// Errors of the HLS reader.
var (
	ErrNotPlaylist = errors.New("the address is not an HLS playlist")
	ErrEncrypted   = errors.New("encrypted HLS playlists are not supported")
	ErrNoTimedID3  = errors.New("no timed ID3 metadata")
)

const maxPlaylistSegments = 10000

func resolveURI(base *url.URL, ref string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", false
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", false
	}
	return u.String(), true
}

func attribute(list, name string) string {
	for _, part := range splitAttributes(list) {
		key, value, ok := strings.Cut(part, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), name) {
			return strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return ""
}

// hasAttribute reports whether list names the attribute, even with an empty
// value.
func hasAttribute(list, name string) bool {
	for _, part := range splitAttributes(list) {
		if key, _, ok := strings.Cut(part, "="); ok && strings.EqualFold(strings.TrimSpace(key), name) {
			return true
		}
	}
	return false
}

func splitAttributes(list string) []string {
	var parts []string
	inQuote, start := false, 0
	for i, r := range list {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ',' && !inQuote:
			parts = append(parts, list[start:i])
			start = i + 1
		}
	}
	return append(parts, list[start:])
}

// ParsePlaylist reads a master or media playlist. Segment and variant URIs
// are resolved against base and must be http(s).
func ParsePlaylist(base *url.URL, body []byte) (MediaPlaylist, error) {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	text := strings.ReplaceAll(string(body), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "#EXTM3U" {
		return MediaPlaylist{}, ErrNotPlaylist
	}
	var p MediaPlaylist
	pendingVariant := int64(-1)
	segmentNext := false
	var segmentTime time.Time
	var segmentDuration time.Duration
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			bandwidth, _ := strconv.ParseInt(attribute(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"), "BANDWIDTH"), 10, 64)
			pendingVariant = max(bandwidth, 0)
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			seconds, err := strconv.ParseFloat(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"), 64)
			if err == nil && seconds > 0 && seconds < 3600 {
				p.Target = time.Duration(seconds * float64(time.Second))
			}
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			if n, err := strconv.ParseInt(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"), 10, 64); err == nil && n >= 0 {
				p.Sequence = n
			}
		case line == "#EXT-X-DISCONTINUITY":
			segmentTime = time.Time{}
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			segmentTime, _ = time.Parse(time.RFC3339Nano, strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
		case strings.HasPrefix(line, "#EXT-X-DATERANGE:"):
			list := strings.TrimPrefix(line, "#EXT-X-DATERANGE:")
			r := DateRange{ID: attribute(list, "ID"), Artist: DecodeText([]byte(attribute(list, "X-ARTIST"))),
				Title: DecodeText([]byte(attribute(list, "X-TITLE")))}
			if r.Title == "" {
				r.Title = DecodeText([]byte(attribute(list, "X-COM-TITLE")))
			}
			r.Start, _ = time.Parse(time.RFC3339Nano, attribute(list, "START-DATE"))
			// A range whose X-TITLE or X-ARTIST is present but empty clears the
			// title: a "no title" entry that ends the previous track.
			named := r.Artist != "" || r.Title != "" || hasAttribute(list, "X-TITLE") || hasAttribute(list, "X-ARTIST")
			if r.ID != "" && len(r.ID) <= 256 && named && len(p.DateRanges) < 100 {
				p.DateRanges = append(p.DateRanges, r)
			}
		case line == "#EXT-X-ENDLIST":
			p.Ended = true
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			if method := attribute(strings.TrimPrefix(line, "#EXT-X-KEY:"), "METHOD"); !strings.EqualFold(method, "NONE") {
				p.Encrypted = true
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			segmentNext = true
			seconds, _ := strconv.ParseFloat(strings.SplitN(strings.TrimPrefix(line, "#EXTINF:"), ",", 2)[0], 64)
			segmentDuration = 0
			if seconds > 0 && seconds < 3600 {
				segmentDuration = time.Duration(seconds * float64(time.Second))
			}
		case strings.HasPrefix(line, "#"):
		default:
			resolved, ok := resolveURI(base, line)
			switch {
			case pendingVariant >= 0:
				if ok {
					p.Variants = append(p.Variants, Variant{URL: resolved, Bandwidth: pendingVariant})
				}
				pendingVariant = -1
			case segmentNext:
				if !ok {
					return MediaPlaylist{}, errors.New("a playlist entry is not an http or https address")
				}
				if len(p.Segments) < maxPlaylistSegments {
					p.Segments = append(p.Segments, resolved)
					p.SegmentTimes = append(p.SegmentTimes, segmentTime)
				}
				if segmentDuration == 0 {
					segmentTime = time.Time{}
				} else if !segmentTime.IsZero() {
					segmentTime = segmentTime.Add(segmentDuration)
				}
				segmentNext = false
			}
		}
	}
	if len(p.Variants) == 0 && len(p.Segments) == 0 && !p.Ended {
		return p, errors.New("the playlist has no segments")
	}
	return p, nil
}

// HLSTracker reads timed ID3 tags of a live HLS station. For each new
// segment it downloads only the start (64 KiB, or the tag's size up to 256
// KiB), parses a packed-audio ID3 tag or the ID3 stream of an MPEG-TS
// segment, and stores TPE1/TIT2 as track titles when StoreTracks is set.
// OnFrame receives the configured frame's value when it changes.
// A title's time is its segment's EXT-X-PROGRAM-DATE-TIME if that is less than
// 10 minutes old and not in the future. Otherwise, and for OnFrame, it is when
// the segment was first seen (the recording clock).
type HLSTracker struct {
	DB          *sql.DB
	Station     int64
	URL         string
	Fetch       FetchFunc
	StoreTracks bool
	// Frame is "TIT2" or "TXXX:<description>"; "" reports no frame.
	Frame    string
	OnFrame  func(at time.Time, value string) error
	OnStatus func(state string, err error)
	// Observer, when set, stores titles with the change rules instead of
	// Store; OnTrack then receives every title seen.
	Observer *Observer
	OnTrack  func(Track)
	// GiveUp, when positive, ends a connection whose segments declare a timed
	// ID3 stream but have carried no tag within it (see Tracker.GiveUp).
	GiveUp time.Duration
	// minGap is the least time between two requests (1 s).
	minGap      time.Duration
	lastRequest time.Time
	// longWait is the pause after "no timed ID3 metadata" (10 minutes).
	longWait time.Duration
}

func (t *HLSTracker) status(state string, err error) {
	if t.OnStatus != nil {
		t.OnStatus(state, err)
	}
}

// readGuarded is readOnce; a panic fails this connection only.
func (t *HLSTracker) readGuarded(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			LogPanic(t.Station, "HLS title reader", p)
			err = errPanicked
		}
	}()
	return t.readOnce(ctx)
}

// Run reads until ctx ends, reconnecting with backoff (1 s up to 30 s, and
// 10 minutes after a playlist without timed ID3 or an encrypted one).
func (t *HLSTracker) Run(ctx context.Context) {
	defer t.status("stopped", nil)
	if t.minGap <= 0 {
		t.minGap = time.Second
	}
	if t.longWait <= 0 {
		t.longWait = 10 * time.Minute
	}
	backoff := time.Second
	for ctx.Err() == nil {
		t.status("connecting", nil)
		started := time.Now()
		err := t.readGuarded(ctx)
		if ctx.Err() != nil {
			return
		}
		t.status("unavailable", shownError(err))
		wait := backoff
		if errors.Is(err, ErrNoTimedID3) || errors.Is(err, ErrEncrypted) || errors.Is(err, ErrNotPlaylist) {
			wait = t.longWait
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		} else if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// fetch spaces requests at least minGap apart.
func (t *HLSTracker) fetch(ctx context.Context, address string, rangeEnd int64) ([]byte, string, error) {
	if wait := t.minGap - time.Since(t.lastRequest); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "", ctx.Err()
		case <-timer.C:
		}
	}
	t.lastRequest = time.Now()
	return t.Fetch(ctx, address, rangeEnd)
}

func (t *HLSTracker) playlist(ctx context.Context) (MediaPlaylist, string, error) {
	address := t.URL
	for depth := 0; depth < 2; depth++ {
		body, final, err := t.fetch(ctx, address, 0)
		if err != nil {
			return MediaPlaylist{}, "", err
		}
		base, err := url.Parse(final)
		if err != nil {
			return MediaPlaylist{}, "", ErrNotPlaylist
		}
		p, err := ParsePlaylist(base, body)
		if err != nil {
			return p, "", err
		}
		if p.Encrypted {
			return p, "", ErrEncrypted
		}
		if len(p.Variants) == 0 {
			return p, address, nil
		}
		lowest := p.Variants[0]
		for _, v := range p.Variants[1:] {
			if v.Bandwidth < lowest.Bandwidth {
				lowest = v
			}
		}
		address = lowest.URL
	}
	return MediaPlaylist{}, "", ErrNotPlaylist
}

// segmentTags downloads the start of a segment and returns its ID3 frames,
// whether it has a tag, and whether it declares a timed ID3 stream (which may
// carry a tag only in some segments).
func (t *HLSTracker) segmentTags(ctx context.Context, address string) (map[string]string, bool, bool, error) {
	head, _, err := t.fetch(ctx, address, 65535)
	if err != nil {
		return nil, false, false, err
	}
	if len(head) >= 10 && string(head[:3]) == "ID3" {
		frames, size, err := ParseID3(head)
		if errors.Is(err, ErrID3Short) && size <= MaxID3Size {
			if head, _, err = t.fetch(ctx, address, int64(size-1)); err != nil {
				return nil, false, false, err
			}
			frames, _, err = ParseID3(head)
		}
		if err != nil {
			return nil, false, false, nil
		}
		return frames, true, true, nil
	}
	if len(head) >= 188 && bytes.IndexByte(head[:188], 0x47) >= 0 {
		merged := map[string]string{}
		tags, declared := tsID3(head)
		for _, tag := range tags {
			if frames, _, err := ParseID3(tag); err == nil {
				for key, value := range frames {
					merged[key] = value
				}
			}
		}
		return merged, len(tags) > 0, declared, nil
	}
	return nil, false, false, nil
}

func epochOf(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }

func (t *HLSTracker) readOnce(ctx context.Context) error {
	if t.DB == nil || t.Station <= 0 || t.Fetch == nil {
		return errors.New("invalid HLS metadata configuration")
	}
	p, media, err := t.playlist(ctx)
	if err != nil {
		return err
	}
	continuityStart := time.Now().UTC()
	// A database error does not end the connection (see coverageRow). Title
	// coverage is written only by a title writer: a reader that reports a
	// frame without storing titles (the programme guide) leaves it alone.
	var coverage *coverageRow
	if t.StoreTracks {
		coverage = &coverageRow{db: t.DB, station: t.Station, start: continuityStart, observer: t.Observer}
		coverage.begin(ctx)
	}
	t.status("connected", nil)
	// Only the newest segment of the first playlist is read; older ones
	// were played before the tracker started.
	last := p.Sequence + int64(len(p.Segments)) - 2
	// restart is the newest number of a playlist that may have started a new
	// numbering, -1 when there is none.
	restart := int64(-1)
	lastFrame, haveFrame := "", false
	lastTrack := ""
	var lastRangeAt time.Time
	withoutTags, tagSeen, declared := 0, false, false
	seenRanges := map[string]bool{}
	firstPlaylist := true
	for {
		now := time.Now().UTC()
		if t.StoreTracks && t.Observer != nil {
			current := -1
			if firstPlaylist {
				current = currentDateRange(p.DateRanges, now)
			}
			for i, r := range p.DateRanges {
				if seenRanges[r.ID] {
					continue
				}
				if !r.Start.IsZero() && r.Start.After(now) {
					continue
				}
				if len(seenRanges) > 1000 {
					seenRanges = map[string]bool{}
				}
				seenRanges[r.ID] = true
				if firstPlaylist && i != current {
					// Titles of the first playlist that a later one replaced
					// had ended before the tracker started: they are not
					// stamped at the connect time as if they had just played.
					continue
				}
				at := now
				// Never invent old coverage from a stale playlist.
				if !r.Start.IsZero() && !r.Start.After(now) && now.Sub(r.Start) < 10*time.Minute {
					at = r.Start.UTC()
				}
				track, _, err := t.Observer.Observe(ctx, Observation{At: at, Artist: r.Artist, Title: r.Title, Source: SourceHLS})
				if err != nil {
					return errors.New("metadata persistence failed")
				}
				lastRangeAt = at
				if t.OnTrack != nil {
					t.OnTrack(track)
				}
			}
			if len(p.DateRanges) > 0 {
				withoutTags = 0
			}
		}
		firstPlaylist = false
		// A newest number well below the last one read is an encoder that
		// numbers its segments from the start again, or an edge server's
		// outdated copy. Only a new numbering goes on in the next playlists:
		// reading then starts at the newest segment of the first one, as at
		// connect.
		switch newest := p.Sequence + int64(len(p.Segments)) - 1; {
		case newest >= last-max(int64(len(p.Segments)), 3):
			restart = -1
		case restart < 0 || newest < restart:
			restart = newest
		case newest > restart:
			last, restart = restart-1, -1
		}
		for i, segment := range p.Segments {
			sequence := p.Sequence + int64(i)
			if sequence <= last {
				continue
			}
			last = sequence
			frames, tagged, declares, err := t.segmentTags(ctx, segment)
			if err != nil {
				return err
			}
			seen := time.Now().UTC()
			trackAt := seen
			if i < len(p.SegmentTimes) && !p.SegmentTimes[i].IsZero() &&
				!p.SegmentTimes[i].After(seen) && seen.Sub(p.SegmentTimes[i]) < 10*time.Minute {
				trackAt = p.SegmentTimes[i].UTC()
			}
			declared = declared || declares
			if !tagged {
				// A station may send its tag only when the title changes: a
				// connection that has read one, or whose segments declare a
				// timed ID3 stream, waits for the next.
				withoutTags++
				switch {
				case tagSeen || len(seenRanges) > 0:
				case !declared && withoutTags >= 5:
					return ErrNoTimedID3
				case declared && t.GiveUp > 0 && time.Since(continuityStart) >= t.GiveUp:
					return ErrNoInStreamTags
				}
				continue
			}
			tagSeen = true
			if t.StoreTracks {
				artist, title := frames["TPE1"], frames["TIT2"]
				raw := title
				if artist != "" && title != "" {
					raw = artist + " - " + title
				} else if artist != "" {
					raw = artist
				}
				_, hasArtist := frames["TPE1"]
				_, hasTitle := frames["TIT2"]
				// Empty title frames are a "no title" entry that ends the
				// previous track, as in every other source.
				if t.Observer != nil {
					if (hasArtist || hasTitle) && (lastRangeAt.IsZero() || !trackAt.Before(lastRangeAt)) {
						track, _, err := t.Observer.Observe(ctx, Observation{At: trackAt, Artist: artist, Title: title,
							StreamURL: frames["WXXX"], Source: SourceHLS})
						if err != nil {
							return errors.New("metadata persistence failed")
						}
						if t.OnTrack != nil {
							t.OnTrack(track)
						}
					}
				} else if raw != "" && raw != lastTrack {
					start := continuityStart
					if trackAt.Before(start) {
						start = trackAt
					}
					if _, err := Store(ctx, t.DB, t.Station, Track{Raw: raw, Artist: artist, Title: title}, trackAt, start); err != nil {
						return errors.New("metadata persistence failed")
					}
					lastTrack = raw
				}
			}
			if t.Frame != "" && t.OnFrame != nil {
				if value, ok := frames[t.Frame]; ok && (value != "" || !emptyTitleFrame(t.Frame)) && (!haveFrame || value != lastFrame) {
					if err := t.OnFrame(seen, value); err != nil {
						return err
					}
					lastFrame, haveFrame = value, true
				}
			}
		}
		if t.Observer != nil {
			t.Observer.Checkpoint(ctx)
		}
		if coverage != nil {
			coverage.touch(ctx, time.Now().UTC())
		}
		if p.Ended {
			return errors.New("the playlist ended")
		}
		wait := p.Target
		if wait < t.minGap {
			wait = t.minGap
		}
		if wait > 30*time.Second {
			wait = 30 * time.Second
		}
		timer := time.NewTimer(wait - time.Since(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		next, _, err := t.fetchMedia(ctx, media)
		if err != nil {
			return err
		}
		p = next
	}
}

func (t *HLSTracker) fetchMedia(ctx context.Context, media string) (MediaPlaylist, string, error) {
	body, final, err := t.fetch(ctx, media, 0)
	if err != nil {
		return MediaPlaylist{}, "", err
	}
	base, err := url.Parse(final)
	if err != nil {
		return MediaPlaylist{}, "", ErrNotPlaylist
	}
	p, err := ParsePlaylist(base, body)
	if err == nil && p.Encrypted {
		err = ErrEncrypted
	}
	return p, final, err
}

// emptyTitleFrame reports whether frame is one ParseID3 keeps when empty
// (as a "no title" mark); such empty values are not frame changes.
func emptyTitleFrame(frame string) bool {
	return frame == "TIT2" || frame == "TPE1" || frame == "TALB"
}

// currentDateRange is the index of the title playing at now among the
// date ranges of a playlist: the one with the latest start not after now,
// or the last one listed when none has a usable start. -1 when there are
// none.
func currentDateRange(ranges []DateRange, now time.Time) int {
	current := -1
	for i, r := range ranges {
		if r.Start.IsZero() || r.Start.After(now) {
			continue
		}
		if current < 0 || !r.Start.Before(ranges[current].Start) {
			current = i
		}
	}
	if current < 0 {
		for i := len(ranges) - 1; i >= 0; i-- {
			if ranges[i].Start.IsZero() {
				return i
			}
		}
	}
	return current
}

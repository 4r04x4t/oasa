package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits of a station's ignore list.
const (
	MaxIgnorePatterns = 20
	MaxIgnoreLength   = 200
)

// sameSongWindow is how close two versions of one song (other case or
// other order) must arrive to be kept as one entry.
const sameSongWindow = 5 * time.Second

// CompileIgnore checks and compiles a station's ignore list: at most 20
// regular expressions (RE2 syntax, matched case-insensitively against the
// whole raw title text), each at most 200 bytes.
func CompileIgnore(patterns []string) ([]*regexp.Regexp, error) {
	if len(patterns) > MaxIgnorePatterns {
		return nil, fmt.Errorf("at most %d ignore patterns", MaxIgnorePatterns)
	}
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		if pattern == "" || len(pattern) > MaxIgnoreLength || !utf8.ValidString(pattern) {
			return nil, errors.New("an ignore pattern is empty or too long")
		}
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, errors.New("an ignore pattern is not a valid regular expression")
		}
		out = append(out, re)
	}
	return out, nil
}

// Rules are a station's title parsing options.
type Rules struct {
	// Order is "artist-title" (also ""), "title-artist" or "auto".
	Order string
	// Ignore marks matching titles (slogans, station IDs) as ignored.
	Ignore []*regexp.Regexp
}

// Observation is a title seen in a stream.
type Observation struct {
	At time.Time
	// Raw is the decoded text; when it is empty but Artist or Title is set
	// (ID3, Ogg comments), the text is built from them.
	Raw, Artist, Title string
	// StreamURL is the ICY StreamUrl or ID3 WXXX value (stored, never
	// fetched).
	StreamURL string
	// Source is where the title came from: icy, id3, ogg or hls.
	Source string
	// Late marks a title of the connect burst whose time could not be
	// corrected.
	Late bool
}

// change is a stored (or queued) entry.
type change struct {
	id        int64
	at        time.Time
	raw       string
	artist    string
	title     string
	noTitle   bool
	streamURL string
	// current is set for entries of this connection, and for the last
	// entry of an earlier one once this connection confirmed it.
	current bool
	// interruption is set once the title before it came back within
	// flapWindow: such an entry is not a title another one can return to.
	interruption bool
}

type pendingRow struct {
	entry   *change
	flap    bool
	late    bool
	ignored bool
	source  string
}

// Observer applies the change rules to a station's titles and stores them
// in metadata_logs, and in the plain-text log when Log is set:
//   - every change is stored with the time it was observed;
//   - an identical consecutive title is not stored again, also not across
//     reconnects while it is still open; the new connection then carries it
//     (go_metadata_coverage.carried_id);
//   - A→B→A with B shorter than 3 seconds is stored but B and the second A
//     are marked as flapping; when B then comes again and stays, it is an
//     entry of its own;
//   - an empty or punctuation-only title is a "no title" entry that ends the
//     previous track;
//   - the same song again within 5 seconds in another case or order is kept
//     as one entry, preferring the proper-case version;
//   - titles matching the ignore list are stored with ignored=1.
//
// A database error never loses the text line: the row is queued and
// retried. A text log error never blocks the database.
type Observer struct {
	DB      *sql.DB
	Station int64
	Rules   Rules
	Log     *TextLog

	mu         sync.Mutex
	last, prev *change
	coverageID int64
	connected  time.Time
	pending    []pendingRow
	// carry is the entry of an earlier connection this connection carries;
	// it is linked to the coverage row (carried_id) once both rows exist.
	carry *change
	// widen is the earliest back-dated title time the coverage row still
	// has to be widened to.
	widen time.Time
	// held is the text line of the latest entry while another version of
	// the same song may still replace it (see mergeSong), or while a track
	// list may still have to leave it out as flapping.
	held *heldLine
	// learned is the order "auto" learned from the last pair of versions;
	// "" until one arrives.
	learned       string
	learnedLoaded bool
}

// heldLine is a text line kept back for holdTime.
type heldLine struct {
	entry  LogEntry
	change *change
	timer  *time.Timer
}

// holdTime is how long a text line that the next title may still change or
// drop is kept back: a little longer than sameSongWindow (and flapWindow).
const holdTime = sameSongWindow + time.Second

// Begin starts a connection whose coverage row is coverageID: the latest
// stored entry of the station is loaded, so a reconnect does not store the
// still-playing title again. coverageID may be 0 while the database is
// failing (see SetCoverage). When the database cannot be read, the entries
// kept in memory stay, Begin returns the error, and the connection can go
// on: titles still reach the text log and the retry queue.
func (o *Observer) Begin(ctx context.Context, coverageID int64, connected time.Time) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.coverageID, o.connected = coverageID, connected.UTC()
	o.carry, o.widen = nil, time.Time{}
	o.flushHeldLocked()
	o.retryLocked(ctx)
	o.loadLearnedLocked(ctx)
	if len(o.pending) > 0 {
		// The in-memory entries are newer than the database; they belong
		// to the previous connection now.
		o.endConnectionLocked()
		return nil
	}
	var c change
	var epoch float64
	var noTitle int
	err := o.DB.QueryRowContext(ctx, `SELECT id,raw_text,COALESCE(artist,''),COALESCE(title,''),timestamp_epoch,no_title,stream_url
		FROM metadata_logs WHERE station_id=? ORDER BY timestamp_epoch DESC,id DESC LIMIT 1`, o.Station).
		Scan(&c.id, &c.raw, &c.artist, &c.title, &epoch, &noTitle, &c.streamURL)
	if errors.Is(err, sql.ErrNoRows) {
		o.prev, o.last = nil, nil
		return nil
	}
	if err != nil {
		o.endConnectionLocked()
		return err
	}
	c.at, c.noTitle = epochTime(epoch), noTitle != 0 || c.raw == ""
	o.prev, o.last = nil, &c
	return nil
}

// endConnectionLocked keeps the latest in-memory entry for comparison but
// marks it as one of an earlier connection.
func (o *Observer) endConnectionLocked() {
	o.prev = nil
	if o.last != nil {
		o.last.current = false
	}
}

// SetCoverage sets the coverage row of the connection when it could only
// be created after Begin (the database was failing at connect time). The
// carried title and the back-dated start that could not be stored on a
// missing row are applied now.
func (o *Observer) SetCoverage(ctx context.Context, coverageID int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.coverageID = coverageID
	o.applyCoverageLocked(ctx)
}

// applyCoverageLocked stores the carried_id link and the widened start of
// the coverage row once the rows exist; a failure is retried later.
func (o *Observer) applyCoverageLocked(ctx context.Context) {
	if o.coverageID <= 0 {
		return
	}
	if o.carry != nil && o.carry.id > 0 {
		if _, err := o.DB.ExecContext(ctx, `UPDATE go_metadata_coverage SET carried_id=? WHERE id=?`, o.carry.id, o.coverageID); err != nil {
			// Only the coverage link is late; the title stays current.
			LogLimited(o.Station, "title storage (retrying)", err)
		} else {
			o.carry = nil
		}
	}
	if !o.widen.IsZero() {
		// Back-dated burst titles widen the verified coverage to match.
		if _, err := o.DB.ExecContext(ctx, `UPDATE go_metadata_coverage SET start_epoch=? WHERE id=? AND start_epoch>?`,
			epochOf(o.widen), o.coverageID, epochOf(o.widen)); err != nil {
			LogLimited(o.Station, "title coverage (retrying)", err)
		} else {
			o.widen = time.Time{}
		}
	}
}

// loadLearnedLocked reads the order "auto" learned before a restart from
// the latest stored entries: a proper-case entry stored as Title - Artist
// can only come from a learned title-artist order.
func (o *Observer) loadLearnedLocked(ctx context.Context) {
	if o.Rules.Order != OrderAuto || o.learnedLoaded || o.learned != "" {
		return
	}
	rows, err := o.DB.QueryContext(ctx, `SELECT raw_text,artist,title FROM metadata_logs
		WHERE station_id=? AND no_title=0 AND artist<>'' AND title<>'' ORDER BY timestamp_epoch DESC,id DESC LIMIT 50`, o.Station)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var raw, artist, title string
		if rows.Scan(&raw, &artist, &title) != nil {
			return
		}
		if !upperCase(raw) && raw == title+" - "+artist && raw != artist+" - "+title {
			o.learned = OrderTitleArtist
			break
		}
	}
	if rows.Err() == nil {
		o.learnedLoaded = true
	}
}

// orderOf is the order raw is read in: the station's order, or for "auto"
// ARTIST - TITLE for a version in capitals and the learned order (default
// artist-title) for any other.
func (o *Observer) orderOf(raw string) string {
	if o.Rules.Order != OrderAuto {
		return o.Rules.Order
	}
	if upperCase(raw) || o.learned == "" {
		return OrderArtistTitle
	}
	return o.learned
}

// DisplayText is the text of an entry in title logs: "Artist - Title" when
// the text was split, else the raw text.
func DisplayText(raw, artist, title string) string {
	if artist != "" && title != "" {
		return CleanText(artist + " - " + title)
	}
	return CleanText(raw)
}

func (c *change) display() string { return DisplayText(c.raw, c.artist, c.title) }

// appendLocked writes a text line now.
func (o *Observer) appendLocked(e LogEntry) {
	if o.Log == nil {
		return
	}
	if err := o.Log.Append(e); err != nil {
		LogLimited(o.Station, "title log", err)
	}
}

// holdLocked keeps the text line of c back until holdTime has passed or
// the next entry arrives.
func (o *Observer) holdLocked(e LogEntry, c *change) {
	h := &heldLine{entry: e, change: c}
	h.timer = time.AfterFunc(holdTime, func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.held == h {
			o.flushHeldLocked()
		}
	})
	o.held = h
}

// flushHeldLocked writes the held text line.
func (o *Observer) flushHeldLocked() {
	h := o.held
	if h == nil {
		return
	}
	o.held = nil
	h.timer.Stop()
	o.appendLocked(h.entry)
}

func epochTime(epoch float64) time.Time {
	seconds := int64(epoch)
	return time.Unix(seconds, int64((epoch-float64(seconds))*1e9)).UTC()
}

// Observe applies the rules to one observation. It returns the track now
// playing (Raw "" for no title) and whether a new entry was stored.
func (o *Observer) Observe(ctx context.Context, obs Observation) (Track, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.retryLocked(ctx)
	raw := CleanText(obs.Raw)
	artist, title := CleanText(obs.Artist), CleanText(obs.Title)
	if raw == "" && (artist != "" || title != "") {
		switch {
		case artist != "" && title != "":
			raw = CleanText(artist + " - " + title)
		case title != "":
			raw = title
		default:
			raw = artist
		}
		if artist == "" {
			// A TITLE comment such as "DJ Bobo - Freedom" without ARTIST
			// (Ogg, ID3) is split like an ICY title.
			artist, title = SplitTitle(raw, o.orderOf(raw))
		}
	} else {
		artist, title = SplitTitle(raw, o.orderOf(raw))
	}
	noTitle := isBlank(raw)
	if noTitle {
		raw, artist, title = "", "", ""
		if o.last == nil {
			// Nothing to end: a station that sends no title at all gets no
			// lone "-" entry.
			return Track{}, false, nil
		}
	}
	ignored := false
	if !noTitle {
		for _, re := range o.Rules.Ignore {
			if re.MatchString(raw) {
				ignored = true
				break
			}
		}
	}
	streamURL := capBytes(CleanText(obs.StreamURL), MaxTitleBytes)
	at := obs.At.UTC()
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if o.last != nil && !at.After(o.last.at) {
		at = o.last.at.Add(time.Millisecond)
	}
	last := o.last
	if last != nil && last.noTitle == noTitle && last.raw == raw {
		if !last.current && !noTitle {
			// The coverage row links the carried entry as soon as both
			// rows exist (also when one is still queued or missing).
			o.carry = last
		}
		last.current = true
		o.applyCoverageLocked(ctx)
		if streamURL != "" && streamURL != last.streamURL && last.id == 0 {
			last.streamURL = streamURL // still queued: stored with the row
		} else if streamURL != "" && streamURL != last.streamURL {
			if _, err := o.DB.ExecContext(ctx, `UPDATE metadata_logs SET stream_url=? WHERE id=?`, streamURL, last.id); err != nil {
				LogLimited(o.Station, "title storage", err)
			} else {
				last.streamURL = streamURL
			}
		}
		return last.track(), false, nil
	}
	if last != nil && last.current && !last.noTitle && !noTitle && at.Sub(last.at) <= sameSongWindow {
		if swapped, same := sameSong(last.raw, raw); same {
			return o.mergeSong(ctx, last, raw, swapped)
		}
	}
	flap := false
	if o.prev != nil && last != nil && !o.prev.interruption && o.prev.current && last.current && o.prev.noTitle == noTitle && o.prev.raw == raw &&
		at.Sub(last.at) < flapWindow {
		flap, last.interruption = true, true
		if last.id > 0 {
			if _, err := o.DB.ExecContext(ctx, `UPDATE metadata_logs SET flap=1 WHERE id=?`, last.id); err != nil {
				log.Printf("station %d title flapping mark: %v", o.Station, err)
			}
		}
	}
	if flap && o.held != nil && o.held.change == last {
		o.held.entry.Flap = true
	}
	if obs.At.Before(o.connected) && (o.widen.IsZero() || at.Before(o.widen)) {
		o.widen = at
	}
	entry := &change{at: at, raw: raw, artist: artist, title: title, noTitle: noTitle, streamURL: streamURL, current: true}
	if o.Log != nil {
		// Lines stay in order: a held line is written before the next one.
		o.flushHeldLocked()
		line := LogEntry{At: at, Raw: entry.display(), NoTitle: noTitle, Flap: flap, Ignored: ignored}
		if !noTitle && !ignored && (upperCase(raw) || o.Rules.Order == OrderAuto || o.Log.tracklist()) {
			// Another version of this song may still replace it, or the title
			// before it come back at once: a track list leaves it out then.
			o.holdLocked(line, entry)
		} else {
			o.appendLocked(line)
		}
	}
	row := pendingRow{entry: entry, flap: flap, late: obs.Late, ignored: ignored, source: obs.Source}
	var storeErr error
	if len(o.pending) > 0 {
		o.queueLocked(row)
	} else if storeErr = o.insert(ctx, row, last); storeErr != nil {
		o.queueLocked(row)
		LogLimited(o.Station, "title storage (retrying)", storeErr)
	}
	o.prev, o.last = last, entry
	o.applyCoverageLocked(ctx)
	return entry.track(), true, nil
}

// mergeSong keeps one entry for a song that arrived twice within 5 seconds
// in another case or order. The proper-case version wins; in "auto" order
// the version in capitals is read as ARTIST - TITLE, which tells which
// part of the other version is the artist; the order learned this way is
// also used for later titles that come without a version in capitals.
//
// The text line of the entry is held back for holdTime (see Observe), so
// the file gets the merged version, as the database does. When the line
// was already written, an update that would change its text is skipped,
// so the file and downloads rendered from the database never disagree.
func (o *Observer) mergeSong(ctx context.Context, last *change, raw string, swapped bool) (Track, bool, error) {
	updated := *last
	lastUpper, newUpper := upperCase(last.raw), upperCase(raw)
	_, _, split := splitParts(raw)
	auto := o.Rules.Order == OrderAuto && split
	// The order of the proper-case version, told by the one in capitals.
	proper := OrderArtistTitle
	if swapped {
		proper = OrderTitleArtist
	}
	if lastUpper && !newUpper {
		updated.raw = raw
		updated.artist, updated.title = SplitTitle(raw, o.orderOf(raw))
		if auto {
			o.learned = proper
			updated.artist, updated.title = SplitTitle(raw, proper)
		}
	} else if auto && newUpper && !lastUpper {
		o.learned = proper
		updated.artist, updated.title = SplitTitle(last.raw, proper)
	}
	if updated == *last {
		return last.track(), false, nil
	}
	held := o.held != nil && o.held.change == last
	if o.Log != nil && !held && updated.display() != last.display() {
		return last.track(), false, nil
	}
	if last.id > 0 {
		if _, err := o.DB.ExecContext(ctx, `UPDATE metadata_logs SET raw_text=?,artist=?,title=? WHERE id=?`,
			updated.raw, updated.artist, updated.title, last.id); err != nil {
			// The stored version stays; the merge is not worth a lost title.
			LogLimited(o.Station, "title storage", err)
			return last.track(), false, nil
		}
	}
	*last = updated
	if held {
		o.held.entry.Raw = last.display()
	}
	return last.track(), false, nil
}

// sameSong reports whether a and b name the same song in another case or
// order, and whether the order is swapped. Case, punctuation and "&" versus
// "and" do not count ("PANIC AT THE DISCO" is "Panic! At The Disco").
func sameSong(a, b string) (swapped, same bool) {
	a1, a2, okA := splitParts(a)
	b1, b2, okB := splitParts(b)
	if !okA || !okB {
		return false, songKey(a) == songKey(b)
	}
	a1, a2, b1, b2 = songKey(a1), songKey(a2), songKey(b1), songKey(b2)
	if a1 == "" || a2 == "" {
		return false, false
	}
	if a1 == b1 && a2 == b2 {
		return false, true
	}
	if a1 == b2 && a2 == b1 {
		return true, true
	}
	return false, false
}

// songKey is s in lower case with "&" read as "and", apostrophes removed
// and other punctuation as spaces between words.
func songKey(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "&", " and ")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\'' || r == '’' || r == '`':
			return -1
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return r
		}
		return ' '
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func (c *change) track() Track {
	if c == nil || c.noTitle {
		return Track{}
	}
	return Track{Raw: c.raw, Artist: c.artist, Title: c.title}
}

func (o *Observer) queueLocked(row pendingRow) {
	if len(o.pending) >= 500 {
		o.pending = o.pending[1:]
		LogLimited(o.Station, "title storage", errors.New("the retry queue is full; the oldest title was dropped from the database (it is in the text log)"))
	}
	o.pending = append(o.pending, row)
}

// retryLocked stores queued rows in order until one fails.
func (o *Observer) retryLocked(ctx context.Context) {
	for len(o.pending) > 0 {
		if err := o.insert(ctx, o.pending[0], nil); err != nil {
			return
		}
		o.pending = o.pending[1:]
	}
}

// insert stores a row and fills in the duration of the entry before it
// when that one belongs to the same connection.
func (o *Observer) insert(ctx context.Context, row pendingRow, before *change) error {
	tx, err := o.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	e := row.entry
	result, err := tx.ExecContext(ctx, `INSERT INTO metadata_logs
		(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at,no_title,flap,late,ignored,stream_url,source)
		VALUES (?,?,?,?,?,?,0,?,?,?,?,?,?,?)`, o.Station, e.artist, e.title, e.raw, e.at.Format(time.RFC3339Nano), epochOf(e.at),
		time.Now().UTC().Format(time.RFC3339Nano), e.noTitle, row.flap, row.late, row.ignored, e.streamURL, row.source)
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if before != nil && before.id > 0 && before.current && !before.noTitle {
		if _, err := tx.ExecContext(ctx, `UPDATE metadata_logs SET duration_sec=? WHERE id=?`, e.at.Sub(before.at).Seconds(), before.id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	e.id = id
	return nil
}

// Checkpoint retries queued rows and fsyncs the text log when 10 seconds
// have passed. Trackers call it regularly.
func (o *Observer) Checkpoint(ctx context.Context) {
	o.retry(ctx, false)
	if o.Log != nil {
		if err := o.Log.Sync(false); err != nil {
			LogLimited(o.Station, "title log", err)
		}
	}
}

// retry writes what the database did not take yet. The deferred unlock keeps
// a recovered panic from leaving the Observer locked.
func (o *Observer) retry(ctx context.Context, last bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.retryLocked(ctx)
	o.applyCoverageLocked(ctx)
	if last {
		o.flushHeldLocked()
	}
}

// Pending is the number of rows waiting for a database retry.
func (o *Observer) Pending() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending)
}

// Flush retries queued rows once more and fsyncs the text log; for stop and
// shutdown.
func (o *Observer) Flush(ctx context.Context) {
	o.retry(ctx, true)
	if o.Log != nil {
		if err := o.Log.Sync(true); err != nil {
			LogLimited(o.Station, "title log", err)
		}
	}
}

// drainFor is how long Drain goes on while the database takes no writes.
const drainFor = 15 * time.Second

// Drain is Flush for the end of a title connection or station: while the
// database takes no writes (locked during a disk stall) it tries again for
// about 15 s, so queued titles are not dropped with the Observer.
func (o *Observer) Drain(ctx context.Context) {
	deadline := time.Now().Add(drainFor)
	for delay := 250 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		o.Flush(ctx)
		if o.Pending() == 0 || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

var limited = struct {
	sync.Mutex
	last map[string]time.Time
}{last: map[string]time.Time{}}

// LogPanic logs a recovered panic of a station with its stack, at most once a
// minute per station and topic.
func LogPanic(station int64, topic string, value any) {
	logLimited(fmt.Sprintf("%d panic %s", station, topic),
		fmt.Sprintf("station %d %s: recovered from a panic: %v\n%s", station, topic, value, debug.Stack()))
}

// LogLimited logs a metadata problem of a station at most once a minute per
// station and topic. Errors passed here must not contain addresses.
// As a safeguard, credentials in any URL in the line are removed.
func LogLimited(station int64, topic string, err error) {
	logLimited(fmt.Sprintf("%d %s", station, topic), fmt.Sprintf("station %d metadata: %s: %v", station, topic, err))
}

// logLimited logs line at most once a minute per key.
func logLimited(key, line string) {
	limited.Lock()
	now := time.Now()
	if last, ok := limited.last[key]; ok && now.Sub(last) < time.Minute {
		limited.Unlock()
		return
	}
	if len(limited.last) > 10000 {
		limited.last = map[string]time.Time{}
	}
	limited.last[key] = now
	limited.Unlock()
	log.Print(redactCredentials(line))
}

var urlCredentials = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/?#\s]*@`)

// redactCredentials removes the user information of URLs in s.
func redactCredentials(s string) string {
	return urlCredentials.ReplaceAllString(s, "$1")
}

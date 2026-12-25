package metadata

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"onlineaudiostreamarchiver/internal/netguard"
	"onlineaudiostreamarchiver/internal/useragent"
)

// ErrPrivateAddress is reported when the stream, a redirect or an HLS
// playlist entry points at a loopback, private or link-local address and
// Tracker.AllowPrivate is not set. The address itself is never reported.
var ErrPrivateAddress = errors.New("metadata address is not on the public internet (OASA_STREAM_FINDER_ALLOW_PRIVATE allows it)")

// UserAgent identifies the metadata connection to stream servers when the
// station has no custom User-Agent.
const UserAgent = "oasa-archiver/1.0"

// Title sources of a connection, as reported to OnSource.
const (
	SourceICY = "icy"
	SourceID3 = "id3"
	SourceOgg = "ogg"
	SourceHLS = "hls"
)

// Errors of the tracker. Their texts never contain addresses.
var (
	ErrNoMetadata     = errors.New("the stream has no supported title metadata")
	ErrNoInStreamTags = errors.New("no title tags were found in the stream")
)

// burstWindow is how long after connecting titles count as part of the
// connect burst when their time cannot be corrected.
const burstWindow = 3 * time.Second

type deadlineConn struct{ net.Conn }

func (c deadlineConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c deadlineConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// Tracker reads the titles of a station over its own connection. It uses
// ICY metadata when the server sends icy-metaint; otherwise it reads the
// titles carried inside the stream: ID3v2 tags in MP3/ADTS, Vorbis comments
// of chained Ogg (Vorbis, Opus, FLAC) and the timed ID3 tags and
// EXT-X-DATERANGE titles of HLS. Audio bytes are discarded as they arrive
// and never written anywhere. Its timestamps are observations, not
// broadcaster transmission timestamps; ICY titles of the connect burst are
// back-dated by the burst's length when the bit rate is known (icy-br).
type Tracker struct {
	DB      *sql.DB
	Station int64
	URL     string
	// UserAgent is the station's custom User-Agent; "" sends UserAgent.
	UserAgent string
	OnStatus  func(string, *Track, error)
	// OnSource reports where a connection's titles come from (SourceICY,
	// SourceID3, SourceOgg or SourceHLS).
	OnSource func(string)
	// Observer applies the change rules and stores titles; NewTracker sets
	// one with the default rules and no text log.
	Observer *Observer
	// Bytes counts the stream bytes received, for bandwidth limits.
	Bytes *atomic.Int64
	// GiveUp, when positive, ends a connection without ICY that has found no
	// title tag within it, and waits as long before retrying. Audio
	// stations set it so a stream without titles is not read twice for
	// nothing.
	GiveUp time.Duration
	// AllowPrivate lets the connection reach loopback, private and link-local
	// addresses (OASA_STREAM_FINDER_ALLOW_PRIVATE). Otherwise the stream
	// address, every redirect and every HLS playlist or segment address must
	// resolve to a public address, as for the stream finder, so a playlist or
	// a redirect cannot point the tracker at an internal service.
	AllowPrivate bool
	client       *http.Client
}

func NewTracker(db *sql.DB, stationID int64, source string) (*Tracker, error) {
	u, err := url.Parse(source)
	if db == nil || stationID <= 0 || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid metadata tracker configuration")
	}
	t := &Tracker{DB: db, Station: stationID, URL: source, Observer: &Observer{DB: db, Station: stationID}}
	// The check runs on the resolved address of every connection, so a DNS
	// answer pointing inward is refused too.
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		if t.AllowPrivate {
			return nil
		}
		return netguard.CheckDial(address)
	}}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return deadlineConn{conn}, nil
		},
		ResponseHeaderTimeout:  15 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 64 * 1024,
		DisableCompression:     true,
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || (req.URL.Scheme != "http" && req.URL.Scheme != "https") ||
			req.URL.User != nil || len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("unsupported metadata redirect")
		}
		if !t.AllowPrivate {
			return netguard.CheckHost(req.URL.Hostname())
		}
		return nil
	}}
	t.client = client
	return t, nil
}

func (t *Tracker) status(state string, track *Track, err error) {
	if t.OnStatus != nil {
		t.OnStatus(state, track, err)
	}
}

func (t *Tracker) source(kind string) {
	if t.OnSource != nil {
		t.OnSource(kind)
	}
}

// errPanicked is a read that ended in a panic.
var errPanicked = errors.New("title reader panicked")

// shownError is what the interface is told of a failed read: after a panic
// nothing, as the log has the details.
func shownError(err error) error {
	if errors.Is(err, errPanicked) {
		return nil
	}
	return err
}

// readGuarded is readOnce; a panic (a parser meeting data it does not expect)
// fails this connection only, not the process and its recordings.
func (t *Tracker) readGuarded(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			LogPanic(t.Station, "title reader", p)
			err = errPanicked
		}
	}()
	return t.readOnce(ctx)
}

// Run retries metadata failures independently of the recording worker.
// Disconnects and errors are logged at most once a minute.
func (t *Tracker) Run(ctx context.Context) {
	defer t.client.CloseIdleConnections()
	defer t.status("stopped", nil, nil)
	defer func() {
		if t.Observer != nil {
			t.Observer.Drain(context.Background())
		}
	}()
	backoff := time.Second
	noMetadata := 0
	for ctx.Err() == nil {
		t.status("connecting", nil, nil)
		started := time.Now()
		err := t.readGuarded(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			t.status("unavailable", nil, shownError(err))
			LogLimited(t.Station, "disconnected", err)
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if errors.Is(err, ErrNoMetadata) {
			noMetadata++
		} else {
			noMetadata = 0
		}
		wait := backoff
		switch {
		case errors.Is(err, ErrNoInStreamTags) && t.GiveUp > 0:
			wait = t.GiveUp
		case errors.Is(err, ErrNoTimedID3), errors.Is(err, ErrEncrypted):
			// A stream that cannot carry titles is not re-opened every
			// 30 seconds.
			wait = 10 * time.Minute
		case errors.Is(err, ErrNoMetadata):
			wait = noMetadataWait(noMetadata, backoff)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
}

// countingReader adds the bytes read to a counter.
type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if c.n != nil && n > 0 {
		c.n.Add(int64(n))
	}
	return n, err
}

// sniff decides how a stream without ICY carries titles.
func sniff(contentType string, head []byte) string {
	media, _, _ := mime.ParseMediaType(contentType)
	media = strings.ToLower(media)
	trimmed := bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	switch {
	case bytes.HasPrefix(bytes.TrimLeft(trimmed, " \r\n\t"), []byte("#EXTM3U")), strings.Contains(media, "mpegurl"):
		return SourceHLS
	case bytes.HasPrefix(head, []byte("OggS")), media == "application/ogg", media == "audio/ogg", media == "audio/opus":
		return SourceOgg
	case bytes.HasPrefix(head, []byte("ID3")), len(head) >= 2 && head[0] == 0xff && head[1]&0xe0 == 0xe0,
		media == "audio/mpeg", media == "audio/mp3", media == "audio/aac", media == "audio/aacp", media == "audio/x-aac":
		return SourceID3
	}
	return ""
}

func (t *Tracker) userAgent() (string, error) {
	// The field is set after NewTracker, so it is checked at use; the error
	// never includes the value, which may be a provider-issued token.
	if !useragent.Valid(t.UserAgent) {
		return "", errors.New("invalid metadata User-Agent")
	}
	if t.UserAgent == "" {
		return UserAgent, nil
	}
	return t.UserAgent, nil
}

func (t *Tracker) readOnce(ctx context.Context) error {
	ua, err := t.userAgent()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.URL, nil)
	if err != nil {
		return errors.New("invalid metadata request")
	}
	req.Header.Set("Icy-MetaData", "1")
	// Some servers (e.g. SomaFM) refuse Go's default client name.
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := t.client.Do(req)
	if err != nil {
		if errors.Is(err, netguard.ErrBlockedAddress) {
			return ErrPrivateAddress
		}
		return errors.New("metadata connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("metadata stream returned an error")
	}
	body := bufio.NewReaderSize(countingReader{r: resp.Body, n: t.Bytes}, 32<<10)
	kind := ""
	interval, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("icy-metaint")))
	if err == nil && interval >= 1 && interval <= 16*1024*1024 {
		kind = SourceICY
	} else {
		head, _ := body.Peek(16)
		kind = sniff(resp.Header.Get("Content-Type"), head)
	}
	switch kind {
	case "":
		return ErrNoMetadata
	case SourceHLS:
		resp.Body.Close()
		return t.readHLS(ctx, ua)
	}
	bitrate := icyBitrate(resp.Header.Get("icy-br"))
	connected := time.Now().UTC()
	observer := t.observer()
	coverage := &coverageRow{db: t.DB, station: t.Station, start: connected, observer: observer}
	coverage.begin(ctx)
	t.status("connected", nil, nil)
	t.source(kind)
	lastCheckpoint := connected
	checkpoint := func(now time.Time, force bool) error {
		if !force && now.Sub(lastCheckpoint) < 5*time.Second {
			return nil
		}
		lastCheckpoint = now
		observer.Checkpoint(ctx)
		coverage.touch(ctx, now)
		return nil
	}
	// observe applies the connection's timestamp and persists the title.
	observe := func(obs Observation) error {
		now := time.Now().UTC()
		if obs.At.IsZero() {
			obs.At = now
		}
		// Only icyClock can place a title of the connect burst; any other
		// keeps the time it arrived.
		if now.Sub(connected) < burstWindow && (bitrate == 0 || obs.Source != SourceICY) {
			obs.Late = true
		}
		track, _, err := observer.Observe(ctx, obs)
		if err != nil {
			return errors.New("metadata persistence failed")
		}
		t.status("connected", &track, nil)
		return checkpoint(now, true)
	}
	switch kind {
	case SourceICY:
		type pendingICY struct {
			obs   Observation
			audio int64
			seen  time.Time
		}
		clock := icyClock{bitrate: bitrate, start: connected}
		var pending []pendingICY
		flush := func(uncertain bool) error {
			anchor := clock.anchor
			if anchor.Before(connected.Add(-time.Minute)) {
				anchor = connected.Add(-time.Minute)
				uncertain = true
			}
			for _, item := range pending {
				item.obs.At = anchor.Add(clock.position(item.audio))
				if item.obs.At.After(item.seen) {
					item.obs.At = item.seen
				}
				item.obs.Late = uncertain
				if err := observe(item.obs); err != nil {
					return err
				}
			}
			pending = nil
			return nil
		}
		err := readICY(body, interval, func(meta *icyMeta, audio int64) error {
			now := time.Now().UTC()
			if bitrate > 0 && !clock.settled {
				clock.update(now, audio)
				if meta != nil && meta.hasTitle {
					pending = append(pending, pendingICY{Observation{Raw: meta.title, StreamURL: meta.streamURL, Source: SourceICY}, audio, now})
				}
				if clock.settled || len(pending) >= 1024 {
					uncertain := !clock.settled || clock.uncertain
					clock.settled = true
					return flush(uncertain)
				}
				return checkpoint(now, false)
			}
			if meta == nil || !meta.hasTitle {
				return checkpoint(now, false)
			}
			return observe(Observation{Raw: meta.title, StreamURL: meta.streamURL, Source: SourceICY})
		})
		if len(pending) > 0 {
			if flushErr := flush(true); flushErr != nil {
				return flushErr
			}
		}
		return err
	case SourceOgg:
		var found atomic.Bool
		stop := t.giveUpTimer(resp.Body, &found)
		defer stop()
		err := ReadOgg(tickReader{body, func() error { return checkpoint(time.Now().UTC(), false) }}, func(c OggComments) error {
			if c.Artist != "" || c.Title != "" {
				found.Store(true)
			}
			return observe(Observation{Artist: c.Artist, Title: c.Title, Source: SourceOgg})
		})
		return t.giveUpError(err, found.Load())
	default:
		var scanner ID3Scanner
		buf := make([]byte, 32<<10)
		var observeErr error
		var found atomic.Bool
		stop := t.giveUpTimer(resp.Body, &found)
		defer stop()
		for {
			n, err := body.Read(buf)
			scanner.Feed(buf[:n], func(frames map[string]string) {
				if obs, ok := id3Observation(frames); ok && observeErr == nil {
					if obs.Artist != "" || obs.Title != "" {
						found.Store(true)
					}
					observeErr = observe(obs)
				}
			})
			if observeErr != nil {
				return observeErr
			}
			if err != nil {
				return t.giveUpError(err, found.Load())
			}
			if err := checkpoint(time.Now().UTC(), false); err != nil {
				return err
			}
		}
	}
}

// giveUpTimer closes the stream when GiveUp passes without a title tag.
// The returned function stops it.
func (t *Tracker) giveUpTimer(body io.Closer, found *atomic.Bool) func() {
	if t.GiveUp <= 0 {
		return func() {}
	}
	timer := time.AfterFunc(t.GiveUp, func() {
		if !found.Load() {
			body.Close()
		}
	})
	return func() { timer.Stop() }
}

// giveUpError reports a stream that ended without any tag in a way that
// makes Run wait longer before trying again.
func (t *Tracker) giveUpError(err error, found bool) error {
	if !found && t.GiveUp > 0 {
		return ErrNoInStreamTags
	}
	return err
}

// tickReader calls tick after every read, for checkpoints while a parser
// consumes the stream.
type tickReader struct {
	r    io.Reader
	tick func() error
}

func (t tickReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err == nil {
		err = t.tick()
	}
	return n, err
}

func (t *Tracker) observer() *Observer {
	if t.Observer == nil {
		t.Observer = &Observer{DB: t.DB, Station: t.Station}
	}
	return t.Observer
}

// icyBitrate reads an icy-br header ("128" or "128,128"), in kbit/s.
func icyBitrate(value string) int64 {
	first, _, _ := strings.Cut(value, ",")
	n, err := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	if err != nil || n < 8 || n > 10000 {
		return 0
	}
	return n
}

// startCoverage records the start of a verified metadata connection.
func startCoverage(ctx context.Context, db *sql.DB, station int64, at time.Time) (int64, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(?,?,?)`,
		station, epochOf(at), epochOf(at))
	if err != nil {
		return 0, errors.New("metadata coverage persistence failed")
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, errors.New("metadata coverage persistence failed")
	}
	return id, nil
}

// readHLS reads the titles of an HLS stream with the HLS reader.
func (t *Tracker) readHLS(ctx context.Context, ua string) error {
	h := &HLSTracker{DB: t.DB, Station: t.Station, URL: t.URL, Fetch: t.fetchFunc(ua), StoreTracks: true, Observer: t.observer(),
		GiveUp: t.GiveUp,
		OnStatus: func(state string, err error) {
			if state == "connected" {
				t.status("connected", nil, nil)
				t.source(SourceHLS)
			}
		},
		OnTrack: func(track Track) { t.status("connected", &track, nil) }}
	return h.readOnce(ctx)
}

// fetchFunc reads playlists and the start of segments over the tracker's
// client. Errors never contain the address.
func (t *Tracker) fetchFunc(ua string) FetchFunc {
	return func(ctx context.Context, address string, rangeEnd int64) ([]byte, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, "", errors.New("invalid HLS address")
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept-Encoding", "identity")
		limit := int64(1 << 20)
		if rangeEnd > 0 {
			req.Header.Set("Range", "bytes=0-"+strconv.FormatInt(rangeEnd, 10))
			limit = rangeEnd + 1
		}
		resp, err := t.client.Do(req)
		if err != nil {
			if errors.Is(err, netguard.ErrBlockedAddress) {
				return nil, "", ErrPrivateAddress
			}
			return nil, "", errors.New("HLS request failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			return nil, "", errors.New("HLS server returned an error")
		}
		data, err := io.ReadAll(io.LimitReader(countingReader{r: resp.Body, n: t.Bytes}, limit))
		if err != nil {
			return nil, "", errors.New("HLS read failed")
		}
		return data, resp.Request.URL.String(), nil
	}
}

// SourceStatus is the title source of titles read from an observed
// Icecast/SHOUTcast status page (icecast-observer) instead of the stream.
const SourceStatus = "icecast-status"

// StartCoverage records the start of verified title coverage that does not
// come from a stream connection, such as status polling. It returns the
// coverage row to pass to Observer.Begin and ExtendCoverage.
func StartCoverage(ctx context.Context, db *sql.DB, station int64, at time.Time) (int64, error) {
	return startCoverage(ctx, db, station, at)
}

// ExtendCoverage moves the end of a coverage row to at.
func ExtendCoverage(ctx context.Context, db *sql.DB, coverageID int64, at time.Time) error {
	if _, err := db.ExecContext(ctx, "UPDATE go_metadata_coverage SET end_epoch=? WHERE id=? AND end_epoch<?", epochOf(at), coverageID, epochOf(at)); err != nil {
		return errors.New("metadata coverage persistence failed")
	}
	return nil
}

// coverageRow is the go_metadata_coverage row of one connection. A
// database error never ends the connection: the row is created at a later
// checkpoint instead, and titles keep reaching the text log and the
// Observer's retry queue meanwhile. Errors are logged with a rate limit.
type coverageRow struct {
	db       *sql.DB
	station  int64
	start    time.Time
	id       int64
	observer *Observer
}

// begin creates the row and starts the Observer's connection.
func (c *coverageRow) begin(ctx context.Context) {
	id, err := startCoverage(ctx, c.db, c.station, c.start)
	if err != nil {
		LogLimited(c.station, "title coverage (retrying)", err)
	}
	c.id = id
	if c.observer != nil {
		if err := c.observer.Begin(ctx, id, c.start); err != nil {
			LogLimited(c.station, "title storage (retrying)", err)
		}
	}
}

// touch extends the row to now, creating it first when that failed before.
func (c *coverageRow) touch(ctx context.Context, now time.Time) {
	if c.id == 0 {
		id, err := startCoverage(ctx, c.db, c.station, c.start)
		if err != nil {
			LogLimited(c.station, "title coverage (retrying)", err)
			return
		}
		c.id = id
		if c.observer != nil {
			c.observer.SetCoverage(ctx, id)
		}
	}
	if _, err := c.db.ExecContext(ctx, "UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?", epochOf(now), c.id); err != nil {
		LogLimited(c.station, "title coverage (retrying)", err)
	}
}

// noMetadataWait is the wait after the n-th response in a row that carried
// no supported title metadata. One such response may be a short failover
// or maintenance page, so the normal backoff applies first; only a stream
// that keeps answering this way is re-opened every 10 minutes.
func noMetadataWait(n int, backoff time.Duration) time.Duration {
	if n >= 3 {
		return 10 * time.Minute
	}
	return backoff
}

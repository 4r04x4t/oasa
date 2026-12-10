package metadata

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/useragent"
)

// UserAgent identifies the metadata connection to stream servers when the
// station has no custom User-Agent.
const UserAgent = "oasa-archiver/1.0"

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

// Tracker uses a separate ICY connection. Its timestamps are observations,
// not guaranteed broadcaster transmission timestamps.
type Tracker struct {
	DB      *sql.DB
	Station int64
	URL     string
	// UserAgent is the station's custom User-Agent; "" sends UserAgent.
	UserAgent string
	OnStatus  func(string, *Track, error)
	client    *http.Client
}

func NewTracker(db *sql.DB, stationID int64, source string) (*Tracker, error) {
	u, err := url.Parse(source)
	if db == nil || stationID <= 0 || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("invalid metadata tracker configuration")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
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
		return nil
	}}
	return &Tracker{DB: db, Station: stationID, URL: source, client: client}, nil
}

func (t *Tracker) status(state string, track *Track, err error) {
	if t.OnStatus != nil {
		t.OnStatus(state, track, err)
	}
}

// Run retries metadata failures independently of the recording worker.
func (t *Tracker) Run(ctx context.Context) {
	defer t.client.CloseIdleConnections()
	defer t.status("stopped", nil, nil)
	backoff := time.Second
	for ctx.Err() == nil {
		t.status("connecting", nil, nil)
		started := time.Now()
		if err := t.readOnce(ctx); err != nil && ctx.Err() == nil {
			t.status("unavailable", nil, err)
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		timer := time.NewTimer(backoff)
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

func (t *Tracker) readOnce(ctx context.Context) error {
	// The field is set after NewTracker, so it is checked at use; the error
	// never includes the value, which may be a provider-issued token.
	if !useragent.Valid(t.UserAgent) {
		return errors.New("invalid metadata User-Agent")
	}
	ua := t.UserAgent
	if ua == "" {
		ua = UserAgent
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
		return errors.New("metadata connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("metadata stream returned an error")
	}
	interval, err := strconv.Atoi(resp.Header.Get("icy-metaint"))
	if err != nil || interval < 1 || interval > 16*1024*1024 {
		return errors.New("stream has no supported ICY metadata")
	}
	continuityStart := time.Now().UTC()
	epoch := func(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())/1e9 }
	result, err := t.DB.ExecContext(ctx, `INSERT INTO go_metadata_coverage(station_id,start_epoch,end_epoch) VALUES(?,?,?)`,
		t.Station, epoch(continuityStart), epoch(continuityStart))
	if err != nil {
		return errors.New("metadata coverage persistence failed")
	}
	coverageID, err := result.LastInsertId()
	if err != nil {
		return errors.New("metadata coverage persistence failed")
	}
	t.status("connected", nil, nil)
	lastCheckpoint := continuityStart
	return readICY(resp.Body, interval, func(track *Track) error {
		now := time.Now().UTC()
		if track != nil {
			_, err := Store(ctx, t.DB, t.Station, *track, now, continuityStart)
			if err != nil {
				return errors.New("metadata persistence failed")
			}
		}
		if track != nil || now.Sub(lastCheckpoint) >= 5*time.Second {
			if _, err := t.DB.ExecContext(ctx, "UPDATE go_metadata_coverage SET end_epoch=? WHERE id=?", epoch(now), coverageID); err != nil {
				return errors.New("metadata coverage persistence failed")
			}
			lastCheckpoint = now
		}
		if track != nil {
			t.status("connected", track, nil)
		}
		return nil
	})
}

// One writer of track titles per station: the station's own title reader
// (which reads ICY, in-stream tags and HLS tags) runs for every recording
// or tracking station, the only states this reader runs in. So this reader
// never stores titles; deciding by the other reader's momentary state
// gave two writers or none. cfg.TrackTitles is kept for stored
// configurations and has no effect.
package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/epg"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/streamfind"
)

// EPGConfig enables the programme guide. Fetcher is a separate safe fetcher
// (its private-network setting is OASA_EPG_ALLOW_PRIVATE and its User-Agent
// the scraping User-Agent or oasa-epg/1.0); FilesDir holds XMLTV files.
type EPGConfig struct {
	Fetcher   *streamfind.Fetcher
	Refresh   time.Duration
	DaysAhead int
	// RetryMax is the longest wait after failed fetches; 0 means 24 hours.
	RetryMax time.Duration
	FilesDir string
}

// epgRefreshPerPass is how many web sources one worker pass refreshes.
const (
	epgRefreshPerPass   = 4
	epgMaxDayRequests   = 15
	epgMaxSources       = 20
	epgProgrammeLimit   = 1000
	epgTimelineLimit    = 500
	epgObservationsKeep = 8 * 24 * time.Hour
	epgXMLTVLimit       = 128 << 20
	epgXMLTVTimeout     = 180 * time.Second
	epgDecompressLimit  = 512 << 20
)

// epgStamp is a fixed-width UTC time that sorts as text.
func epgStamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

type epgSource struct {
	ID, StationID                                 int64
	Station, Kind, Label, URL, UserAgent          string
	Config                                        json.RawMessage
	Enabled, Declared                             bool
	Priority, RefreshSeconds, Failures, LastCount int
	ETag, LastModified, ContentSHA256             string
	LastAttempt, LastSuccess, NextDue, LastError  string
	UpdatedAt                                     string
}

const epgSourceSelect = `SELECT s.id,s.station_id,st.name,s.kind,s.label,s.url,s.config,s.user_agent,s.enabled,s.declared,s.priority,
	s.refresh_seconds,s.failures,s.last_count,s.etag,s.last_modified,s.content_sha256,s.last_attempt,s.last_success,s.next_due,s.last_error,s.updated_at
	FROM go_epg_sources s JOIN stations st ON st.id=s.station_id `

func loadEPGSources(ctx context.Context, q rowQuerier, where string, args ...any) ([]epgSource, error) {
	rows, err := q.QueryContext(ctx, epgSourceSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []epgSource
	for rows.Next() {
		var src epgSource
		var config string
		if err := rows.Scan(&src.ID, &src.StationID, &src.Station, &src.Kind, &src.Label, &src.URL, &config, &src.UserAgent,
			&src.Enabled, &src.Declared, &src.Priority, &src.RefreshSeconds, &src.Failures, &src.LastCount, &src.ETag,
			&src.LastModified, &src.ContentSHA256, &src.LastAttempt, &src.LastSuccess, &src.NextDue, &src.LastError, &src.UpdatedAt); err != nil {
			return nil, err
		}
		src.Config = json.RawMessage(config)
		out = append(out, src)
	}
	return out, rows.Err()
}

// hlsRun is a running HLS ID3 reader of one source.
type hlsRun struct {
	cancel        context.CancelFunc
	station       int64
	url, config   string
	userAgent     string
	mu            sync.Mutex
	state, errMsg string
}

func (r *hlsRun) set(state string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state, r.errMsg = state, ""
	if err != nil {
		r.errMsg = epg.CleanText(err.Error(), 200)
	}
}

func (r *hlsRun) describe() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.errMsg != "" {
		return r.state + ": " + r.errMsg
	}
	return r.state
}

// RunEPG refreshes programme sources every tick: it starts and stops the HLS
// ID3 readers with their stations' recordings, derives programmes from
// observed titles and refreshes at most four due web sources. It returns
// nil when ctx ends, after stopping the readers.
func (s *Server) RunEPG(ctx context.Context, tick time.Duration) error {
	if s.EPG == nil {
		<-ctx.Done()
		return nil
	}
	if tick <= 0 {
		tick = time.Minute
	}
	timer := time.NewTicker(tick)
	defer timer.Stop()
	defer s.stopHLSTrackers()
	for {
		s.epgPass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

func (s *Server) epgPass(ctx context.Context) {
	s.superviseHLS(ctx)
	if err := s.deriveObserved(ctx); err != nil && ctx.Err() == nil {
		log.Printf("programme guide: deriving observed programmes failed: %v", err)
	}
	if err := s.refreshDue(ctx, s.epgPerPass()); err != nil && ctx.Err() == nil {
		log.Printf("programme guide: refresh failed: %v", err)
	}
}

func (s *Server) epgDefaultRefresh() time.Duration {
	if s.EPG != nil && s.EPG.Refresh > 0 {
		return s.EPG.Refresh
	}
	return 6 * time.Hour
}

func (s *Server) epgRetryMax() time.Duration {
	if s.EPG == nil {
		return 24 * time.Hour
	}
	return orDefault(s.EPG.RetryMax, 24*time.Hour)
}

// scheduleNext is the next refresh time: the source's interval (or def)
// after a success, 15 minutes doubling per failure up to longest after a
// failure, each with ±10% jitter.
func scheduleNext(src epgSource, ok bool, now time.Time, def, longest time.Duration) time.Time {
	interval := def
	if src.RefreshSeconds > 0 {
		interval = time.Duration(src.RefreshSeconds) * time.Second
	}
	if !ok {
		failures := max(src.Failures, 1)
		interval = min(15*time.Minute<<min(failures-1, 10), longest)
	}
	jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(interval))
	return now.Add(interval + jitter)
}

// refreshResult is what one refresh found.
type refreshResult struct {
	count                   int
	unchanged               bool
	etag, lastModified, sha string
	warnings                []string
	programmes              []epg.Programme
	channels                []epg.Channel
	replaceFrom             time.Time // see storeProgrammes
}

func (s *Server) refreshDue(ctx context.Context, limit int) error {
	if s.EPG == nil {
		return nil
	}
	now := s.clock()
	sources, err := loadEPGSources(ctx, s.DB, `WHERE s.enabled=1 AND s.kind IN ('jsonld','ics','html','xmltv')
		AND (s.next_due='' OR s.next_due<=?) AND `+stationActive("s.station_id")+` ORDER BY s.next_due,s.id LIMIT ?`, epgStamp(now), limit)
	if err != nil {
		return err
	}
	cache := &epgFetchCache{dir: s.EPG.FilesDir, entries: map[string]*epgFetched{}}
	defer cache.close()
	// OASA_EPG_PARALLEL groups run at once; sources sharing an XMLTV
	// download stay in one group, in order.
	return s.refreshGroups(ctx, epgGroups(sources), func(src epgSource) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		result, err := s.refreshSource(ctx, src, cache, false)
		if err == nil && !result.unchanged {
			err = s.storeRefresh(ctx, src, result, now)
		}
		return s.recordRefresh(ctx, src, result, err, now)
	})
}

// storeRefresh stores a refresh's programmes in one transaction. When the
// source was edited or deleted since src was loaded, nothing is stored, and
// recordRefresh changes nothing either: the source stays due as the edit left
// it.
func (s *Server) storeRefresh(ctx context.Context, src epgSource, result refreshResult, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var unedited bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM go_epg_sources WHERE id=? AND updated_at=?)`,
		src.ID, src.UpdatedAt).Scan(&unedited); err != nil || !unedited {
		return err
	}
	if _, err := storeProgrammes(ctx, tx, src, result.programmes, now, false, result.replaceFrom); err != nil {
		return err
	}
	return tx.Commit()
}

// recordRefresh saves the outcome and schedules the next refresh, unless the
// source was edited since src was loaded.
func (s *Server) recordRefresh(ctx context.Context, src epgSource, result refreshResult, cause error, now time.Time) error {
	if cause != nil {
		src.Failures++
		_, err := s.DB.ExecContext(ctx, `UPDATE go_epg_sources SET failures=?,last_error=?,last_attempt=?,next_due=? WHERE id=? AND updated_at=?`,
			src.Failures, shortEPGError(cause), epgStamp(now), epgStamp(scheduleNext(src, false, now, s.epgDefaultRefresh(), s.epgRetryMax())), src.ID, src.UpdatedAt)
		return err
	}
	src.Failures = 0
	count := result.count
	if result.unchanged {
		count = src.LastCount
	}
	etag, modified, sha := result.etag, result.lastModified, result.sha
	if result.unchanged {
		if etag == "" {
			etag = src.ETag
		}
		if modified == "" {
			modified = src.LastModified
		}
		if sha == "" {
			sha = src.ContentSHA256
		}
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE go_epg_sources SET failures=0,last_error='',last_attempt=?,last_success=?,last_count=?,
		etag=?,last_modified=?,content_sha256=?,next_due=? WHERE id=? AND updated_at=?`, epgStamp(now), epgStamp(now), count, etag, modified, sha,
		epgStamp(scheduleNext(src, true, now, s.epgDefaultRefresh(), s.epgRetryMax())), src.ID, src.UpdatedAt)
	return err
}

// shortEPGError is a short message for last_error and the test button. It
// never contains the source address, which may carry a provider token.
func shortEPGError(err error) string {
	var configErr *epg.ConfigError
	switch {
	case errors.Is(err, streamfind.ErrBlockedAddress):
		return "the address is not on the public internet"
	case errors.Is(err, streamfind.ErrTooLarge), errors.Is(err, epg.ErrTooLarge):
		return "the response is too large"
	case errors.Is(err, epg.ErrNoProgrammes):
		return "no programmes were found"
	case errors.Is(err, context.DeadlineExceeded):
		return "the request timed out"
	case errors.As(err, &configErr):
		return configErr.Message
	}
	message := err.Error()
	if i := strings.IndexAny(message, "?#"); i >= 0 {
		message = message[:i]
	}
	return epg.CleanText(message, 200)
}

// sourceZone is the zone for times without an offset: the source's own,
// then the station's, then UTC.
func sourceZone(ctx context.Context, q rowQuerier, src epgSource) *time.Location {
	if loc := epg.LoadZone(epg.Timezone(src.Config)); loc != nil {
		return loc
	}
	if _, loc, err := loadStationZone(ctx, q, src.StationID); err == nil && loc != nil {
		return loc
	}
	return time.UTC
}

// epgWindow is the span a refresh keeps: from a day ago to the end of the
// last day ahead (in loc).
func (s *Server) epgWindow(now time.Time, loc *time.Location) (epg.Window, []time.Time) {
	daysAhead := 2
	if s.EPG != nil {
		daysAhead = min(max(s.EPG.DaysAhead, 0), 14)
	}
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	var days []time.Time
	for d := 0; d <= daysAhead && len(days) < epgMaxDayRequests; d++ {
		days = append(days, today.AddDate(0, 0, d))
	}
	return epg.Window{From: now.Add(-24 * time.Hour), To: today.AddDate(0, 0, daysAhead+1)}, days
}

// windowMark ends the stored content hash of a source with the window it was
// parsed for. An unchanged document is skipped only while that window is
// still the current one: after midnight, or with more days ahead or another
// time zone, the same document holds programmes that were never stored.
func windowMark(window epg.Window) string { return "@" + window.To.Format(time.RFC3339) }

// repeatedMark follows the window of an undated page that was read for today
// although it had not changed since an earlier day. The site may only be late,
// so the next page of the day also replaces the started programmes that came
// from it.
const repeatedMark = "~"

func (s *Server) epgFetcher() (*streamfind.Fetcher, error) {
	if s.EPG == nil || s.EPG.Fetcher == nil {
		return nil, errors.New("the programme guide is turned off")
	}
	return s.EPG.Fetcher, nil
}

// refreshSource fetches and parses one web source without storing it. With
// test set it also collects warnings and XMLTV channels and ignores the
// conditional-request state.
func (s *Server) refreshSource(ctx context.Context, src epgSource, cache *epgFetchCache, test bool) (refreshResult, error) {
	fetcher, err := s.epgFetcher()
	if err != nil {
		return refreshResult{}, err
	}
	now := s.clock()
	loc := sourceZone(ctx, s.DB, src)
	window, days := s.epgWindow(now, loc)
	if src.Kind == "xmltv" {
		return s.refreshXMLTV(ctx, src, cache, window, loc, test)
	}
	type page struct {
		address string
		day     time.Time
	}
	var pages []page
	if epg.HasDatePlaceholder(src.URL) {
		for _, day := range days {
			address, _ := epg.ExpandURL(src.URL, day)
			pages = append(pages, page{address, day})
		}
	} else {
		pages = []page{{src.URL, days[0]}}
	}
	mark := windowMark(window)
	stored, repeated := strings.CutSuffix(src.ContentSHA256, repeatedMark)
	conditional := len(pages) == 1 && !test && strings.HasSuffix(stored, mark)
	hash := sha256.New()
	var result refreshResult
	var encodingErr error
	var bodies [][]byte
	for i, p := range pages {
		opt := streamfind.FetchOptions{UserAgent: src.UserAgent, Accept: epgAccept(src.Kind)}
		if conditional {
			opt.ETag, opt.LastModified = src.ETag, src.LastModified
		}
		doc, err := fetcher.Fetch(ctx, p.address, opt)
		if err != nil {
			if i == 0 {
				return result, err
			}
			result.warnings = append(result.warnings, fmt.Sprintf("day %s could not be read: %s", p.day.Format("2006-01-02"), shortEPGError(err)))
			bodies = append(bodies, nil)
			continue
		}
		if doc.NotModified {
			return refreshResult{unchanged: true, etag: doc.ETag, lastModified: doc.LastModified}, nil
		}
		if len(pages) == 1 {
			result.etag, result.lastModified = doc.ETag, doc.LastModified
		}
		hash.Write(doc.Body)
		hash.Write([]byte{0})
		text, err := epg.DecodePage(doc.Body, doc.Charset)
		if err != nil && encodingErr == nil {
			encodingErr = err
			result.warnings = append(result.warnings, shortEPGError(err))
		}
		bodies = append(bodies, text)
	}
	content := hex.EncodeToString(hash.Sum(nil))
	result.sha = content + mark
	if !test && result.sha == stored {
		result.sha, result.unchanged = src.ContentSHA256, true
		return result, nil
	}
	var list []epg.Programme
	for i, body := range bodies {
		if body == nil {
			continue
		}
		var found []epg.Programme
		var err error
		switch src.Kind {
		case "jsonld":
			found, err = epg.ParseJSONLD(body, loc)
		case "ics":
			var warnings []string
			found, warnings, err = epg.ParseICS(body, loc, window)
			result.warnings = append(result.warnings, warnings...)
		case "html":
			var cfg epg.HTMLConfig
			if err := json.Unmarshal(src.Config, &cfg); err != nil {
				return result, err
			}
			found, err = epg.ParseHTML(body, cfg, pages[i].day, loc)
			if cfg.Undated() && !epg.HasDatePlaceholder(src.URL) {
				same, readToday := strings.HasPrefix(stored, content), src.LastSuccess >= epgStamp(days[0])
				if same && (repeated || !readToday) {
					result.sha += repeatedMark
				} else if !same && repeated && readToday {
					result.replaceFrom = days[0]
				}
			}
		default:
			return result, errors.New("unknown source type")
		}
		if err != nil && !errors.Is(err, epg.ErrNoProgrammes) {
			return result, err
		}
		list = append(list, found...)
	}
	result, err = finishRefresh(result, src, list, window)
	if encodingErr != nil && errors.Is(err, epg.ErrNoProgrammes) {
		err = encodingErr
	}
	return result, err
}

func finishRefresh(result refreshResult, src epgSource, list []epg.Programme, window epg.Window) (refreshResult, error) {
	for i := range list {
		list[i].SourceKind, list[i].SourceLabel, list[i].Priority = src.Kind, src.Label, src.Priority
	}
	list = epg.Normalize(list, window)
	if len(list) == 0 {
		return result, epg.ErrNoProgrammes
	}
	result.programmes, result.count = list, len(list)
	return result, nil
}

func epgAccept(kind string) string {
	switch kind {
	case "ics":
		return "text/calendar,text/plain;q=0.8,*/*;q=0.5"
	case "xmltv":
		return "application/xml,text/xml,application/gzip,*/*;q=0.5"
	}
	return "text/html,application/xhtml+xml,*/*;q=0.5"
}

// epgFetched is one XMLTV download shared by the sources of a pass.
type epgFetched struct {
	path               string
	notModified        bool
	requestETag        string
	etag, lastModified string
	err                error
}

type epgFetchCache struct {
	dir     string
	entries map[string]*epgFetched
	// mu guards entries when sources refresh in parallel.
	mu sync.Mutex
}

func (c *epgFetchCache) close() {
	for _, entry := range c.entries {
		if entry.path != "" {
			os.Remove(entry.path)
		}
	}
}

// download fetches an XMLTV URL once per pass into a temporary file.
func (c *epgFetchCache) download(ctx context.Context, fetcher *streamfind.Fetcher, src epgSource, conditional bool) *epgFetched {
	key := src.URL + "\x00" + src.UserAgent
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && (!entry.notModified || conditional && entry.requestETag == src.ETag) {
		c.mu.Unlock()
		return entry
	}
	entry := &epgFetched{}
	if old := c.entries[key]; old != nil && old.path != "" {
		os.Remove(old.path)
	}
	c.entries[key] = entry
	c.mu.Unlock()
	opt := streamfind.FetchOptions{UserAgent: src.UserAgent, Accept: epgAccept("xmltv"), Limit: epgXMLTVLimit, Timeout: epgXMLTVTimeout}
	if conditional {
		opt.ETag, opt.LastModified = src.ETag, src.LastModified
		entry.requestETag = src.ETag
	}
	doc, body, err := fetcher.Open(ctx, src.URL, opt)
	if err != nil {
		entry.err = err
		return entry
	}
	entry.etag, entry.lastModified = doc.ETag, doc.LastModified
	if doc.NotModified {
		entry.notModified = true
		return entry
	}
	defer body.Close()
	file, err := os.CreateTemp(c.dir, ".xmltv-*.tmp")
	if err != nil {
		entry.err = err
		return entry
	}
	entry.path = file.Name()
	if _, err := io.Copy(file, body); err != nil {
		file.Close()
		entry.err = err
		return entry
	}
	if err := file.Close(); err != nil {
		entry.err = err
	}
	return entry
}

// openXMLTVFile opens a guide file in FilesDir; symbolic links and other
// non-regular files are refused.
func (s *Server) openXMLTVFile(name string) (*os.File, error) {
	if s.EPG == nil || s.EPG.FilesDir == "" {
		return nil, errors.New("the epg folder is not available")
	}
	if filepath.Base(name) != name || strings.HasPrefix(name, ".") {
		return nil, errors.New("invalid file name")
	}
	path := filepath.Join(s.EPG.FilesDir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, errors.New("the file does not exist in the epg folder")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the file is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("the file cannot be read")
	}
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		file.Close()
		return nil, errors.New("the file changed while it was opened")
	}
	return file, nil
}

// xmltvReader decompresses gzip data (detected by its magic bytes) and
// bounds the decompressed size.
func xmltvReader(r io.Reader) (io.Reader, error) {
	buffered := bufio.NewReader(r)
	head, _ := buffered.Peek(2)
	if len(head) == 2 && head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, errors.New("invalid gzip data")
		}
		return &boundedReader{r: gz, left: epgDecompressLimit}, nil
	}
	return buffered, nil
}

type boundedReader struct {
	r    io.Reader
	left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, epg.ErrTooLarge
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
}

func (s *Server) refreshXMLTV(ctx context.Context, src epgSource, cache *epgFetchCache, window epg.Window, loc *time.Location, test bool) (refreshResult, error) {
	var cfg epg.XMLTVConfig
	if err := json.Unmarshal(src.Config, &cfg); err != nil {
		return refreshResult{}, err
	}
	var result refreshResult
	mark := windowMark(window)
	var file *os.File
	var err error
	if cfg.File != "" {
		file, err = s.openXMLTVFile(cfg.File)
	} else {
		fetcher, ferr := s.epgFetcher()
		if ferr != nil {
			return result, ferr
		}
		entry := cache.download(ctx, fetcher, src, !test && strings.HasSuffix(src.ContentSHA256, mark))
		if entry.err != nil {
			return result, entry.err
		}
		result.etag, result.lastModified = entry.etag, entry.lastModified
		if entry.notModified {
			result.unchanged = true
			return result, nil
		}
		file, err = os.Open(entry.path)
	}
	if err != nil {
		return result, err
	}
	defer file.Close()
	hash := sha256.New()
	reader, err := xmltvReader(io.TeeReader(file, hash))
	if err != nil {
		return result, err
	}
	if test {
		data, err := io.ReadAll(&boundedReader{r: reader, left: epgDecompressLimit})
		if err != nil {
			return result, err
		}
		channels, _ := epg.XMLTVChannels(bytes.NewReader(data), 200)
		result.channels = channels
		reader = bytes.NewReader(data)
	}
	list, err := epg.ParseXMLTV(reader, cfg.Channel, cfg.Language, loc, window)
	if err != nil {
		return result, err
	}
	// Hash the rest of the file too, so the skip compares whole files.
	if _, err := io.Copy(hash, file); err != nil {
		return result, err
	}
	result.sha = hex.EncodeToString(hash.Sum(nil)) + mark
	if !test && result.sha == src.ContentSHA256 {
		result.unchanged = true
		return result, nil
	}
	return finishRefresh(result, src, list, window)
}

// storeProgrammes upserts list for src on (source, external ID) and removes
// stale rows of this source. For announced sources only future programmes
// inside the batch's [first start, last start] range that this refresh did
// not touch are removed; programmes that started are never deleted. Only when
// staleFrom is set, because the rows from then on were read from a repeated
// page, those overlapping the batch's hours go even if they started, except
// ones with a stored summary, translation or answer. For derived sources
// (derived=true) every row from staleFrom on that was not produced again is
// removed. It returns how many rows were removed.
func storeProgrammes(ctx context.Context, tx *sql.Tx, src epgSource, list []epg.Programme, now time.Time, derived bool, staleFrom time.Time) (int, error) {
	pass := now.UTC().Format(time.RFC3339Nano) + "#" + fmt.Sprint(rand.Int64())
	stamp := now.UTC().Format(time.RFC3339Nano)
	// The search index reads changes in the order of updated_at, so it is the
	// time of this transaction; now is from before a download.
	changed := time.Now().UTC().Format(time.RFC3339Nano)
	var first, last, end time.Time
	for i, p := range list {
		if i == 0 || p.Start.Before(first) {
			first = p.Start
		}
		if i == 0 || p.Start.After(last) {
			last = p.Start
		}
		if p.End.After(end) {
			end = p.End
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO go_epg_programmes(station_id,source_id,source_kind,source_label,priority,external_id,
			title,subtitle,description,category,url,start_epoch,end_epoch,start_time,end_time,end_estimated,observed,first_seen,updated_at,refresh_pass)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(source_id,external_id) DO UPDATE SET updated_at=CASE WHEN station_id=excluded.station_id AND title=excluded.title
			AND subtitle=excluded.subtitle AND description=excluded.description AND category=excluded.category AND url=excluded.url
			AND start_epoch=excluded.start_epoch AND end_epoch=excluded.end_epoch THEN updated_at ELSE excluded.updated_at END,
			refresh_pass=excluded.refresh_pass,station_id=excluded.station_id,source_kind=excluded.source_kind,
			source_label=excluded.source_label,priority=excluded.priority,title=excluded.title,subtitle=excluded.subtitle,
			description=excluded.description,category=excluded.category,url=excluded.url,start_epoch=excluded.start_epoch,
			end_epoch=excluded.end_epoch,start_time=excluded.start_time,end_time=excluded.end_time,end_estimated=excluded.end_estimated,
			observed=excluded.observed`,
			src.StationID, src.ID, src.Kind, src.Label, src.Priority, p.ExternalID, p.Title, p.Subtitle, p.Description, p.Category, p.URL,
			epochSeconds(p.Start), epochSeconds(p.End), p.Start.UTC().Format(time.RFC3339Nano), p.End.UTC().Format(time.RFC3339Nano),
			p.EndEstimated, p.Observed, stamp, changed, pass)
		if err != nil {
			return 0, err
		}
	}
	var replaced int64
	if !derived && !staleFrom.IsZero() {
		result, err := tx.ExecContext(ctx, `DELETE FROM go_epg_programmes WHERE source_id=? AND start_epoch>=? AND start_epoch<?
			AND end_epoch>? AND refresh_pass<>? AND NOT EXISTS (SELECT 1 FROM go_llm_results r WHERE r.ref='programme:'||go_epg_programmes.id)`,
			src.ID, epochSeconds(staleFrom), epochSeconds(end), epochSeconds(first), pass)
		if err != nil {
			return 0, err
		}
		if replaced, err = result.RowsAffected(); err != nil {
			return 0, err
		}
	}
	var result sql.Result
	var err error
	switch {
	case derived:
		result, err = tx.ExecContext(ctx, `DELETE FROM go_epg_programmes WHERE source_id=? AND start_epoch>=? AND refresh_pass<>?`,
			src.ID, epochSeconds(staleFrom), pass)
	case len(list) > 0:
		result, err = tx.ExecContext(ctx, `DELETE FROM go_epg_programmes WHERE source_id=? AND start_epoch>? AND start_epoch>=?
			AND start_epoch<=? AND refresh_pass<>?`, src.ID, epochSeconds(now), epochSeconds(first), epochSeconds(last), pass)
	default:
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return int(replaced + removed), err
}

// streamRules returns the rules and look-back of a stream or hls_id3
// source. An hls_id3 source reading a TXXX frame without rules makes each
// distinct value a programme (marker mode).
func streamRules(src epgSource) ([]epg.StreamRule, time.Duration, error) {
	switch src.Kind {
	case "stream":
		var cfg epg.StreamConfig
		if err := json.Unmarshal(src.Config, &cfg); err != nil {
			return nil, 0, err
		}
		hours := cfg.BackfillHours
		if hours <= 0 {
			hours = epg.DefaultBackfillHours
		}
		return cfg.Rules, time.Duration(hours) * time.Hour, nil
	case "hls_id3":
		var cfg epg.HLSConfig
		if err := json.Unmarshal(src.Config, &cfg); err != nil {
			return nil, 0, err
		}
		rules := cfg.Rules
		if len(rules) == 0 {
			rules = []epg.StreamRule{{Pattern: `(?s)^(.+)$`, Title: "$1", Mode: "marker", MaxMinutes: epg.DefaultMaxMinutes}}
		}
		return rules, epg.DefaultBackfillHours * time.Hour, nil
	}
	return nil, 0, errors.New("not a derived source")
}

// observations returns the values of a derived source in [from, to] and
// the metadata coverage of its station.
func observations(ctx context.Context, q rowQuerier, src epgSource, from, to time.Time) ([]epg.Observation, []epg.Coverage, error) {
	query := `SELECT timestamp_epoch,raw_text FROM metadata_logs WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<=?
		ORDER BY timestamp_epoch,id LIMIT 20000`
	owner := src.StationID
	if src.Kind == "hls_id3" {
		query = `SELECT at_epoch,value FROM go_epg_observations WHERE source_id=? AND at_epoch>=? AND at_epoch<=?
			ORDER BY at_epoch,id LIMIT 20000`
		owner = src.ID
	}
	rows, err := q.QueryContext(ctx, query, owner, epochSeconds(from), epochSeconds(to))
	if err != nil {
		return nil, nil, err
	}
	var obs []epg.Observation
	for rows.Next() {
		var at float64
		var value string
		if err := rows.Scan(&at, &value); err != nil {
			rows.Close()
			return nil, nil, err
		}
		obs = append(obs, epg.Observation{At: epochTime(at), Value: value})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	rows, err = q.QueryContext(ctx, `SELECT start_epoch,end_epoch FROM go_metadata_coverage WHERE station_id=? AND end_epoch>=? AND start_epoch<=?
		ORDER BY start_epoch,id LIMIT 20000`, src.StationID, epochSeconds(from), epochSeconds(to))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var cover []epg.Coverage
	for rows.Next() {
		var a, b float64
		if err := rows.Scan(&a, &b); err != nil {
			return nil, nil, err
		}
		cover = append(cover, epg.Coverage{Start: epochTime(a), End: epochTime(b)})
	}
	return obs, cover, rows.Err()
}

// deriveSource computes the programmes of a stream or hls_id3 source over
// its look-back window. ok is false when the window has no observations, so
// nothing may be deleted.
func deriveSource(ctx context.Context, q rowQuerier, src epgSource, now time.Time) ([]epg.Programme, time.Time, bool, error) {
	rules, backfill, err := streamRules(src)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	windowStart := now.Add(-backfill)
	obs, cover, err := observations(ctx, q, src, windowStart.Add(-epg.MaxRuleLength(rules)), now)
	if err != nil {
		return nil, windowStart, false, err
	}
	inWindow := false
	for _, o := range obs {
		if !o.At.Before(windowStart) {
			inWindow = true
			break
		}
	}
	if !inWindow {
		return nil, windowStart, false, nil
	}
	var list []epg.Programme
	for _, p := range epg.Derive(obs, cover, rules, now) {
		if !p.Start.Before(windowStart) {
			p.SourceKind, p.SourceLabel, p.Priority = src.Kind, src.Label, src.Priority
			list = append(list, p)
		}
	}
	return epg.Normalize(list, epg.Window{}), windowStart, true, nil
}

// deriveObserved recomputes the programmes of every enabled stream and
// hls_id3 source. Windows without observations are left unchanged.
func (s *Server) deriveObserved(ctx context.Context) error {
	sources, err := loadEPGSources(ctx, s.DB, `WHERE s.enabled=1 AND s.kind IN ('stream','hls_id3') AND `+stationActive("s.station_id")+` ORDER BY s.id`)
	if err != nil {
		return err
	}
	now := s.clock()
	var failures []error
	for _, src := range sources {
		if src.Kind == "hls_id3" {
			if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_epg_observations WHERE source_id=? AND at_epoch<?`,
				src.ID, epochSeconds(now.Add(-epgObservationsKeep))); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		list, staleFrom, ok, err := deriveSource(ctx, s.DB, src, now)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !ok {
			continue
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		_, err = storeProgrammes(ctx, tx, src, list, now, true, staleFrom)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE go_epg_sources SET last_attempt=?,last_success=?,last_count=?,last_error='',failures=0 WHERE id=?`,
				epgStamp(now), epgStamp(now), len(list), src.ID)
		}
		if err == nil {
			err = tx.Commit()
		}
		tx.Rollback()
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// hlsFetch reads HLS playlists (which must start with #EXTM3U) and segment
// heads through the EPG's safe fetcher with the given User-Agent.
func (s *Server) hlsFetch(ua string) metadata.FetchFunc {
	return func(ctx context.Context, address string, rangeEnd int64) ([]byte, string, error) {
		fetcher, err := s.epgFetcher()
		if err != nil {
			return nil, "", err
		}
		// Following a station's stream is not scraping: no per-host rate.
		ctx = streamfind.WithoutHostLimit(ctx)
		opt := streamfind.FetchOptions{UserAgent: ua, Timeout: 20 * time.Second, RangeEnd: rangeEnd}
		if rangeEnd > 0 {
			doc, err := fetcher.Fetch(ctx, address, opt)
			if err != nil {
				return nil, "", err
			}
			return doc.Body, doc.URL, nil
		}
		opt.Limit = 1 << 20
		opt.Accept = "application/vnd.apple.mpegurl,application/x-mpegurl,*/*;q=0.5"
		doc, body, err := fetcher.Open(ctx, address, opt)
		if err != nil {
			return nil, "", err
		}
		defer body.Close()
		buffered := bufio.NewReader(body)
		head, _ := buffered.Peek(16)
		if !strings.Contains(strings.TrimPrefix(string(head), "\xef\xbb\xbf"), "#EXTM3U") {
			// A continuous stream (e.g. Icecast) is not read any further.
			return nil, "", metadata.ErrNotPlaylist
		}
		data, err := io.ReadAll(buffered)
		if err != nil {
			if errors.Is(err, streamfind.ErrTooLarge) {
				return nil, "", metadata.ErrNotPlaylist
			}
			return nil, "", err
		}
		return data, doc.URL, nil
	}
}

type hlsWanted struct {
	src       epgSource
	streamURL string
	stationUA string
}

// superviseHLS runs one HLS ID3 reader per enabled hls_id3 source whose
// station is recording, and stops the others.
func (s *Server) superviseHLS(ctx context.Context) {
	if s.EPG == nil || ctx.Err() != nil {
		return
	}
	sources, err := loadEPGSources(ctx, s.DB, `WHERE s.enabled=1 AND s.kind='hls_id3' AND `+stationActive("s.station_id")+` ORDER BY s.id`)
	if err != nil {
		log.Printf("programme guide: HLS sources: %v", err)
		return
	}
	wanted := map[int64]hlsWanted{}
	for _, src := range sources {
		if s.Recorders == nil {
			continue
		}
		if state, _, _ := s.Recorders.Snapshot(src.StationID); state != "recording" && state != recorder.StateTracking {
			continue
		}
		var streamURL, stationUA string
		if err := s.DB.QueryRowContext(ctx, `SELECT s.stream_url,COALESCE(o.user_agent,'') FROM stations s
			LEFT JOIN go_station_options o ON o.station_id=s.id WHERE s.id=?`, src.StationID).Scan(&streamURL, &stationUA); err != nil {
			continue
		}
		wanted[src.ID] = hlsWanted{src: src, streamURL: streamURL, stationUA: stationUA}
	}
	s.epgMu.Lock()
	defer s.epgMu.Unlock()
	if s.epgTrackers == nil {
		s.epgTrackers = map[int64]*hlsRun{}
	}
	for id, run := range s.epgTrackers {
		want, ok := wanted[id]
		if !ok || want.streamURL != run.url || string(want.src.Config) != run.config || hlsAgent(want) != run.userAgent {
			run.cancel()
			delete(s.epgTrackers, id)
		}
	}
	for id, want := range wanted {
		if _, running := s.epgTrackers[id]; running {
			continue
		}
		s.startHLS(ctx, id, want)
	}
}

// hlsAgent is the User-Agent of an HLS ID3 reader: the station's (it talks
// to the stream server), else the source's, else the EPG fetcher's.
func hlsAgent(want hlsWanted) string {
	if want.stationUA != "" {
		return want.stationUA
	}
	return want.src.UserAgent
}

// startHLS starts a reader; s.epgMu is held.
func (s *Server) startHLS(ctx context.Context, id int64, want hlsWanted) {
	var cfg epg.HLSConfig
	if err := json.Unmarshal(want.src.Config, &cfg); err != nil {
		return
	}
	// One writer of track titles per station: the station's own title reader
	// (ICY, in-stream tags and HLS tags) runs for every recording or tracking
	// station, the only states this reader runs in. So this reader never
	// stores titles; deciding by the other reader's momentary state gave two
	// writers or none. cfg.TrackTitles is kept for stored configurations and
	// has no effect.
	runCtx, cancel := context.WithCancel(ctx)
	run := &hlsRun{cancel: cancel, station: want.src.StationID, url: want.streamURL, config: string(want.src.Config),
		userAgent: hlsAgent(want), state: "starting"}
	sourceID := want.src.ID
	tracker := &metadata.HLSTracker{DB: s.DB, Station: want.src.StationID, URL: want.streamURL, Fetch: s.hlsFetch(run.userAgent),
		StoreTracks: false, Frame: cfg.Frame, OnStatus: run.set,
		OnFrame: func(at time.Time, value string) error {
			return s.recordObservation(context.Background(), sourceID, at, value)
		}}
	s.epgTrackers[id] = run
	s.epgWG.Add(1)
	go s.runHLS(runCtx, id, run, tracker)
}

// runHLS runs one reader until ctx ends. One that panics is forgotten, so
// that the next pass starts a new one.
func (s *Server) runHLS(ctx context.Context, id int64, run *hlsRun, reader interface{ Run(context.Context) }) {
	defer s.epgWG.Done()
	defer func() {
		if p := recover(); p != nil {
			log.Printf("programme guide: HLS reader of source %d: panic: %v\n%s", id, p, debug.Stack())
			run.cancel()
			s.epgMu.Lock()
			defer s.epgMu.Unlock()
			if s.epgTrackers[id] == run {
				delete(s.epgTrackers, id)
			}
		}
	}()
	reader.Run(ctx)
}

// recordObservation stores a changed ID3 frame value of an hls_id3 source.
func (s *Server) recordObservation(ctx context.Context, sourceID int64, at time.Time, value string) error {
	value = epg.CleanText(value, 1024)
	var last string
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM go_epg_observations WHERE source_id=? ORDER BY at_epoch DESC,id DESC LIMIT 1`,
		sourceID).Scan(&last)
	if err == nil && last == value {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO go_epg_observations(source_id,at_epoch,value) VALUES(?,?,?)`, sourceID, epochSeconds(at), value)
	return err
}

func (s *Server) stopHLSTrackers() {
	s.epgMu.Lock()
	for id, run := range s.epgTrackers {
		run.cancel()
		delete(s.epgTrackers, id)
	}
	s.epgMu.Unlock()
	s.epgWG.Wait()
}

// trackerState describes the HLS reader of a source for the source list.
func (s *Server) trackerState(src epgSource) string {
	if src.Kind != "hls_id3" {
		return ""
	}
	s.epgMu.Lock()
	run := s.epgTrackers[src.ID]
	s.epgMu.Unlock()
	if run == nil {
		return "stopped"
	}
	return run.describe()
}

// loadProgrammes returns the programmes of a station overlapping [from, to),
// merged across sources unless all is set, at most limit (truncated reports
// more).
func loadProgrammes(ctx context.Context, q rowQuerier, station int64, from, to time.Time, merged bool, limit int) ([]epg.Programme, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,COALESCE(source_id,0),source_kind,source_label,priority,external_id,title,subtitle,
		description,category,url,start_epoch,end_epoch,end_estimated,observed FROM go_epg_programmes
		WHERE station_id=? AND end_epoch>? AND start_epoch<? ORDER BY start_epoch,priority,id LIMIT ?`,
		station, epochSeconds(from), epochSeconds(to), 5*limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var list []epg.Programme
	for rows.Next() {
		var p epg.Programme
		var start, end float64
		if err := rows.Scan(&p.ID, &p.SourceID, &p.SourceKind, &p.SourceLabel, &p.Priority, &p.ExternalID, &p.Title, &p.Subtitle,
			&p.Description, &p.Category, &p.URL, &start, &end, &p.EndEstimated, &p.Observed); err != nil {
			return nil, false, err
		}
		p.Start, p.End = epochTime(start), epochTime(end)
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(list) > 5*limit
	if truncated {
		list = list[:5*limit]
	}
	if merged {
		list = epg.Merge(list)
	}
	if len(list) > limit {
		list, truncated = list[:limit], true
	}
	return list, truncated, nil
}

// programmeAt returns the merged programme playing at at, or nil. When
// several cover it, the one with the best priority wins, then the one that
// started last (the most specific).
func programmeAt(ctx context.Context, q rowQuerier, station int64, at time.Time) (*epg.Programme, error) {
	list, _, err := loadProgrammes(ctx, q, station, at.Add(-epg.MaxDuration), at.Add(epg.MaxDuration), true, epgProgrammeLimit)
	if err != nil {
		return nil, err
	}
	var best *epg.Programme
	for i := range list {
		p := &list[i]
		if at.Before(p.Start) || !at.Before(p.End) {
			continue
		}
		if best == nil || p.Priority < best.Priority || p.Priority == best.Priority && p.Start.After(best.Start) {
			best = p
		}
	}
	return best, nil
}

// recordedCoverage is how much of [start, end) is recorded and when the
// first recorded audio in it begins (zero if none). segments must be sorted
// by start.
func recordedCoverage(segments []archive.Segment, start, end time.Time) (time.Duration, time.Time) {
	var relevant []archive.Segment
	for _, segment := range segments {
		if segment.End.After(start) && segment.Start.Before(end) {
			relevant = append(relevant, segment)
		}
	}
	bands, _ := archive.Coverage(relevant, nil, start, end)
	var first time.Time
	if len(bands) > 0 {
		first = bands[0].Start
	}
	return archive.RecordedDuration(bands), first
}

// firstRecordedPart is the end of the part of a range that can be clipped
// from first, its first recorded audio: the last end of a segment up to
// which archive.Resolve finds no gap and no more segments than a clip may
// have.
func firstRecordedPart(segments []archive.Segment, first, end time.Time) time.Time {
	var relevant []archive.Segment
	var ends []time.Time
	for _, segment := range segments {
		if !segment.End.After(first) || !segment.Start.Before(end) {
			continue
		}
		relevant = append(relevant, segment)
		if segment.End.Before(end) {
			ends = append(ends, segment.End)
		} else {
			ends = append(ends, end)
		}
	}
	slices.SortFunc(ends, time.Time.Compare)
	n := sort.Search(len(ends), func(i int) bool {
		spans, err := archive.Resolve(relevant, first, ends[i])
		return err != nil || len(spans) > 256
	})
	if n == 0 {
		return first
	}
	return ends[n-1]
}

// programmeJSON is the API form of a programme.
func programmeJSON(p epg.Programme, segments []archive.Segment) map[string]any {
	recorded, first := recordedCoverage(segments, p.Start, p.End)
	var firstAudio any
	if !first.IsZero() {
		firstAudio = first.UTC().Format(time.RFC3339Nano)
	}
	var source any
	if p.SourceID > 0 {
		source = p.SourceID
	}
	return map[string]any{"id": p.ID, "source_id": source, "source_kind": p.SourceKind, "source_label": p.SourceLabel,
		"title": p.Title, "subtitle": p.Subtitle, "description": p.Description, "category": p.Category, "url": p.URL,
		"start_time": p.Start.UTC().Format(time.RFC3339Nano), "end_time": p.End.UTC().Format(time.RFC3339Nano),
		"end_estimated": p.EndEstimated, "observed": p.Observed, "recorded_seconds": recorded.Seconds(),
		"duration_seconds": p.End.Sub(p.Start).Seconds(), "first_audio_time": firstAudio}
}

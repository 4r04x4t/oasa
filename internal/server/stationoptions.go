package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/useragent"
)

// Per-station options live in the side table go_station_options, one row per
// station row (extra streams included). A missing row, or '' in a column,
// means the default, so legacy databases keep their behaviour unchanged.
// Later options are added as columns of this table.

// invalidUserAgent is the API error for a User-Agent that is too long or not
// printable ASCII. It never contains the value.
const invalidUserAgent = "Invalid User-Agent: use at most 256 printable ASCII characters, without line breaks"

type stationOptions struct {
	// UserAgent is sent to the stream server; "" keeps the built-in
	// defaults.
	UserAgent string
}

// loadStationOptions reads a station's options; a missing row gives the
// defaults.
func loadStationOptions(ctx context.Context, q rowQuerier, id int64) (stationOptions, error) {
	var options stationOptions
	err := q.QueryRowContext(ctx, `SELECT user_agent FROM go_station_options WHERE station_id=?`, id).Scan(&options.UserAgent)
	if errors.Is(err, sql.ErrNoRows) {
		return stationOptions{}, nil
	}
	if err != nil {
		return stationOptions{}, err
	}
	if !useragent.Valid(options.UserAgent) {
		return stationOptions{}, errors.New("invalid stored station User-Agent")
	}
	return options, nil
}

// setStationUserAgent stores a normalized User-Agent; "" returns the station
// to the defaults. Only the user_agent column is written.
func setStationUserAgent(ctx context.Context, exec sqlExecer, id int64, ua string, now time.Time) error {
	if !useragent.Valid(ua) {
		return useragent.ErrInvalid
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if ua == "" {
		// No row is created just to hold the default.
		_, err := exec.ExecContext(ctx, `UPDATE go_station_options SET user_agent='',updated_at=? WHERE station_id=? AND user_agent<>''`, stamp, id)
		return err
	}
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,user_agent,updated_at) VALUES(?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET user_agent=excluded.user_agent,updated_at=excluded.updated_at`, id, ua, stamp)
	return err
}

// copyStationUserAgent gives a new extra stream its parent's User-Agent.
func copyStationUserAgent(ctx context.Context, exec sqlExecer, child, parent int64, now time.Time) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,user_agent,updated_at)
		SELECT ?,user_agent,? FROM go_station_options WHERE station_id=? AND user_agent<>''
		ON CONFLICT(station_id) DO UPDATE SET user_agent=excluded.user_agent,updated_at=excluded.updated_at`,
		child, now.UTC().Format(time.RFC3339Nano), parent)
	return err
}

// setStationTimeZone stores a station's display time zone (a name accepted
// by parseTimeZone; "UTC" or "" clears it) and applies it to the station's
// extra streams too, which are the same station. Only the timezone column is
// written.
func setStationTimeZone(ctx context.Context, exec sqlExecer, id int64, zone string, now time.Time) error {
	name, _, err := parseTimeZone(zone)
	if err != nil {
		return err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if name == "UTC" {
		_, err := exec.ExecContext(ctx, `UPDATE go_station_options SET timezone='',updated_at=?
			WHERE timezone<>'' AND (station_id=? OR station_id IN (SELECT station_id FROM go_station_streams WHERE parent_id=?))`, stamp, id, id)
		return err
	}
	if _, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,timezone,updated_at) VALUES(?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET timezone=excluded.timezone,updated_at=excluded.updated_at`, id, name, stamp); err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,timezone,updated_at)
		SELECT station_id,?,? FROM go_station_streams WHERE parent_id=?
		ON CONFLICT(station_id) DO UPDATE SET timezone=excluded.timezone,updated_at=excluded.updated_at`, name, stamp, id)
	return err
}

// copyStationPlace gives a new extra stream its parent's time zone and
// location.
func copyStationPlace(ctx context.Context, exec sqlExecer, child, parent int64, now time.Time) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,timezone,location,country,latitude,longitude,updated_at)
		SELECT ?,timezone,location,country,latitude,longitude,? FROM go_station_options
		WHERE station_id=? AND (timezone<>'' OR location<>'' OR country<>'' OR latitude IS NOT NULL)
		ON CONFLICT(station_id) DO UPDATE SET timezone=excluded.timezone,location=excluded.location,country=excluded.country,
			latitude=excluded.latitude,longitude=excluded.longitude,updated_at=excluded.updated_at`,
		child, now.UTC().Format(time.RFC3339Nano), parent)
	return err
}

// invalidTitleOptions is the API error for title options that are not
// valid.
const invalidTitleOptions = "Invalid title options: use capture audio or metadata, title log tracklist or timestamps, title order artist-title, title-artist or auto, and at most 20 valid ignore patterns"

// titleOptions are a station's title capture options: capture "audio"
// (recording, the default) or "metadata" (titles only, no audio), the
// format of the plain-text title log, the artist/title order and the
// ignore list of regular expressions.
type titleOptions struct {
	Capture     string   `json:"capture"`
	MetadataLog string   `json:"metadata_log"`
	TitleOrder  string   `json:"title_order"`
	TitleIgnore []string `json:"title_ignore"`
}

func defaultTitleOptions() titleOptions {
	return titleOptions{Capture: "audio", MetadataLog: metadata.FormatTimestamps, TitleOrder: metadata.OrderArtistTitle, TitleIgnore: []string{}}
}

// normalize fills defaults, trims the ignore patterns and checks every
// option.
func (o *titleOptions) normalize() error {
	if o.Capture == "" {
		o.Capture = "audio"
	}
	if o.MetadataLog == "" {
		o.MetadataLog = metadata.FormatTimestamps
	}
	if o.TitleOrder == "" {
		o.TitleOrder = metadata.OrderArtistTitle
	}
	patterns := make([]string, 0, len(o.TitleIgnore))
	for _, pattern := range o.TitleIgnore {
		if pattern = strings.TrimSpace(pattern); pattern != "" {
			patterns = append(patterns, pattern)
		}
	}
	o.TitleIgnore = patterns
	if o.Capture != "audio" && o.Capture != "metadata" || !metadata.ValidLogFormat(o.MetadataLog) || !metadata.ValidOrder(o.TitleOrder) {
		return errors.New(invalidTitleOptions)
	}
	if _, err := metadata.CompileIgnore(o.TitleIgnore); err != nil {
		return errors.New(invalidTitleOptions)
	}
	return nil
}

// loadTitleOptions reads a station's title options; a missing row gives the
// defaults.
func loadTitleOptions(ctx context.Context, q rowQuerier, id int64) (titleOptions, error) {
	options := defaultTitleOptions()
	var ignore string
	err := q.QueryRowContext(ctx, `SELECT capture,metadata_log,title_order,title_ignore FROM go_station_options WHERE station_id=?`, id).
		Scan(&options.Capture, &options.MetadataLog, &options.TitleOrder, &ignore)
	if errors.Is(err, sql.ErrNoRows) {
		return options, nil
	}
	if err != nil {
		return options, err
	}
	options.TitleIgnore = parseIgnoreList(ignore)
	return options, nil
}

// parseIgnoreList reads the stored JSON list of ignore patterns.
func parseIgnoreList(stored string) []string {
	var list []string
	if json.Unmarshal([]byte(stored), &list) != nil || list == nil {
		return []string{}
	}
	return list
}

// setTitleOptions stores normalized title options. Switching the capture
// mode takes effect at the next start.
func setTitleOptions(ctx context.Context, exec sqlExecer, id int64, o titleOptions, now time.Time) error {
	if err := o.normalize(); err != nil {
		return err
	}
	ignore, err := json.Marshal(o.TitleIgnore)
	if err != nil {
		return err
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,capture,metadata_log,title_order,title_ignore,updated_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(station_id) DO UPDATE SET capture=excluded.capture,metadata_log=excluded.metadata_log,
		title_order=excluded.title_order,title_ignore=excluded.title_ignore,updated_at=excluded.updated_at`,
		id, o.Capture, o.MetadataLog, o.TitleOrder, string(ignore), now.UTC().Format(time.RFC3339Nano))
	return err
}

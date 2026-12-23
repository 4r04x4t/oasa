package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/useragent"
)

// StationSpec declares a station in OASA_STATIONS (a JSON array). It is
// meant for cloud containers without lasting storage, where the database is
// recreated on every deployment: the stations and their archiving come back
// from the environment at each start.
type StationSpec struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	Profile     string `json:"profile,omitempty"`
	// Mode ("bypass" or "transcode"), TranscodeCodec and Bitrate are the
	// recording settings of the station form, used with profile "legacy"
	// only. Omitted leaves them as they are.
	Mode           string `json:"mode,omitempty"`
	TranscodeCodec string `json:"transcode_codec,omitempty"`
	Bitrate        string `json:"bitrate,omitempty"`
	// Sound are the encoder choices for mode transcode; omitted with that
	// mode means the encoders' defaults.
	Sound          *recorder.Sound `json:"sound,omitempty"`
	SegmentMinutes int             `json:"segment_minutes,omitempty"`
	// UserAgent is declarative like the other fields: omitted or "" resets
	// the station to the default User-Agents at every start.
	UserAgent string `json:"user_agent,omitempty"`
	// TimeZone is the IANA display time zone; omitted or "" resets the
	// station to UTC at every start.
	TimeZone string `json:"timezone,omitempty"`
	// Location is where the station broadcasts from; omitted resets it to
	// empty at every start.
	Location *LocationSpec `json:"location,omitempty"`
	// Capture is "audio" (the default) or "metadata": titles only, no
	// audio. MetadataLog ("timestamps" or "tracklist"), TitleOrder and
	// TitleIgnore are the title options; omitted values reset to the
	// defaults at every start.
	Capture     string       `json:"capture,omitempty"`
	MetadataLog string       `json:"metadata_log,omitempty"`
	TitleOrder  string       `json:"title_order,omitempty"`
	TitleIgnore []string     `json:"title_ignore,omitempty"`
	Record      *bool        `json:"record,omitempty"`
	Archive     *ArchiveSpec `json:"archive,omitempty"`
	// EPG declares programme sources. Sources removed from the list are
	// disabled, never deleted.
	EPG []EPGSpec `json:"epg,omitempty"`
	// Retention is the station's retention policy; omitted leaves it as it
	// is.
	Retention *RetentionSpec `json:"retention,omitempty"`
	// Parent and StreamLabel make this station an extra stream of the
	// station with slug Parent (declared earlier in the same list).
	Parent      string `json:"parent,omitempty"`
	StreamLabel string `json:"stream_label,omitempty"`
}

// RetentionSpec is a station's retention policy: keep Days days, applied
// only when Enabled.
type RetentionSpec struct {
	Days    int  `json:"days"`
	Enabled bool `json:"enabled"`
}

// EPGSpec is a declared programme source (see the programme guide API).
type EPGSpec struct {
	Kind      string          `json:"kind"`
	Label     string          `json:"label,omitempty"`
	URL       string          `json:"url,omitempty"`
	Config    json.RawMessage `json:"config,omitempty"`
	Priority  int             `json:"priority,omitempty"`
	Refresh   string          `json:"refresh,omitempty"`
	Enabled   *bool           `json:"enabled,omitempty"`
	UserAgent string          `json:"user_agent,omitempty"`
}

// source validates a declared source.
func (e EPGSpec) source() (epgSource, error) {
	refresh := 0
	if e.Refresh != "" {
		d, err := time.ParseDuration(e.Refresh)
		if err != nil || d < 15*time.Minute || d > 168*time.Hour {
			return epgSource{}, errors.New(msgBadRefresh)
		}
		refresh = int(d.Seconds())
	}
	src, message := epgSourceRequest{Kind: e.Kind, Label: e.Label, URL: e.URL, Config: e.Config, Enabled: e.Enabled,
		Priority: e.Priority, RefreshSeconds: refresh, UserAgent: e.UserAgent}.toSource()
	if message != "" {
		return src, errors.New(message)
	}
	return src, nil
}

// LocationSpec is a declared station location: a free-text place, an ISO
// 3166-1 alpha-2 country and optional coordinates (both or neither).
type LocationSpec struct {
	Name    string   `json:"name,omitempty"`
	Country string   `json:"country,omitempty"`
	Lat     *float64 `json:"lat,omitempty"`
	Lon     *float64 `json:"lon,omitempty"`
}

func (l *LocationSpec) location() stationLocation {
	if l == nil {
		return stationLocation{}
	}
	return stationLocation{Name: l.Name, Country: l.Country, Lat: l.Lat, Lon: l.Lon}
}

// ArchiveSpec is a station's daily archive rule. Defaults favour low cost:
// the recorded codec unchanged ("auto") and day files deleted once
// Archive.org has verified them.
type ArchiveSpec struct {
	Format           string `json:"format,omitempty"`
	FirstDay         string `json:"first_day,omitempty"`
	Upload           bool   `json:"upload"`
	ItemPrefix       string `json:"item_prefix,omitempty"`
	RightsConfirmed  bool   `json:"rights_confirmed"`
	KeepDayFiles     bool   `json:"keep_day_files,omitempty"`
	DeleteRecordings bool   `json:"delete_recordings,omitempty"`
	// Destinations are private copies of every day: "s3" and/or "ftp".
	Destinations []string `json:"destinations,omitempty"`
	// Period is "day" (default) or "hour"; UpdateMetadata, LateTranscripts,
	// LateAudio and SkipPartial are the Archive.org update options. All
	// need upload.
	Period          string `json:"period,omitempty"`
	UpdateMetadata  bool   `json:"update_metadata,omitempty"`
	LateTranscripts bool   `json:"late_transcripts,omitempty"`
	LateAudio       bool   `json:"late_audio,omitempty"`
	SkipPartial     bool   `json:"skip_partial,omitempty"`
	// UploadClips uploads finished clips to PREFIX-clips-YYYYMM; it needs
	// upload.
	UploadClips bool `json:"upload_clips,omitempty"`
	// Disabled keeps the rule but turns it off; UploadIndexes (default
	// true) uploads the day metadata files and the station index;
	// RightsConfirmedAt keeps the recorded rights confirmation of an
	// exported rule.
	Disabled          bool   `json:"disabled,omitempty"`
	UploadIndexes     *bool  `json:"upload_indexes,omitempty"`
	RightsConfirmedAt string `json:"rights_confirmed_at,omitempty"`
}

// titleOptions are the declared title options.
func (spec StationSpec) titleOptions() titleOptions {
	return titleOptions{Capture: spec.Capture, MetadataLog: spec.MetadataLog, TitleOrder: spec.TitleOrder,
		TitleIgnore: append([]string{}, spec.TitleIgnore...)}
}

// ParseStationSpecs validates OASA_STATIONS.
func ParseStationSpecs(value string) ([]StationSpec, error) {
	return parseStationSpecs(value, epgMaxSources)
}

// parseStationSpecs validates stations with at most sources programme sources
// each.
func parseStationSpecs(value string, sources int) ([]StationSpec, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var specs []StationSpec
	if err := decoder.Decode(&specs); err != nil {
		return nil, fmt.Errorf("OASA_STATIONS must be a JSON array of stations: %v", err)
	}
	seen := map[string]bool{}
	parents := map[string]string{}
	for i := range specs {
		spec := &specs[i]
		where := fmt.Sprintf("OASA_STATIONS station %d", i+1)
		spec.Name = strings.TrimSpace(spec.Name)
		u, err := url.Parse(spec.URL)
		switch {
		case !stationSlug.MatchString(spec.Slug) || seen[spec.Slug]:
			return nil, fmt.Errorf("%s: slug must be unique letters, digits, - or _", where)
		case spec.Name == "":
			return nil, fmt.Errorf("%s: name is required", where)
		case utf8.RuneCountInString(spec.Name) > 200:
			return nil, fmt.Errorf("%s: name is longer than 200 characters", where)
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || len(spec.URL) > 2048:
			return nil, fmt.Errorf("%s: url must be an http or https stream address without credentials", where)
		}
		seen[spec.Slug] = true
		if spec.UserAgent, err = useragent.Normalize(spec.UserAgent); err != nil {
			return nil, fmt.Errorf("%s: user_agent must be at most 256 printable ASCII characters without line breaks", where)
		}
		zone, _, err := parseTimeZone(spec.TimeZone)
		if err != nil {
			return nil, fmt.Errorf("%s: timezone must be an IANA time zone name such as Europe/Budapest", where)
		}
		spec.TimeZone = zone
		if spec.Location != nil {
			location, err := spec.Location.location().normalize()
			if err != nil {
				return nil, fmt.Errorf("%s: location needs a place of at most 200 characters, a two-letter ISO country code and both or neither of lat (-90..90) and lon (-180..180)", where)
			}
			spec.Location = &LocationSpec{Name: location.Name, Country: location.Country, Lat: location.Lat, Lon: location.Lon}
		}
		titles := spec.titleOptions()
		if err := titles.normalize(); err != nil {
			return nil, fmt.Errorf("%s: capture must be audio or metadata, metadata_log tracklist or timestamps, title_order artist-title, title-artist or auto, and title_ignore at most 20 valid regular expressions", where)
		}
		spec.Capture, spec.MetadataLog, spec.TitleOrder, spec.TitleIgnore = titles.Capture, titles.MetadataLog, titles.TitleOrder, titles.TitleIgnore
		if spec.Profile == "" {
			spec.Profile = "copy"
		}
		if spec.Retention != nil && (spec.Retention.Days < 1 || spec.Retention.Days > 3650) {
			return nil, fmt.Errorf("%s: retention days must be 1 to 3650", where)
		}
		if spec.Parent != "" {
			if spec.Parent == spec.Slug || !seen[spec.Parent] || parents[spec.Parent] != "" || !streamLabel.MatchString(spec.StreamLabel) {
				return nil, fmt.Errorf("%s: parent must be a main station declared earlier in the list, with a stream_label", where)
			}
		} else if spec.StreamLabel != "" {
			return nil, fmt.Errorf("%s: stream_label needs parent", where)
		}
		parents[spec.Slug] = spec.Parent
		if spec.Profile == "legacy" {
			// Without mode, the legacy settings of an existing station are kept.
		} else if _, _, err := recorder.Profile(spec.Profile).Encoding("mp3"); err != nil {
			return nil, fmt.Errorf("%s: unknown profile %q", where, spec.Profile)
		}
		if spec.Mode != "" || spec.TranscodeCodec != "" || spec.Bitrate != "" {
			_, _, err := recorder.LegacyEncoding(spec.Mode, spec.TranscodeCodec, spec.Bitrate, "mp3")
			if err != nil || spec.Profile != "legacy" || spec.Mode == "bypass" && spec.TranscodeCodec+spec.Bitrate != "" {
				return nil, fmt.Errorf("%s: mode needs profile legacy and must be bypass, or transcode with transcode_codec opus, mp3, aac or flac and bitrate 16k to 512k", where)
			}
		}
		if spec.Sound != nil && (spec.Mode != "transcode" || spec.Sound.Check(spec.TranscodeCodec, spec.Bitrate) != nil) {
			return nil, fmt.Errorf("%s: sound needs mode transcode, a bitrate that suits the codec, rate_mode vbr or cbr, channels mono or stereo, sample_rate 22050 to 48000 and effort low or high", where)
		}
		if spec.SegmentMinutes == 0 {
			spec.SegmentMinutes = 5
		}
		if spec.SegmentMinutes < 1 || spec.SegmentMinutes > 60 {
			return nil, fmt.Errorf("%s: segment_minutes must be 1 to 60", where)
		}
		if a := spec.Archive; a != nil {
			if a.Format == "" {
				a.Format = "auto"
			}
			if a.Format != "auto" && a.Format != "flac" && a.Format != "original" {
				return nil, fmt.Errorf("%s: archive format must be auto, original or flac", where)
			}
			if a.FirstDay != "" {
				if _, err := time.Parse(dayLayout, a.FirstDay); err != nil {
					return nil, fmt.Errorf("%s: archive first_day must be YYYY-MM-DD", where)
				}
			}
			if a.Upload && (!itemPrefix.MatchString(a.ItemPrefix) || !a.RightsConfirmed) {
				return nil, fmt.Errorf("%s: uploading needs item_prefix and \"rights_confirmed\": true (uploads are public)", where)
			}
			seen := map[string]bool{}
			for _, name := range a.Destinations {
				if !validDestinationName(name) || seen[name] {
					return nil, fmt.Errorf("%s: archive destinations must be distinct values of s3 and ftp", where)
				}
				seen[name] = true
			}
			if a.Period != "" && a.Period != "day" && a.Period != "hour" {
				return nil, fmt.Errorf("%s: archive period must be day or hour", where)
			}
			if !a.Upload && (a.Period == "hour" || a.UpdateMetadata || a.LateTranscripts || a.LateAudio || a.SkipPartial) {
				return nil, fmt.Errorf("%s: period hour, update_metadata and late_* need upload", where)
			}
			if a.DeleteRecordings && !a.Upload && len(a.Destinations) == 0 {
				return nil, fmt.Errorf("%s: delete_recordings needs upload or destinations, so recordings are deleted only after a copy is verified", where)
			}
		}
		if len(spec.EPG) > sources {
			return nil, fmt.Errorf("%s: at most %d epg sources", where, sources)
		}
		for j, e := range spec.EPG {
			src, err := e.source()
			if err != nil {
				return nil, fmt.Errorf("%s: epg source %d: %v", where, j+1, err)
			}
			spec.EPG[j].Config = src.Config
		}
	}
	return specs, nil
}

// SyncStations creates or updates the declared stations, their profiles,
// daily archive rules and start requests. Stations not declared are left
// alone. It never deletes stations or recordings.
func SyncStations(ctx context.Context, db *sql.DB, specs []StationSpec, now time.Time) error {
	return syncStations(ctx, db, specs, now, true)
}

// syncStations applies specs. declared is true for OASA_STATIONS (the
// stations are reset from the environment at every start) and false for an
// imported configuration.
func syncStations(ctx context.Context, db *sql.DB, specs []StationSpec, now time.Time, declared bool) error {
	for _, spec := range specs {
		if err := syncStation(ctx, db, spec, now, declared); err != nil {
			return fmt.Errorf("station %s: %w", spec.Slug, err)
		}
	}
	return nil
}

func syncStation(ctx context.Context, db *sql.DB, spec StationSpec, now time.Time, declared bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	record := spec.Record == nil || *spec.Record
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM stations WHERE slug=?`, spec.Slug).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		result, err := tx.ExecContext(ctx, `INSERT INTO stations(name,slug,stream_url,description,mode,transcode_codec,bitrate,
			segment_minutes,auto_start,retention_days,is_recording,created_at) VALUES(?,?,?,?,'bypass','opus','96k',?,?,30,0,?)`,
			spec.Name, spec.Slug, spec.URL, spec.Description, spec.SegmentMinutes, record, now.Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		if id, err = result.LastInsertId(); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE stations SET name=?,stream_url=?,description=?,segment_minutes=? WHERE id=?`,
			spec.Name, spec.URL, spec.Description, spec.SegmentMinutes, id); err != nil {
			return err
		}
	}
	if spec.Mode != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE stations SET mode=?,transcode_codec=COALESCE(NULLIF(?,''),transcode_codec),
			bitrate=COALESCE(NULLIF(?,''),bitrate) WHERE id=?`, spec.Mode, spec.TranscodeCodec, spec.Bitrate, id); err != nil {
			return err
		}
	}
	if spec.Mode == "transcode" {
		var sound recorder.Sound
		if spec.Sound != nil {
			sound = *spec.Sound
		}
		if err := setStationSound(ctx, tx, id, sound, now); err != nil {
			return err
		}
	}
	if err := setStationProfile(ctx, tx, id, spec.Profile); err != nil {
		return err
	}
	if err := setStationUserAgent(ctx, tx, id, spec.UserAgent, now); err != nil {
		return err
	}
	if err := setStationTimeZone(ctx, tx, id, spec.TimeZone, now); err != nil {
		return err
	}
	if err := setStationLocation(ctx, tx, id, spec.Location.location(), now); err != nil {
		return err
	}
	if err := setTitleOptions(ctx, tx, id, spec.titleOptions(), now); err != nil {
		return err
	}
	if record {
		if err := recordIntent(ctx, tx, id, true); err != nil {
			return err
		}
	} else if !declared {
		if err := recordIntent(ctx, tx, id, false); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE stations SET auto_start=0 WHERE id=?`, id); err != nil {
		// A start or stop requested in the interface still counts.
		return err
	}
	if spec.Retention != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE stations SET retention_days=? WHERE id=?`, spec.Retention.Days, id); err != nil {
			return err
		}
		if err := setRetentionPolicy(ctx, tx, id, spec.Retention.Enabled, now); err != nil {
			return err
		}
	}
	if spec.Parent != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_station_streams(station_id,parent_id,label)
			SELECT ?,id,? FROM stations WHERE slug=? AND id!=? ON CONFLICT(station_id) DO UPDATE SET label=excluded.label`,
			id, spec.StreamLabel, spec.Parent, id); err != nil {
			return err
		}
	}
	if a := spec.Archive; a != nil {
		var first string
		if declared {
			first, err = declaredFirstDay(ctx, tx, id, spec, now)
		} else {
			first, err = importedFirstDay(ctx, tx, id, spec)
		}
		if err != nil {
			return err
		}
		if first == "" {
			first = now.UTC().Format(dayLayout)
			// Keep the first day of an existing rule, so a restart does not
			// skip days that are still to be archived.
			var existing string
			if tx.QueryRowContext(ctx, `SELECT first_day FROM go_daily_archive_rules WHERE station_id=?`, id).Scan(&existing) == nil {
				first = existing
			}
		}
		confirmed := ""
		if a.Upload {
			confirmed = "declared in OASA_STATIONS"
			if a.RightsConfirmedAt != "" {
				confirmed = a.RightsConfirmedAt
			}
		}
		indexes := a.UploadIndexes == nil || *a.UploadIndexes
		rule := dailyRule{StationID: id, Enabled: !a.Disabled, Upload: a.Upload, ItemPrefix: a.ItemPrefix, Format: a.Format, FirstDay: first,
			DeleteAfterVerify: (a.Upload || len(a.Destinations) > 0) && !a.KeepDayFiles, DeleteRecordings: a.DeleteRecordings,
			RightsConfirmedAt: confirmed, Destinations: append([]string{}, a.Destinations...), Period: a.Period, UpdateMetadata: a.UpdateMetadata,
			UploadIndexes:   indexes,
			LateTranscripts: a.LateTranscripts, LateAudio: a.LateAudio, SkipPartial: a.SkipPartial, UploadClips: a.UploadClips}
		if _, err := saveRule(ctx, tx, rule, now); err != nil {
			return err
		}
	}
	if err := syncEPGSources(ctx, tx, id, spec.EPG, now, declared); err != nil {
		return err
	}
	return tx.Commit()
}

// declaredFirstDay is the first day of a declared archive rule. OASA_STATIONS
// is applied at every start, so a value that did not change since the last
// start does not move the first day of an uploading rule back: that would
// publish older days without anyone asking for it now, for example the days
// that migrateDailyFirstDay left out. A changed value does.
func declaredFirstDay(ctx context.Context, tx *sql.Tx, id int64, spec StationSpec, now time.Time) (string, error) {
	declared := spec.Archive.FirstDay
	key := fmt.Sprintf("declared_first_day:%d", id)
	last, err := getMeta(ctx, tx, key)
	if err != nil {
		return "", err
	}
	if err := setMeta(ctx, tx, key, cmp.Or(declared, "none"), now); err != nil {
		return "", err
	}
	if declared == "" || !spec.Archive.Upload || last != "" && last != declared {
		return declared, nil
	}
	var current string
	err = tx.QueryRowContext(ctx, `SELECT first_day FROM go_daily_archive_rules WHERE station_id=? AND upload=1 AND first_day>?`, id, declared).
		Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return declared, nil
	}
	if err != nil {
		return "", err
	}
	log.Printf("station %s: the first archive day stays %s; first_day %s in OASA_STATIONS did not change, and older days are published only after a change there or in the web interface",
		spec.Slug, current, declared)
	return current, nil
}

// importedFirstDay is the first day of an imported archive rule. An import
// does not move the first day of an uploading rule back that already has days:
// an export of an earlier version can hold a day that never took effect, and
// all days since then would be published.
func importedFirstDay(ctx context.Context, tx *sql.Tx, id int64, spec StationSpec) (string, error) {
	imported := spec.Archive.FirstDay
	if imported == "" || !spec.Archive.Upload {
		return imported, nil
	}
	var current string
	err := tx.QueryRowContext(ctx, `SELECT first_day FROM go_daily_archive_rules WHERE station_id=? AND upload=1 AND first_day>?
		AND EXISTS (SELECT 1 FROM go_daily_archive_days d WHERE d.station_id=go_daily_archive_rules.station_id)`, id, imported).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return imported, nil
	}
	if err != nil {
		return "", err
	}
	log.Printf("station %s: the first archive day stays %s; an import with first day %s does not publish older days, only a change in the web interface does",
		spec.Slug, current, imported)
	return current, nil
}

// syncEPGSources creates or updates the declared programme sources of a
// station, matched on kind, address and label, and disables declared
// sources that are no longer listed. Nothing is deleted. Sources that share
// all three, such as guide files without a label, are told apart by their
// configuration.
func syncEPGSources(ctx context.Context, tx *sql.Tx, station int64, specs []EPGSpec, now time.Time, declared bool) error {
	stamp := now.UTC().Format(time.RFC3339Nano)
	keep := map[int64]bool{}
	sources := make([]epgSource, 0, len(specs))
	for _, e := range specs {
		src, err := e.source()
		if err != nil {
			return err
		}
		sources = append(sources, src)
	}
	for _, src := range sources {
		others := []string{} // configurations of the other sources it could be mistaken for
		for _, o := range sources {
			if o.Kind == src.Kind && o.URL == src.URL && o.Label == src.Label && string(o.Config) != string(src.Config) {
				others = append(others, string(o.Config))
			}
		}
		exclude, err := json.Marshal(others)
		if err != nil {
			return err
		}
		var id int64
		var config, ua string
		err = tx.QueryRowContext(ctx, `SELECT id,config,user_agent FROM go_epg_sources WHERE station_id=? AND kind=? AND url=? AND label=?
			AND config NOT IN (SELECT value FROM json_each(?)) ORDER BY config=? DESC,declared DESC,id LIMIT 1`,
			station, src.Kind, src.URL, src.Label, string(exclude), string(src.Config)).Scan(&id, &config, &ua)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			result, err := tx.ExecContext(ctx, `INSERT INTO go_epg_sources(station_id,kind,label,url,config,user_agent,enabled,priority,
				refresh_seconds,declared,next_due,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				station, src.Kind, src.Label, src.URL, string(src.Config), src.UserAgent, src.Enabled, src.Priority, src.RefreshSeconds,
				declared, epgStamp(now), stamp, stamp)
			if err != nil {
				return err
			}
			if id, err = result.LastInsertId(); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			reset := ""
			if config != string(src.Config) || ua != src.UserAgent {
				reset = `,etag='',last_modified='',content_sha256='',next_due='` + epgStamp(now) + `'`
			}
			if _, err := tx.ExecContext(ctx, `UPDATE go_epg_sources SET config=?,user_agent=?,enabled=?,priority=?,refresh_seconds=?,
				declared=MAX(declared,?),updated_at=?`+reset+` WHERE id=?`, string(src.Config), src.UserAgent, src.Enabled, src.Priority, src.RefreshSeconds,
				declared, stamp, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE go_epg_programmes SET source_label=?,priority=? WHERE source_id=?`,
				src.Label, src.Priority, id); err != nil {
				return err
			}
		}
		keep[id] = true
	}
	if !declared {
		// An import adds and updates sources but disables none.
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM go_epg_sources WHERE station_id=? AND declared=1`, station)
	if err != nil {
		return err
	}
	var stale []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, `UPDATE go_epg_sources SET enabled=0,updated_at=? WHERE id=?`, stamp, id); err != nil {
			return err
		}
	}
	return nil
}

// StationDestinations lists the destinations the declared stations use, so
// startup can check that each one is configured.
func StationDestinations(specs []StationSpec) map[string]bool {
	used := map[string]bool{}
	for _, spec := range specs {
		if spec.Archive != nil {
			for _, name := range spec.Archive.Destinations {
				used[name] = true
			}
		}
	}
	return used
}

// StationDeletesWithDestination reports whether a declared station deletes
// day files or recordings after copying them to name.
func StationDeletesWithDestination(specs []StationSpec, name string) bool {
	for _, spec := range specs {
		a := spec.Archive
		if a == nil {
			continue
		}
		for _, d := range a.Destinations {
			if d == name && (a.DeleteRecordings || !a.KeepDayFiles) {
				return true
			}
		}
	}
	return false
}

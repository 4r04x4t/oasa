package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/useragent"
)

// StationSpec declares a station in OASA_STATIONS (a JSON array). It is
// meant for cloud containers without lasting storage, where the database is
// recreated on every deployment: the stations and their archiving come back
// from the environment at each start.
type StationSpec struct {
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	URL            string `json:"url"`
	Description    string `json:"description,omitempty"`
	Profile        string `json:"profile,omitempty"`
	SegmentMinutes int    `json:"segment_minutes,omitempty"`
	// UserAgent is declarative like the other fields: omitted or "" resets
	// the station to the default User-Agents at every start.
	UserAgent string `json:"user_agent,omitempty"`
	// TimeZone is the IANA display time zone; omitted or "" resets the
	// station to UTC at every start.
	TimeZone string `json:"timezone,omitempty"`
	// Location is where the station broadcasts from; omitted resets it to
	// empty at every start.
	Location *LocationSpec `json:"location,omitempty"`
	Record   *bool         `json:"record,omitempty"`
	Archive  *ArchiveSpec  `json:"archive,omitempty"`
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
}

// ParseStationSpecs validates OASA_STATIONS.
func ParseStationSpecs(value string) ([]StationSpec, error) {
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
	for i := range specs {
		spec := &specs[i]
		where := fmt.Sprintf("OASA_STATIONS station %d", i+1)
		spec.Name = strings.TrimSpace(spec.Name)
		u, err := url.Parse(spec.URL)
		switch {
		case !stationSlug.MatchString(spec.Slug) || seen[spec.Slug]:
			return nil, fmt.Errorf("%s: slug must be unique letters, digits, - or _", where)
		case spec.Name == "" || len(spec.Name) > 200:
			return nil, fmt.Errorf("%s: name is required", where)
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
		if spec.Profile == "" {
			spec.Profile = "copy"
		}
		if _, _, err := recorder.Profile(spec.Profile).Encoding("mp3"); err != nil {
			return nil, fmt.Errorf("%s: unknown profile %q", where, spec.Profile)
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
			if a.DeleteRecordings && !a.Upload {
				return nil, fmt.Errorf("%s: delete_recordings needs upload, so recordings are deleted only after Archive.org has them", where)
			}
		}
	}
	return specs, nil
}

// SyncStations creates or updates the declared stations, their profiles,
// daily archive rules and start requests. Stations not declared are left
// alone. It never deletes stations or recordings.
func SyncStations(ctx context.Context, db *sql.DB, specs []StationSpec, now time.Time) error {
	for _, spec := range specs {
		if err := syncStation(ctx, db, spec, now); err != nil {
			return fmt.Errorf("station %s: %w", spec.Slug, err)
		}
	}
	return nil
}

func syncStation(ctx context.Context, db *sql.DB, spec StationSpec, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM stations WHERE slug=?`, spec.Slug).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		result, err := tx.ExecContext(ctx, `INSERT INTO stations(name,slug,stream_url,description,mode,transcode_codec,bitrate,
			segment_minutes,auto_start,retention_days,is_recording,created_at) VALUES(?,?,?,?,'bypass','opus','96k',?,1,30,0,?)`,
			spec.Name, spec.Slug, spec.URL, spec.Description, spec.SegmentMinutes, now.Format(time.RFC3339Nano))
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
	if spec.Profile == "legacy" {
		_, err = tx.ExecContext(ctx, `DELETE FROM station_profiles WHERE station_id=?`, id)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO station_profiles(station_id,profile) VALUES(?,?)
			ON CONFLICT(station_id) DO UPDATE SET profile=excluded.profile`, id, spec.Profile)
	}
	if err != nil {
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
	if spec.Record == nil || *spec.Record {
		if err := recordIntent(ctx, tx, id, true); err != nil {
			return err
		}
	}
	if a := spec.Archive; a != nil {
		first := a.FirstDay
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
		}
		rule := dailyRule{StationID: id, Enabled: true, Upload: a.Upload, ItemPrefix: a.ItemPrefix, Format: a.Format, FirstDay: first,
			DeleteAfterVerify: a.Upload && !a.KeepDayFiles, DeleteRecordings: a.DeleteRecordings, RightsConfirmedAt: confirmed}
		if _, err := saveRule(ctx, tx, rule, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

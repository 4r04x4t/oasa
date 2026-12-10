package server

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// stationLocation is where a station broadcasts from. It is descriptive
// only (notes, Archive.org metadata, lists) and is not secret. The zero value
// means no location.
type stationLocation struct {
	// Name is free text such as "Budapest, Hungary", 0 to 200 printable
	// characters.
	Name string `json:"name"`
	// Country is "" or an ISO 3166-1 alpha-2 code, stored uppercase.
	Country string `json:"country"`
	// Lat and Lon are both set or both nil.
	Lat *float64 `json:"lat"`
	Lon *float64 `json:"lon"`
}

// invalidLocation is the API error for a location that fails validation.
const invalidLocation = "Invalid location: place at most 200 characters, country a two-letter ISO code, coordinates both or neither (latitude -90 to 90, longitude -180 to 180)"

var errInvalidLocation = errors.New("invalid station location")

// isoCountries are the ISO 3166-1 alpha-2 codes, plus XK (Kosovo), which is
// user-assigned but in common use.
var isoCountries = func() map[string]bool {
	codes := "AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ " +
		"CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR " +
		"GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP " +
		"KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT " +
		"MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW " +
		"SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ UA UG " +
		"UM US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW XK"
	set := map[string]bool{}
	for _, code := range strings.Fields(codes) {
		set[code] = true
	}
	return set
}()

// empty reports whether no part of the location is set.
func (l stationLocation) empty() bool {
	return l.Name == "" && l.Country == "" && l.Lat == nil && l.Lon == nil
}

// normalize trims and checks a location; the country is uppercased.
func (l stationLocation) normalize() (stationLocation, error) {
	l.Name = strings.TrimSpace(l.Name)
	if !utf8.ValidString(l.Name) || utf8.RuneCountInString(l.Name) > 200 {
		return stationLocation{}, errInvalidLocation
	}
	for _, r := range l.Name {
		if !unicode.IsGraphic(r) {
			return stationLocation{}, errInvalidLocation
		}
	}
	l.Country = strings.ToUpper(strings.TrimSpace(l.Country))
	if l.Country != "" && !isoCountries[l.Country] {
		return stationLocation{}, errInvalidLocation
	}
	if (l.Lat == nil) != (l.Lon == nil) {
		return stationLocation{}, errInvalidLocation
	}
	if l.Lat != nil {
		lat, lon := *l.Lat, *l.Lon
		if math.IsNaN(lat) || math.IsNaN(lon) || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
			return stationLocation{}, errInvalidLocation
		}
		l.Lat, l.Lon = &lat, &lon
	}
	return l, nil
}

// coverage is the Archive.org coverage value: "<place>, <COUNTRY>", or the
// part that is set.
func (l stationLocation) coverage() string {
	switch {
	case l.Name != "" && l.Country != "":
		return l.Name + ", " + l.Country
	case l.Name != "":
		return l.Name
	}
	return l.Country
}

// coordinates writes the coordinates for notes, e.g. "47.4979, 19.0402".
func (l stationLocation) coordinates() string {
	if l.Lat == nil || l.Lon == nil {
		return ""
	}
	return formatCoordinate(*l.Lat) + ", " + formatCoordinate(*l.Lon)
}

func formatCoordinate(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// notesLine is the "Location: …" line of notes files; "" when no location
// is set.
func (l stationLocation) notesLine() string {
	if l.empty() {
		return ""
	}
	parts := []string{}
	if text := l.coverage(); text != "" {
		parts = append(parts, text)
	}
	if text := l.coordinates(); text != "" {
		parts = append(parts, "("+text+")")
	}
	return "Location: " + strings.Join(parts, " ") + "."
}

// archiveMetadata is the extra Archive.org metadata for a location: none
// when the location is empty.
func (l stationLocation) archiveMetadata() map[string]string {
	if l.empty() {
		return nil
	}
	fields := map[string]string{}
	if text := l.coverage(); text != "" {
		fields["coverage"] = text
	}
	if l.Name != "" {
		fields["station-location"] = l.Name
	}
	if l.Country != "" {
		fields["station-country"] = l.Country
	}
	if l.Lat != nil && l.Lon != nil {
		fields["station-latitude"] = formatCoordinate(*l.Lat)
		fields["station-longitude"] = formatCoordinate(*l.Lon)
	}
	return fields
}

// loadStationLocation reads a station's location; a missing row is no
// location.
func loadStationLocation(ctx context.Context, q rowQuerier, id int64) (stationLocation, error) {
	var l stationLocation
	var lat, lon sql.NullFloat64
	err := q.QueryRowContext(ctx, `SELECT location,country,latitude,longitude FROM go_station_options WHERE station_id=?`, id).
		Scan(&l.Name, &l.Country, &lat, &lon)
	if errors.Is(err, sql.ErrNoRows) {
		return stationLocation{}, nil
	}
	if err != nil {
		return stationLocation{}, err
	}
	if lat.Valid && lon.Valid {
		l.Lat, l.Lon = &lat.Float64, &lon.Float64
	}
	return l, nil
}

// setStationLocation stores a station's location (normalized first); an
// empty location clears it. Only the location columns are written.
func setStationLocation(ctx context.Context, exec sqlExecer, id int64, l stationLocation, now time.Time) error {
	l, err := l.normalize()
	if err != nil {
		return err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	if l.empty() {
		_, err := exec.ExecContext(ctx, `UPDATE go_station_options SET location='',country='',latitude=NULL,longitude=NULL,updated_at=?
			WHERE station_id=? AND (location<>'' OR country<>'' OR latitude IS NOT NULL)`, stamp, id)
		return err
	}
	var lat, lon any
	if l.Lat != nil {
		lat, lon = *l.Lat, *l.Lon
	}
	_, err = exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,location,country,latitude,longitude,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET location=excluded.location,country=excluded.country,latitude=excluded.latitude,
			longitude=excluded.longitude,updated_at=excluded.updated_at`, id, l.Name, l.Country, lat, lon, stamp)
	return err
}

// locationJSON is the API form of a location; coordinates are null when not
// set.
func locationJSON(name, country string, lat, lon sql.NullFloat64) map[string]any {
	out := map[string]any{"name": name, "country": country, "lat": nil, "lon": nil}
	if lat.Valid && lon.Valid {
		out["lat"], out["lon"] = lat.Float64, lon.Float64
	}
	return out
}

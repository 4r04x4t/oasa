package epg

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Kinds of programme sources.
var Kinds = []string{"jsonld", "ics", "html", "xmltv", "stream", "hls_id3"}

// WebKind reports whether kind is fetched from the web (or a file) on a
// schedule; stream and hls_id3 are derived from observations instead.
func WebKind(kind string) bool {
	return kind == "jsonld" || kind == "ics" || kind == "html" || kind == "xmltv"
}

// JSONLDConfig configures schema.org JSON-LD on station web pages.
type JSONLDConfig struct {
	Timezone string `json:"timezone,omitempty"`
}

// ICSConfig configures an iCalendar feed.
type ICSConfig struct {
	Timezone string `json:"timezone,omitempty"`
}

// HTMLConfig holds the extraction rules for a web page: Item selects the
// repeated blocks, the other regular expressions run inside each block and
// use capture group 1 or the group named v.
type HTMLConfig struct {
	Item        string `json:"item"`
	Start       string `json:"start"`
	End         string `json:"end,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url,omitempty"`
	TimeLayout  string `json:"time_layout,omitempty"`
	Timezone    string `json:"timezone,omitempty"`
}

// XMLTVConfig configures an XMLTV guide, read from a URL or from a file in
// the epg folder of the data directory.
type XMLTVConfig struct {
	Channel  string `json:"channel,omitempty"`
	File     string `json:"file,omitempty"`
	Language string `json:"language,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

// StreamConfig turns observed stream titles into programmes.
type StreamConfig struct {
	Rules         []StreamRule `json:"rules"`
	BackfillHours int          `json:"backfill_hours,omitempty"`
}

// HLSConfig reads timed ID3 tags of an HLS station while it records.
type HLSConfig struct {
	Frame string       `json:"frame"`
	Rules []StreamRule `json:"rules,omitempty"`
	// TrackTitles is accepted for stored configurations and has no effect:
	// track titles come from the station's own title reader.
	TrackTitles *bool `json:"track_titles,omitempty"`
}

// StreamRule matches observed values. Mode "span" lasts while consecutive
// values match; "marker" lasts until the next marker with another title.
type StreamRule struct {
	Pattern    string `json:"pattern"`
	Title      string `json:"title,omitempty"`
	Mode       string `json:"mode,omitempty"`
	MaxMinutes int    `json:"max_minutes,omitempty"`
}

// Defaults.
const (
	DefaultBackfillHours = 48
	MaxBackfillHours     = 168
	DefaultMaxMinutes    = 240
	MaxMaxMinutes        = 720
	maxRules             = 20
	maxPattern           = 1000
)

// ConfigError is a validation message meant for the operator.
type ConfigError struct{ Message string }

func (e *ConfigError) Error() string { return e.Message }

func configError(message string) error { return &ConfigError{Message: message} }

// Validation messages (also used as interface texts).
const (
	MsgInvalidSource   = "Invalid programme source"
	MsgBadURL          = "The address must be an http or https URL without credentials, at most 2048 characters"
	MsgURLRequired     = "This type of source needs an address"
	MsgURLNotAllowed   = "This type of source takes no address"
	MsgXMLTVSource     = "An XMLTV source needs either an address or a file, not both"
	MsgBadRegexp       = "An extraction rule is not a valid regular expression"
	MsgNoGroup         = "The extraction rule needs a capture group"
	MsgLongRegexp      = "An extraction rule can be at most 1000 characters"
	MsgRulesRequired   = "The item, start and title rules are required"
	MsgBadLayout       = "Invalid time layout"
	MsgBadTimezone     = "Unknown time zone"
	MsgBadFile         = "Invalid file name; use a file in the epg folder, such as guide.xml or guide.xml.gz"
	MsgBadRules        = "At most 20 rules, each with a valid pattern, mode span or marker and 1 to 720 minutes"
	MsgNeedRule        = "This source needs at least one rule"
	MsgBadFrame        = "The tag must be TIT2 or TXXX:description"
	MsgBadBackfill     = "The look-back can be 1 to 168 hours"
	MsgBadChannelField = "The channel and language can be at most 200 characters"
)

var (
	fileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,120}\.xml(\.gz)?$`)
	framePattern    = regexp.MustCompile(`^(TIT2|TXXX:[ -~]{1,64})$`)
)

// ValidateConfig checks a source's address and kind-specific options and
// returns the normalised options (defaults filled in). Unknown fields are
// refused.
func ValidateConfig(kind, rawURL string, raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	if len(raw) > 64*1024 {
		return nil, configError(MsgInvalidSource)
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL != "" {
		if err := checkSourceURL(rawURL); err != nil {
			return nil, err
		}
	}
	var out any
	switch kind {
	case "jsonld", "ics":
		var c JSONLDConfig
		if err := decodeStrict(raw, &c); err != nil {
			return nil, err
		}
		if rawURL == "" {
			return nil, configError(MsgURLRequired)
		}
		if err := checkZone(c.Timezone); err != nil {
			return nil, err
		}
		out = c
	case "html":
		var c HTMLConfig
		if err := decodeStrict(raw, &c); err != nil {
			return nil, err
		}
		if rawURL == "" {
			return nil, configError(MsgURLRequired)
		}
		if c.Item == "" || c.Start == "" || c.Title == "" {
			return nil, configError(MsgRulesRequired)
		}
		for _, pattern := range []string{c.Item, c.Start, c.End, c.Title, c.Description, c.URL} {
			if pattern == "" {
				continue
			}
			if _, err := compileField(pattern); err != nil {
				return nil, err
			}
		}
		if c.TimeLayout == "" {
			c.TimeLayout = "15:04"
		}
		if !validLayout(c.TimeLayout) {
			return nil, configError(MsgBadLayout)
		}
		if err := checkZone(c.Timezone); err != nil {
			return nil, err
		}
		out = c
	case "xmltv":
		var c XMLTVConfig
		if err := decodeStrict(raw, &c); err != nil {
			return nil, err
		}
		c.File = strings.TrimSpace(c.File)
		c.Channel, c.Language = strings.TrimSpace(c.Channel), strings.TrimSpace(c.Language)
		if (rawURL == "") == (c.File == "") {
			return nil, configError(MsgXMLTVSource)
		}
		if c.File != "" && !fileNamePattern.MatchString(c.File) {
			return nil, configError(MsgBadFile)
		}
		if len(c.Channel) > 200 || len(c.Language) > 200 || !utf8.ValidString(c.Channel) || !utf8.ValidString(c.Language) {
			return nil, configError(MsgBadChannelField)
		}
		if err := checkZone(c.Timezone); err != nil {
			return nil, err
		}
		out = c
	case "stream":
		var c StreamConfig
		if err := decodeStrict(raw, &c); err != nil {
			return nil, err
		}
		if rawURL != "" {
			return nil, configError(MsgURLNotAllowed)
		}
		if len(c.Rules) == 0 {
			return nil, configError(MsgNeedRule)
		}
		rules, err := normalizeRules(c.Rules)
		if err != nil {
			return nil, err
		}
		c.Rules = rules
		if c.BackfillHours == 0 {
			c.BackfillHours = DefaultBackfillHours
		}
		if c.BackfillHours < 1 || c.BackfillHours > MaxBackfillHours {
			return nil, configError(MsgBadBackfill)
		}
		out = c
	case "hls_id3":
		var c HLSConfig
		if err := decodeStrict(raw, &c); err != nil {
			return nil, err
		}
		if rawURL != "" {
			return nil, configError(MsgURLNotAllowed)
		}
		c.Frame = strings.TrimSpace(c.Frame)
		if strings.HasPrefix(strings.ToUpper(c.Frame), "TXXX:") {
			c.Frame = "TXXX:" + c.Frame[5:]
		} else {
			c.Frame = strings.ToUpper(c.Frame)
		}
		if !framePattern.MatchString(c.Frame) {
			return nil, configError(MsgBadFrame)
		}
		if c.Frame == "TIT2" && len(c.Rules) == 0 {
			return nil, configError(MsgNeedRule)
		}
		rules, err := normalizeRules(c.Rules)
		if err != nil {
			return nil, err
		}
		c.Rules = rules
		if c.TrackTitles == nil {
			yes := true
			c.TrackTitles = &yes
		}
		out = c
	default:
		return nil, configError(MsgInvalidSource)
	}
	result, err := json.Marshal(out)
	if err != nil {
		return nil, configError(MsgInvalidSource)
	}
	return result, nil
}

func decodeStrict(raw []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return configError(MsgInvalidSource)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return configError(MsgInvalidSource)
	}
	return nil
}

func checkSourceURL(raw string) error {
	if len(raw) > maxURL {
		return configError(MsgBadURL)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return configError(MsgBadURL)
	}
	return nil
}

func checkZone(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > 64 || strings.EqualFold(name, "local") {
		return configError(MsgBadTimezone)
	}
	if _, err := time.LoadLocation(name); err != nil {
		return configError(MsgBadTimezone)
	}
	return nil
}

// LoadZone returns the named zone, or nil when name is empty or unknown.
func LoadZone(name string) *time.Location {
	if name == "" || checkZone(name) != nil {
		return nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return loc
}

// compileField compiles an extraction rule, which needs a capture group.
func compileField(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > maxPattern {
		return nil, configError(MsgLongRegexp)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, configError(MsgBadRegexp)
	}
	if re.NumSubexp() < 1 {
		return nil, configError(MsgNoGroup)
	}
	return re, nil
}

// validLayout accepts Go time layouts of at most 64 bytes that contain an
// hour and round-trip a reference time.
func validLayout(layout string) bool {
	if len(layout) > 64 || !utf8.ValidString(layout) {
		return false
	}
	ref := time.Date(2026, 12, 10, 21, 45, 30, 0, time.UTC)
	text := ref.Format(layout)
	parsed, err := time.Parse(layout, text)
	return err == nil && parsed.Hour() == ref.Hour() && parsed.Minute() == ref.Minute()
}

func normalizeRules(rules []StreamRule) ([]StreamRule, error) {
	if len(rules) > maxRules {
		return nil, configError(MsgBadRules)
	}
	out := make([]StreamRule, 0, len(rules))
	for _, rule := range rules {
		if rule.Pattern == "" || len(rule.Pattern) > maxPattern || len(rule.Title) > maxPattern || !utf8.ValidString(rule.Title) {
			return nil, configError(MsgBadRules)
		}
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			return nil, configError(MsgBadRules)
		}
		if rule.Mode == "" {
			rule.Mode = "span"
		}
		if rule.MaxMinutes == 0 {
			rule.MaxMinutes = DefaultMaxMinutes
		}
		if (rule.Mode != "span" && rule.Mode != "marker") || rule.MaxMinutes < 1 || rule.MaxMinutes > MaxMaxMinutes {
			return nil, configError(MsgBadRules)
		}
		out = append(out, rule)
	}
	return out, nil
}

// Timezone returns the time zone named in a normalised config, or "".
func Timezone(raw json.RawMessage) string {
	var c struct {
		Timezone string `json:"timezone"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.Timezone
}

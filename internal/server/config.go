package server

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// ConfigVersion is the version of the configuration document.
const ConfigVersion = 1

// ConfigDocument is an exported configuration: the settings saved in the
// web interface and every station with its options, extra streams, daily
// archive rule, programme sources and retention. Its stations array can be
// used as OASA_STATIONS as it is. Secrets are left out unless
// ContainsSecrets is set.
type ConfigDocument struct {
	Version         int               `json:"oasa_config"`
	ExportedAt      string            `json:"exported_at,omitempty"`
	ContainsSecrets bool              `json:"contains_secrets"`
	Settings        map[string]string `json:"settings"`
	Stations        []StationSpec     `json:"stations"`
	// ObservedServers are the observed Icecast and SHOUTcast servers in
	// OASA_SERVERS form; StationOptions are, per station slug, the options
	// OASA_STATIONS does not carry (see config_options.go).
	ObservedServers []observer.ServerSpec         `json:"observed_servers,omitempty"`
	StationOptions  map[string]StationOptionsSpec `json:"station_options,omitempty"`
}

// ExportConfig builds the configuration document of db.
func ExportConfig(ctx context.Context, db rowQuerier, includeSecrets bool, now time.Time) (ConfigDocument, error) {
	doc := ConfigDocument{Version: ConfigVersion, ExportedAt: now.UTC().Format(time.RFC3339), ContainsSecrets: includeSecrets,
		Settings: map[string]string{}, Stations: []StationSpec{}}
	saved, err := storedSettings(ctx, db)
	if err != nil {
		return doc, err
	}
	for key, value := range saved {
		d, ok := settings.Find(key)
		if !ok || d.Bootstrap || d.Kind == settings.Secret && !includeSecrets {
			continue
		}
		doc.Settings[key] = value
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id,s.slug,s.name,s.stream_url,COALESCE(s.description,''),COALESCE(s.segment_minutes,5),
		COALESCE(s.retention_days,30),p.station_id IS NOT NULL,COALESCE(sp.profile,'legacy'),COALESCE(i.desired,s.auto_start,1),
		COALESCE(o.user_agent,''),COALESCE(o.timezone,''),COALESCE(l.label,''),COALESCE(parent.slug,''),
		COALESCE(s.mode,''),COALESCE(s.transcode_codec,''),COALESCE(s.bitrate,'')
		FROM stations s LEFT JOIN go_retention_policies p ON p.station_id=s.id LEFT JOIN station_profiles sp ON sp.station_id=s.id
		LEFT JOIN go_station_intents i ON i.station_id=s.id LEFT JOIN go_station_options o ON o.station_id=s.id
		LEFT JOIN go_station_streams l ON l.station_id=s.id LEFT JOIN stations parent ON parent.id=l.parent_id
		ORDER BY l.station_id IS NOT NULL,s.id`)
	if err != nil {
		return doc, err
	}
	type stationRow struct {
		id   int64
		spec StationSpec
	}
	var list []stationRow
	for rows.Next() {
		var r stationRow
		var days int
		var enabled, record bool
		if err := rows.Scan(&r.id, &r.spec.Slug, &r.spec.Name, &r.spec.URL, &r.spec.Description, &r.spec.SegmentMinutes, &days, &enabled,
			&r.spec.Profile, &record, &r.spec.UserAgent, &r.spec.TimeZone, &r.spec.StreamLabel, &r.spec.Parent,
			&r.spec.Mode, &r.spec.TranscodeCodec, &r.spec.Bitrate); err != nil {
			rows.Close()
			return doc, err
		}
		if days >= 1 && days <= 3650 {
			r.spec.Retention = &RetentionSpec{Days: days, Enabled: enabled}
		}
		r.spec.Record = &record
		// Only the station form settings use the mode, and only a mode that
		// the recorder accepts can be imported again.
		if _, _, err := recorder.LegacyEncoding(r.spec.Mode, r.spec.TranscodeCodec, r.spec.Bitrate, "mp3"); err != nil || r.spec.Profile != "legacy" {
			r.spec.Mode = ""
		}
		if r.spec.Mode != "transcode" {
			r.spec.TranscodeCodec, r.spec.Bitrate = "", ""
		}
		list = append(list, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return doc, err
	}
	ids := map[string]int64{}
	for _, r := range list {
		spec := r.spec
		ids[spec.Slug] = r.id
		if spec.Parent == "" {
			spec.StreamLabel = ""
		}
		titles, err := loadTitleOptions(ctx, db, r.id)
		if err != nil {
			return doc, err
		}
		spec.Capture, spec.MetadataLog, spec.TitleOrder, spec.TitleIgnore = titles.Capture, titles.MetadataLog, titles.TitleOrder, titles.TitleIgnore
		if spec.Mode == "transcode" {
			sound, err := loadStationSound(ctx, db, r.id)
			if err != nil {
				return doc, err
			}
			// A stored bit rate above today's limits is exported without them.
			if sound != (recorder.Sound{}) && sound.Check(spec.TranscodeCodec, spec.Bitrate) == nil {
				spec.Sound = &sound
			}
		}
		place, err := loadStationLocation(ctx, db, r.id)
		if err != nil {
			return doc, err
		}
		if place.Name != "" || place.Country != "" || place.Lat != nil {
			spec.Location = &LocationSpec{Name: place.Name, Country: place.Country, Lat: place.Lat, Lon: place.Lon}
		}
		if spec.Archive, err = exportRule(ctx, db, r.id); err != nil {
			return doc, err
		}
		if spec.EPG, err = exportEPG(ctx, db, r.id); err != nil {
			return doc, err
		}
		doc.Stations = append(doc.Stations, spec)
	}
	if err := exportConfigExtras(ctx, db, &doc, ids); err != nil {
		return doc, err
	}
	return doc, nil
}

func exportRule(ctx context.Context, db rowQuerier, station int64) (*ArchiveSpec, error) {
	var a ArchiveSpec
	var enabled, deleteAfter, indexes bool
	var destinations string
	err := db.QueryRowContext(ctx, `SELECT enabled,upload,item_prefix,format,first_day,delete_after_verify,rights_confirmed_at,
		delete_recordings,destinations,period,update_metadata,late_transcripts,late_audio,skip_partial,upload_indexes,upload_clips
		FROM go_daily_archive_rules WHERE station_id=?`, station).Scan(&enabled, &a.Upload, &a.ItemPrefix, &a.Format, &a.FirstDay,
		&deleteAfter, &a.RightsConfirmedAt, &a.DeleteRecordings, &destinations, &a.Period, &a.UpdateMetadata, &a.LateTranscripts,
		&a.LateAudio, &a.SkipPartial, &indexes, &a.UploadClips)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.Disabled, a.KeepDayFiles = !enabled, !deleteAfter
	a.RightsConfirmed = a.RightsConfirmedAt != ""
	a.Destinations = parseDestinationList(destinations)
	if !indexes {
		a.UploadIndexes = &indexes
	}
	return &a, nil
}

func exportEPG(ctx context.Context, db rowQuerier, station int64) ([]EPGSpec, error) {
	rows, err := db.QueryContext(ctx, `SELECT kind,label,url,config,priority,refresh_seconds,enabled,user_agent
		FROM go_epg_sources WHERE station_id=? ORDER BY id`, station)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []EPGSpec
	for rows.Next() {
		var e EPGSpec
		var config string
		var refresh int
		var enabled bool
		if err := rows.Scan(&e.Kind, &e.Label, &e.URL, &config, &e.Priority, &refresh, &enabled, &e.UserAgent); err != nil {
			return nil, err
		}
		if config != "" && config != "{}" {
			e.Config = json.RawMessage(config)
		}
		if refresh > 0 {
			e.Refresh = (time.Duration(refresh) * time.Second).String()
		}
		e.Enabled = &enabled
		list = append(list, e)
	}
	return list, rows.Err()
}

// ConfigChange is one difference an import would make.
type ConfigChange struct {
	Kind   string   `json:"kind"`
	Key    string   `json:"key"`
	Action string   `json:"action"`
	From   string   `json:"from,omitempty"`
	To     string   `json:"to,omitempty"`
	Fields []string `json:"fields,omitempty"`
	// Reason tells why a setting is skipped: "locked" to the environment of
	// this server, "file" for a program or file that this machine does not
	// have, otherwise a secret is missing.
	Reason string `json:"reason,omitempty"`
}

// ConfigDiff lists what an import changes. Nothing is ever deleted.
type ConfigDiff struct {
	Settings []ConfigChange `json:"settings"`
	Stations []ConfigChange `json:"stations"`
	Rules    []ConfigChange `json:"rules"`
	Servers  []ConfigChange `json:"servers"`
	Options  []ConfigChange `json:"options"`
	Applied  bool           `json:"applied"`
}

// ParseConfig reads and validates a configuration document. Unknown keys
// are refused.
func ParseConfig(raw []byte) (ConfigDocument, error) {
	var doc ConfigDocument
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		return doc, fmt.Errorf("the file is not an OASA configuration: %v", err)
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return doc, errors.New("the file is not an OASA configuration: trailing data")
	}
	if doc.Version != ConfigVersion {
		return doc, fmt.Errorf("unsupported configuration version %d", doc.Version)
	}
	for key := range doc.Settings {
		d, ok := settings.Find(key)
		if !ok || d.Bootstrap {
			return doc, fmt.Errorf("unknown setting %s", key)
		}
		if _, valid := settings.CleanFor(key, doc.Settings[key]); !valid {
			return doc, fmt.Errorf("%s: the value is too long or contains line breaks", key)
		}
	}
	stations, err := json.Marshal(doc.Stations)
	if err != nil {
		return doc, err
	}
	// A station can hold more programme sources than the interface lets an
	// admin add, as sources removed from OASA_STATIONS are only disabled.
	specs, err := parseStationSpecs(string(stations), math.MaxInt)
	if err != nil {
		return doc, err
	}
	doc.Stations = specs
	if err := validateConfigExtras(&doc); err != nil {
		return doc, err
	}
	return doc, nil
}

func configKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// specFields lists the top-level JSON fields in which a and b differ.
func specFields(a, b StationSpec) []string {
	var fields []string
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := 0; i < va.NumField(); i++ {
		name := strings.Split(va.Type().Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" || name == "archive" {
			continue
		}
		ja, _ := json.Marshal(va.Field(i).Interface())
		jb, _ := json.Marshal(vb.Field(i).Interface())
		if !bytes.Equal(ja, jb) {
			fields = append(fields, name)
		}
	}
	return fields
}

// secretGroups are settings that are refused while a secret they belong to
// is missing. A document without secrets has only this half of each group.
var secretGroups = []struct{ secrets, keys []string }{
	{[]string{"OASA_TELEGRAM_TOKEN"}, []string{"OASA_TELEGRAM_BOT_NAME", "OASA_TELEGRAM_USERS", "OASA_TELEGRAM_CHATS",
		"OASA_TELEGRAM_ADMINS", "OASA_TELEGRAM_ALERT_CHATS"}},
	{[]string{"OASA_S3_ACCESS_KEY", "OASA_S3_SECRET_KEY"}, []string{"OASA_S3_ENDPOINT", "OASA_S3_BUCKET"}},
	{[]string{"OASA_FTP_PASSWORD"}, []string{"OASA_FTP_URL", "OASA_FTP_USER"}},
	{[]string{"OASA_BACKUP_KEY"}, []string{"OASA_BACKUP_DESTINATION"}},
	{[]string{"OASA_TRANSCRIBE_API_KEY"}, []string{"OASA_TRANSCRIBE_API_URL", "OASA_TRANSCRIBE_API_MODEL"}},
	{[]string{"OASA_WORKERS_AI_TOKEN"}, []string{"OASA_WORKERS_AI_ACCOUNT"}},
}

// withoutLocked returns doc without the settings that this server takes from
// the environment only. A document whose secret is left out counts as one
// without secrets, so that the settings that need the secret are left out too.
func withoutLocked(doc ConfigDocument, env func(string) string) ConfigDocument {
	doc.Settings = maps.Clone(doc.Settings)
	for key := range doc.Settings {
		if settings.Locked(env, key) {
			delete(doc.Settings, key)
			if d, _ := settings.Find(key); d.Kind == settings.Secret {
				doc.ContainsSecrets = false
			}
		}
	}
	return doc
}

// settingsWithoutSecret returns the settings of a document without secrets
// that this server cannot use, because a secret they need is neither in the
// document nor set here. The import skips them instead of refusing the whole
// document, its stations included.
func settingsWithoutSecret(doc ConfigDocument, saved map[string]string, env func(string) string) map[string]bool {
	skip := map[string]bool{}
	if doc.ContainsSecrets {
		return skip
	}
	get := settings.Lookup(saved, env)
	missing := func(secrets ...string) bool {
		for _, key := range secrets {
			if doc.Settings[key] == "" && get(key) == "" {
				return true
			}
		}
		return false
	}
	for _, group := range secretGroups {
		if !missing(group.secrets...) {
			continue
		}
		if _, off := saved["OASA_TELEGRAM_TOKEN"]; off && group.secrets[0] == "OASA_TELEGRAM_TOKEN" && !settings.Locked(env, "OASA_TELEGRAM_TOKEN") {
			continue // a bot turned off by clearing its token keeps its other settings
		}
		for _, key := range group.keys {
			skip[key] = doc.Settings[key] != ""
		}
	}
	if doc.Settings["OASA_TELEGRAM_MODE"] == "webhook" && !missing("OASA_TELEGRAM_TOKEN") && missing("OASA_TELEGRAM_SECRET") {
		skip["OASA_TELEGRAM_MODE"] = true
	}
	// Stations declared with a private copy need its destination. They are
	// also in the stations of the document.
	if specs, err := ParseStationSpecs(doc.Settings["OASA_STATIONS"]); err == nil {
		used := StationDestinations(specs)
		skip["OASA_STATIONS"] = used[destination.NameS3] && missing("OASA_S3_ACCESS_KEY", "OASA_S3_SECRET_KEY") ||
			used[destination.NameFTP] && missing("OASA_FTP_PASSWORD")
	}
	return skip
}

// settingsWithoutFile returns the programs and files of a document that this
// machine does not have, as in a document made on another machine. Startup
// refuses them, so the import skips them instead of refusing the whole
// document, its stations included.
func settingsWithoutFile(doc ConfigDocument, saved map[string]string, env func(string) string) map[string]bool {
	skip, current := map[string]bool{}, settings.Lookup(saved, env)
	for _, key := range []string{"OASA_FFMPEG", "OASA_FFPROBE"} {
		if path := strings.TrimSpace(doc.Settings[key]); path != "" {
			_, err := exec.LookPath(path)
			skip[key] = err != nil
		}
	}
	// whisper.cpp needs its program and its model together.
	program, model := strings.TrimSpace(doc.Settings["OASA_WHISPER_CLI"]), strings.TrimSpace(doc.Settings["OASA_WHISPER_MODEL"])
	if program != "" || model != "" {
		_, err := transcribe.NewWhisperCPP(cmp.Or(program, current("OASA_WHISPER_CLI")), cmp.Or(model, current("OASA_WHISPER_MODEL")), 0)
		skip["OASA_WHISPER_CLI"], skip["OASA_WHISPER_MODEL"] = err != nil, err != nil
	}
	return skip
}

// savedSettings counts the settings that an import saves.
func (d ConfigDiff) savedSettings() int {
	n := 0
	for _, change := range d.Settings {
		if change.Action != "skip" {
			n++
		}
	}
	return n
}

// ImportConfig compares doc with db and, unless dryRun, applies it:
// settings are validated like the settings page (validate gets the complete
// effective configuration), stations are created or updated and rules
// changed. Nothing is deleted. Settings that this server takes from the
// environment only, settings that need a secret which a document without
// secrets lacks, and programs and files that this machine does not have, are
// only listed, with the action "skip".
func ImportConfig(ctx context.Context, db *sql.DB, doc ConfigDocument, dryRun bool, env func(string) string,
	validate func(get func(string) string) error, now time.Time) (ConfigDiff, error) {
	diff := ConfigDiff{Settings: []ConfigChange{}, Stations: []ConfigChange{}, Rules: []ConfigChange{},
		Servers: []ConfigChange{}, Options: []ConfigChange{}}
	// The settings are read, checked and written in one transaction, like
	// those of the settings page. A dry run only reads.
	var q rowQuerier = db
	var tx *sql.Tx
	if !dryRun && len(doc.Settings) > 0 {
		var err error
		if tx, err = db.BeginTx(ctx, nil); err != nil {
			return diff, err
		}
		defer tx.Rollback()
		q = tx
	}
	saved, err := storedSettings(ctx, q)
	if err != nil {
		return diff, err
	}
	next := maps.Clone(saved)
	usable := withoutLocked(doc, env)
	changed, skip, noFile := map[string]string{}, settingsWithoutSecret(usable, saved, env), settingsWithoutFile(usable, saved, env)
	for _, key := range configKeys(doc.Settings) {
		value, _ := settings.CleanFor(key, doc.Settings[key])
		d, _ := settings.Find(key)
		if settings.Locked(env, key) {
			if d.Kind == settings.Secret {
				value = ""
			}
			diff.Settings = append(diff.Settings, ConfigChange{Kind: "setting", Key: key, Action: "skip", Reason: "locked", To: value})
			continue
		}
		if old, ok := saved[key]; ok && old == value {
			continue
		}
		if skip[key] {
			diff.Settings = append(diff.Settings, ConfigChange{Kind: "setting", Key: key, Action: "skip", To: value})
			continue
		}
		if noFile[key] {
			diff.Settings = append(diff.Settings, ConfigChange{Kind: "setting", Key: key, Action: "skip", Reason: "file", To: value})
			continue
		}
		change := ConfigChange{Kind: "setting", Key: key, Action: "set", From: saved[key], To: value}
		if _, ok := saved[key]; !ok {
			change.From = ""
		}
		if d.Kind == settings.Secret {
			change.From, change.To = "", ""
		}
		diff.Settings = append(diff.Settings, change)
		next[key], changed[key] = value, value
	}
	if len(changed) > 0 && validate != nil {
		if err := validate(settings.Effective(next, env)); err != nil {
			return diff, err
		}
	}
	current, err := ExportConfig(ctx, db, false, now)
	if err != nil {
		return diff, err
	}
	existing := map[string]StationSpec{}
	for _, spec := range current.Stations {
		existing[spec.Slug] = spec
	}
	for _, spec := range doc.Stations {
		old, ok := existing[spec.Slug]
		if !ok {
			diff.Stations = append(diff.Stations, ConfigChange{Kind: "station", Key: spec.Slug, Action: "create", To: spec.Name})
			if spec.Archive != nil {
				diff.Rules = append(diff.Rules, ConfigChange{Kind: "rule", Key: spec.Slug, Action: "create"})
			}
			continue
		}
		if spec.Mode == "" {
			// An older document does not carry the mode; it is kept.
			old.Mode, old.TranscodeCodec, old.Bitrate = "", "", ""
		}
		if fields := specFields(old, spec); len(fields) > 0 {
			diff.Stations = append(diff.Stations, ConfigChange{Kind: "station", Key: spec.Slug, Action: "update", Fields: fields})
		}
		if spec.Archive != nil {
			ja, _ := json.Marshal(old.Archive)
			jb, _ := json.Marshal(spec.Archive)
			if !bytes.Equal(ja, jb) {
				action := "update"
				if old.Archive == nil {
					action = "create"
				}
				diff.Rules = append(diff.Rules, ConfigChange{Kind: "rule", Key: spec.Slug, Action: action})
			}
		}
	}
	known := map[string]bool{}
	for slug := range existing {
		known[slug] = true
	}
	for _, spec := range doc.Stations {
		known[spec.Slug] = true
	}
	if err := diffConfigExtras(ctx, db, doc, current, known, &diff); err != nil {
		return diff, err
	}
	if dryRun {
		return diff, nil
	}
	if tx != nil {
		if err := writeSettings(ctx, tx, changed, now); err != nil {
			return diff, err
		}
		if err := tx.Commit(); err != nil {
			return diff, err
		}
	}
	if err := syncStations(ctx, db, doc.Stations, now, false); err != nil {
		return diff, err
	}
	if err := applyConfigExtras(ctx, db, doc, now); err != nil {
		return diff, err
	}
	diff.Applied = true
	return diff, nil
}

func (s *Server) exportConfig(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	include := false
	if r.Method == http.MethodPost {
		var request struct {
			IncludeSecrets bool   `json:"include_secrets"`
			Password       string `json:"password"`
		}
		if decodeJSON(w, r, &request) != nil {
			failure(w, http.StatusBadRequest, "Invalid request")
			return
		}
		if request.IncludeSecrets {
			if err := s.confirmPassword(r.Context(), user, request.Password); err != nil {
				confirmFailure(w, err)
				return
			}
			include = true
		}
	}
	doc, err := ExportConfig(r.Context(), s.DB, include, s.clock())
	if err != nil {
		log.Printf("configuration export: %v", err)
		failure(w, http.StatusInternalServerError, "The configuration cannot be exported")
		return
	}
	if include {
		log.Printf("configuration with secrets exported by user %d", user.ID)
	}
	w.Header().Set("Content-Disposition", `attachment; filename="oasa-config-`+s.clock().UTC().Format("20060102T150405Z")+`.json"`)
	jsonResponse(w, http.StatusOK, doc)
}

func (s *Server) importConfig(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Document json.RawMessage `json:"document"`
		DryRun   bool            `json:"dry_run"`
		Password string          `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || len(request.Document) == 0 {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if !request.DryRun {
		if err := s.confirmPassword(r.Context(), user, request.Password); err != nil {
			confirmFailure(w, err)
			return
		}
	}
	doc, err := ParseConfig(request.Document)
	if err != nil {
		failure(w, http.StatusBadRequest, err.Error())
		return
	}
	var validate func(func(string) string) error
	if s.Settings != nil {
		validate = s.Settings.Validate
	}
	if len(doc.Settings) > 0 && validate == nil {
		failure(w, http.StatusServiceUnavailable, "Settings cannot be changed in this mode")
		return
	}
	diff, err := ImportConfig(r.Context(), s.DB, doc, request.DryRun, s.Settings.env(), validate, s.clock())
	if err != nil {
		failure(w, http.StatusBadRequest, err.Error())
		return
	}
	restart := false
	if diff.Applied {
		s.importedLinks(r.Context(), diff)
		if diff.savedSettings() > 0 {
			if restart, err = s.settingsPending(r.Context(), s.DB); err != nil {
				log.Printf("configuration import: %v", err)
				restart = true
			}
		}
		log.Printf("configuration imported by user %d: %d settings, %d stations, %d rules, %d servers, %d options", user.ID,
			diff.savedSettings(), len(diff.Stations), len(diff.Rules), len(diff.Servers), len(diff.Options))
	}
	jsonResponse(w, http.StatusOK, map[string]any{"diff": diff, "restart_required": restart,
		"contains_secrets": doc.ContainsSecrets})
}

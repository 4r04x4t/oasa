package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/transcribe"
	"onlineaudiostreamarchiver/internal/usage"
)

// The configuration document also carries what OASA_STATIONS does not:
// the observed Icecast and SHOUTcast servers ("observed_servers", in
// OASA_SERVERS form) and, per station slug, the track statistics options,
// the automatic transcription rule, the automatic summary and translation
// rule, the data and storage caps and the link to an observed mount
// ("station_options"). These are kept outside the stations array, so that
// array stays usable as OASA_STATIONS as it is. Only options that differ
// from the defaults (or have a stored rule or link) are exported; an import
// creates or updates them and never deletes anything.

// StationOptionsSpec is a station's exported options beyond OASA_STATIONS.
type StationOptionsSpec struct {
	TrackStats    *TrackStatsSpec    `json:"track_stats,omitempty"`
	Transcription *TranscriptionSpec `json:"transcription,omitempty"`
	LLM           *LLMAutoSpec       `json:"llm,omitempty"`
	// Caps are the station's data and storage caps (usage-caps).
	Caps *StationCapsSpec `json:"caps,omitempty"`
	// ObservedMount links the station to a mount of an observed server.
	ObservedMount *ObservedMountSpec `json:"observed_mount,omitempty"`
}

// TrackStatsSpec is a station's track statistics options.
type TrackStatsSpec struct {
	Enabled         bool     `json:"enabled"`
	StripQualifiers bool     `json:"strip_qualifiers"`
	MinSeconds      int      `json:"min_seconds"`
	Ignore          []string `json:"ignore"`
}

// TranscriptionSpec is a station's automatic transcription rule. The daily
// window is stored and exported in UTC (HH:MM).
type TranscriptionSpec struct {
	Enabled     bool     `json:"enabled"`
	Mode        string   `json:"mode"`
	Titles      []string `json:"titles"`
	Categories  []string `json:"categories"`
	WindowStart string   `json:"window_start_utc"`
	WindowEnd   string   `json:"window_end_utc"`
	Language    string   `json:"language"`
}

// StationCapsSpec is a station's storage cap, its action ("" uses the
// global one) and its monthly incoming data cap; 0 means no cap.
type StationCapsSpec struct {
	StorageCapBytes  int64  `json:"storage_cap_bytes"`
	StorageCapAction string `json:"storage_cap_action,omitempty"`
	DataCapInBytes   int64  `json:"data_cap_in_bytes"`
}

// ObservedMountSpec links a station to a mount (icecast-observer): Server is
// the base_url of the observed server, TitleSource "stream" or "status".
type ObservedMountSpec struct {
	Server      string `json:"server"`
	Mount       string `json:"mount"`
	TitleSource string `json:"title_source"`
}

// LLMAutoSpec is a station's automatic summary and translation rule.
type LLMAutoSpec struct {
	SummarizeDay    bool     `json:"summarize_day"`
	TranslateTo     []string `json:"translate_to"`
	SummaryLanguage string   `json:"summary_language,omitempty"`
	InNotes         bool     `json:"in_notes"`
}

// configExecer is a database or transaction that can also write; the
// observer store needs it for its queries.
type configExecer interface {
	rowQuerier
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// exportConfigExtras fills the observed servers and the station options of
// doc. slugs maps station ids to slugs.
func exportConfigExtras(ctx context.Context, db rowQuerier, doc *ConfigDocument, ids map[string]int64) error {
	if q, ok := db.(configExecer); ok {
		servers, err := observer.ExportServers(ctx, q)
		if err != nil {
			return err
		}
		if len(servers) > 0 {
			doc.ObservedServers = servers
		}
	}
	options := map[string]StationOptionsSpec{}
	for slug, id := range ids {
		spec, err := exportStationOptions(ctx, db, id)
		if err != nil {
			return err
		}
		if spec.TrackStats != nil || spec.Transcription != nil || spec.LLM != nil || spec.Caps != nil || spec.ObservedMount != nil {
			options[slug] = spec
		}
	}
	if len(options) > 0 {
		doc.StationOptions = options
	}
	return nil
}

func exportStationOptions(ctx context.Context, db rowQuerier, id int64) (StationOptionsSpec, error) {
	var spec StationOptionsSpec
	stats, err := loadTrackStatsOptions(ctx, db, id)
	if err != nil {
		return spec, err
	}
	defaults := defaultTrackStatsOptions()
	if stats.Enabled != defaults.Enabled || stats.StripQualifiers != defaults.StripQualifiers || stats.MinSeconds != defaults.MinSeconds ||
		len(stats.Ignore) > 0 {
		spec.TrackStats = &TrackStatsSpec{Enabled: stats.Enabled, StripQualifiers: stats.StripQualifiers, MinSeconds: stats.MinSeconds,
			Ignore: append([]string{}, stats.Ignore...)}
	}
	var enabled, start, end int
	var mode, titles, categories, language string
	err = db.QueryRowContext(ctx, `SELECT enabled,mode,titles,categories,window_start,window_end,language FROM go_transcribe_auto
		WHERE station_id=?`, id).Scan(&enabled, &mode, &titles, &categories, &start, &end, &language)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return spec, err
	default:
		t := &TranscriptionSpec{Enabled: enabled == 1, Mode: mode, Titles: []string{}, Categories: []string{},
			WindowStart: minuteText(start), WindowEnd: minuteText(end), Language: language}
		_ = json.Unmarshal([]byte(titles), &t.Titles)
		_ = json.Unmarshal([]byte(categories), &t.Categories)
		if t.Titles == nil {
			t.Titles = []string{}
		}
		if t.Categories == nil {
			t.Categories = []string{}
		}
		spec.Transcription = t
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM go_llm_auto WHERE station_id=?`, id).Scan(&exists); err != nil {
		return spec, err
	}
	if exists > 0 {
		rule, err := loadLLMAutoRule(ctx, db, id)
		if err != nil {
			return spec, err
		}
		spec.LLM = &LLMAutoSpec{SummarizeDay: rule.SummarizeDay, TranslateTo: append([]string{}, rule.TranslateTo...),
			SummaryLanguage: rule.SummaryLanguage, InNotes: rule.InNotes}
	}
	var caps StationCapsSpec
	err = db.QueryRowContext(ctx, `SELECT storage_cap_bytes,storage_cap_action,data_cap_in_bytes FROM go_station_options WHERE station_id=?`, id).
		Scan(&caps.StorageCapBytes, &caps.StorageCapAction, &caps.DataCapInBytes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return spec, err
	}
	if caps != (StationCapsSpec{}) {
		spec.Caps = &caps
	}
	var link ObservedMountSpec
	err = db.QueryRowContext(ctx, `SELECT s.base_url,m.mount,l.title_source FROM go_observed_links l
		JOIN go_observed_mounts m ON m.id=l.mount_id JOIN go_observed_servers s ON s.id=m.server_id WHERE l.station_id=?`, id).
		Scan(&link.Server, &link.Mount, &link.TitleSource)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return spec, err
	}
	if link != (ObservedMountSpec{}) {
		spec.ObservedMount = &link
	}
	return spec, nil
}

// validate checks the options like the station forms do.
func (o StationOptionsSpec) validate() error {
	if t := o.TrackStats; t != nil {
		options := trackStatsOptions{Enabled: t.Enabled, StripQualifiers: t.StripQualifiers, MinSeconds: t.MinSeconds, Ignore: t.Ignore}
		if options.Ignore == nil {
			options.Ignore = []string{}
		}
		if _, err := options.engineOptions(); err != nil {
			return fmt.Errorf("track statistics: %v", err)
		}
		if _, err := encodeIgnore(options.Ignore); err != nil {
			return fmt.Errorf("track statistics: %v", err)
		}
	}
	if t := o.Transcription; t != nil {
		_, ok1 := cleanList(t.Titles)
		_, ok2 := cleanList(t.Categories)
		_, ok3 := parseMinute(t.WindowStart)
		_, ok4 := parseMinute(t.WindowEnd)
		language := t.Language
		if language == "" {
			language = "auto"
		}
		if !ok1 || !ok2 || !ok3 || !ok4 || !transcribe.ValidLanguage(language) || t.Mode != "programmes" && t.Mode != "speech" && t.Mode != "all" {
			return errors.New("invalid automatic transcription settings")
		}
		if titles, _ := cleanList(t.Titles); t.Mode == "programmes" && len(titles)+len(t.Categories) == 0 {
			return errors.New("automatic transcription: choose at least one programme title or category")
		}
	}
	if l := o.LLM; l != nil {
		targets, err := llm.ParseLanguages(strings.Join(l.TranslateTo, ","))
		if err != nil || len(targets) > 8 || l.SummaryLanguage != "" && !llm.ValidLanguage(l.SummaryLanguage) {
			return errors.New("invalid automatic summary settings")
		}
	}
	if c := o.Caps; c != nil {
		if c.StorageCapBytes < 0 || c.StorageCapBytes > 1<<60 || c.StorageCapBytes > 0 && c.StorageCapBytes < 1<<20 ||
			c.DataCapInBytes < 0 || c.DataCapInBytes > 1<<60 || !usage.ValidAction(c.StorageCapAction, true) {
			return errors.New("invalid caps")
		}
	}
	if m := o.ObservedMount; m != nil {
		// A status page can list a mount without an address, which has no name.
		base, _, err := observer.NormalizeBaseURL(m.Server)
		if err != nil || len(m.Mount) > 300 || m.TitleSource != "stream" && m.TitleSource != "status" {
			return errors.New("invalid observed mount")
		}
		m.Server = base
	}
	return nil
}

// validateConfigExtras checks the observed servers and station options of
// a parsed document.
func validateConfigExtras(doc *ConfigDocument) error {
	if len(doc.ObservedServers) > 0 {
		raw, err := json.Marshal(doc.ObservedServers)
		if err != nil {
			return err
		}
		servers, err := observer.ParseServerSpecs(string(raw))
		if err != nil {
			return fmt.Errorf("observed_servers: %v", strings.TrimPrefix(err.Error(), "OASA_SERVERS "))
		}
		doc.ObservedServers = servers
	}
	for _, slug := range configKeys(doc.StationOptions) {
		if !stationSlug.MatchString(slug) {
			return fmt.Errorf("station_options: invalid station %q", slug)
		}
		if err := doc.StationOptions[slug].validate(); err != nil {
			return fmt.Errorf("station_options %s: %v", slug, err)
		}
	}
	return nil
}

func jsonEqual(a, b any) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return bytes.Equal(ja, jb)
}

// diffConfigExtras adds the server and option changes of doc to diff.
// known are the slugs that exist after the import (in db or created by it).
func diffConfigExtras(ctx context.Context, db *sql.DB, doc ConfigDocument, current ConfigDocument, known map[string]bool,
	diff *ConfigDiff) error {
	servers := map[string]observer.ServerSpec{}
	for _, s := range current.ObservedServers {
		servers[s.BaseURL] = s
	}
	for _, s := range doc.ObservedServers {
		old, ok := servers[s.BaseURL]
		switch {
		case !ok:
			diff.Servers = append(diff.Servers, ConfigChange{Kind: "server", Key: s.BaseURL, Action: "create", To: s.Label})
		case !jsonEqual(old, s):
			diff.Servers = append(diff.Servers, ConfigChange{Kind: "server", Key: s.BaseURL, Action: "update"})
		}
		servers[s.BaseURL] = s
	}
	for _, slug := range configKeys(doc.StationOptions) {
		if !known[slug] {
			return fmt.Errorf("station_options: unknown station %s", slug)
		}
		next, old := doc.StationOptions[slug], current.StationOptions[slug]
		var fields []string
		if next.TrackStats != nil && !jsonEqual(normalizedTrackStats(next.TrackStats), old.TrackStats) {
			fields = append(fields, "track_stats")
		}
		if next.Transcription != nil && !jsonEqual(normalizedTranscription(next.Transcription), old.Transcription) {
			fields = append(fields, "transcription")
		}
		if next.LLM != nil && !jsonEqual(normalizedLLM(next.LLM), old.LLM) {
			fields = append(fields, "llm")
		}
		if next.Caps != nil && !jsonEqual(next.Caps, capsOrZero(old.Caps)) {
			fields = append(fields, "caps")
		}
		if next.ObservedMount != nil && !jsonEqual(next.ObservedMount, old.ObservedMount) {
			if _, ok := servers[next.ObservedMount.Server]; !ok {
				return fmt.Errorf("station_options %s: observed_mount names a server that is not observed", slug)
			}
			fields = append(fields, "observed_mount")
		}
		if len(fields) > 0 {
			diff.Options = append(diff.Options, ConfigChange{Kind: "options", Key: slug, Action: "update", Fields: fields})
		}
	}
	return nil
}

func normalizedTrackStats(t *TrackStatsSpec) *TrackStatsSpec {
	out := *t
	out.Ignore = append([]string{}, t.Ignore...)
	defaults := defaultTrackStatsOptions()
	if !out.Enabled && out.StripQualifiers == defaults.StripQualifiers && out.MinSeconds == defaults.MinSeconds && len(out.Ignore) == 0 {
		return nil
	}
	return &out
}

func normalizedTranscription(t *TranscriptionSpec) *TranscriptionSpec {
	out := *t
	out.Titles, _ = cleanList(t.Titles)
	out.Categories, _ = cleanList(t.Categories)
	if out.Language == "" {
		out.Language = "auto"
	}
	return &out
}

func normalizedLLM(l *LLMAutoSpec) *LLMAutoSpec {
	out := *l
	targets, _ := llm.ParseLanguages(strings.Join(l.TranslateTo, ","))
	out.TranslateTo = append([]string{}, targets...)
	return &out
}

// applyConfigExtras writes the observed servers and the station options.
func applyConfigExtras(ctx context.Context, db *sql.DB, doc ConfigDocument, now time.Time) error {
	if len(doc.ObservedServers) > 0 {
		if err := observer.ImportServers(ctx, db, doc.ObservedServers, now); err != nil {
			return fmt.Errorf("observed servers: %w", err)
		}
	}
	slugs := configKeys(doc.StationOptions)
	sort.Strings(slugs)
	for _, slug := range slugs {
		var id int64
		if err := db.QueryRowContext(ctx, `SELECT id FROM stations WHERE slug=?`, slug).Scan(&id); err != nil {
			return fmt.Errorf("station %s: %w", slug, err)
		}
		if err := applyStationOptions(ctx, db, id, doc.StationOptions[slug], now); err != nil {
			return fmt.Errorf("station %s: %w", slug, err)
		}
	}
	return nil
}

func applyStationOptions(ctx context.Context, db *sql.DB, id int64, o StationOptionsSpec, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if t := o.TrackStats; t != nil {
		ignore := append([]string{}, t.Ignore...)
		if err := saveTrackStatsOptions(ctx, tx, id, trackStatsOptions{Enabled: t.Enabled, StripQualifiers: t.StripQualifiers,
			MinSeconds: t.MinSeconds, Ignore: ignore}, now); err != nil {
			return err
		}
	}
	if t := o.Transcription; t != nil {
		n := normalizedTranscription(t)
		start, _ := parseMinute(n.WindowStart)
		end, _ := parseMinute(n.WindowEnd)
		if err := upsertAutoRule(ctx, tx, id, n.Enabled, n.Mode, n.Titles, n.Categories, start, end, n.Language, now); err != nil {
			return err
		}
	}
	if l := o.LLM; l != nil {
		n := normalizedLLM(l)
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_llm_auto(station_id,summarize_day,translate_to,summary_language,in_notes,updated_at)
			VALUES(?,?,?,?,?,?) ON CONFLICT(station_id) DO UPDATE SET summarize_day=excluded.summarize_day,translate_to=excluded.translate_to,
			summary_language=excluded.summary_language,in_notes=excluded.in_notes,updated_at=excluded.updated_at`,
			id, boolInt(n.SummarizeDay), strings.Join(n.TranslateTo, ","), n.SummaryLanguage, boolInt(n.InNotes),
			now.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if c := o.Caps; c != nil {
		if err := saveStationCaps(ctx, tx, stationCapsRequest{StationID: id, StorageCap: c.StorageCapBytes, Action: c.StorageCapAction,
			DataCapIn: c.DataCapInBytes}, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if m := o.ObservedMount; m != nil {
		if err := observer.ImportLink(ctx, tx, id, m.Server, m.Mount, m.TitleSource, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// upsertAutoRule stores a station's automatic transcription rule (window
// in UTC minutes). Turning it on starts at now: earlier recordings are not
// transcribed automatically.
func upsertAutoRule(ctx context.Context, exec sqlExecer, station int64, enabled bool, mode string, titles, categories []string,
	start, end int, language string, now time.Time) error {
	titleJSON, _ := json.Marshal(titles)
	categoryJSON, _ := json.Marshal(categories)
	_, err := exec.ExecContext(ctx, `INSERT INTO go_transcribe_auto(station_id,enabled,mode,titles,categories,window_start,
		window_end,language,planned_until,last_error,updated_at) VALUES(?,?,?,?,?,?,?,?,?,'',?)
		ON CONFLICT(station_id) DO UPDATE SET enabled=excluded.enabled,mode=excluded.mode,titles=excluded.titles,
		categories=excluded.categories,window_start=excluded.window_start,window_end=excluded.window_end,language=excluded.language,
		planned_until=CASE WHEN go_transcribe_auto.enabled=1 AND excluded.enabled=1 THEN go_transcribe_auto.planned_until
			ELSE excluded.planned_until END,
		last_error='',updated_at=excluded.updated_at`, station, boolInt(enabled), mode, string(titleJSON), string(categoryJSON),
		start, end, language, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	return err
}

// capsOrZero is a station's exported caps, or no caps.
func capsOrZero(c *StationCapsSpec) *StationCapsSpec {
	if c == nil {
		return &StationCapsSpec{}
	}
	return c
}

// importedLinks tells running status-sourced stations whose link an import
// changed to read the stream until their new mount has a title.
func (s *Server) importedLinks(ctx context.Context, diff ConfigDiff) {
	for _, change := range diff.Options {
		if !slices.Contains(change.Fields, "observed_mount") {
			continue
		}
		var id int64
		if err := s.DB.QueryRowContext(ctx, `SELECT id FROM stations WHERE slug=?`, change.Key).Scan(&id); err != nil {
			log.Printf("configuration import: station %s: %v", change.Key, err)
			continue
		}
		s.statusTitlesStopped(ctx, []observer.TitleEvent{{StationID: id, TitleSource: "status", Missing: true, At: s.clock()}})
	}
}

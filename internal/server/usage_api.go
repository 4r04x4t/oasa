package server

import (
	"context"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/transcribe"
	"onlineaudiostreamarchiver/internal/usage"
)

// usageWriter counts the bytes of every response toward the outgoing data
// cap. While the cap is reached it refuses responses larger than 1 MiB
// (usage.ExemptBytes): one with a known larger length is answered with 507
// before anything is sent; one of unknown length is cut off at 1 MiB.
type usageWriter struct {
	http.ResponseWriter
	meter    *UsageMeter
	sink     string
	written  int64
	decided  bool
	refused  bool
	limited  bool
	exempted int64
}

func (s *Server) countResponse(w http.ResponseWriter, sink string) http.ResponseWriter {
	if s.Usage == nil {
		return w
	}
	return &usageWriter{ResponseWriter: w, meter: s.Usage, sink: sink, exempted: usage.ExemptBytes}
}

func (w *usageWriter) decide(status int) {
	if w.decided {
		return
	}
	w.decided = true
	if status < 200 || status >= 300 || !w.meter.OutboundBlocked(0) {
		return
	}
	length, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
	if err == nil && length > w.exempted {
		w.refused = true
		if w.meter.OnHeld != nil {
			w.meter.OnHeld()
		}
		return
	}
	// Unknown length: send at most the exemption.
	w.limited = err != nil
}

func (w *usageWriter) WriteHeader(status int) {
	w.decide(status)
	if w.refused {
		h := w.Header()
		for _, key := range []string{"Content-Length", "Content-Range", "Content-Disposition", "Accept-Ranges", "Last-Modified", "ETag"} {
			h.Del(key)
		}
		jsonResponse(w.ResponseWriter, http.StatusInsufficientStorage, map[string]string{"detail": msgOutboundCap})
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *usageWriter) Write(p []byte) (int, error) {
	if !w.decided {
		w.WriteHeader(http.StatusOK)
	}
	if w.refused {
		return 0, errors.New(msgOutboundCap)
	}
	if w.limited && w.written+int64(len(p)) > w.exempted {
		if w.meter.OnHeld != nil {
			w.meter.OnHeld()
		}
		w.limited = false
		w.refused = true
		return 0, errors.New(msgOutboundCap)
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	w.meter.AddOut(w.sink, int64(n))
	return n, err
}

// Flush passes a flush on when the writer below supports it.
func (w *usageWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

// Unwrap lets http.ResponseController reach the original writer.
func (w *usageWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// countingReader counts what an upload body sends.
type countingReader struct {
	r     io.Reader
	count func(int64)
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.count(int64(n))
	}
	return n, err
}

// CountUpload wraps an Archive.org upload body so its bytes count toward
// the outgoing data cap; it keeps the bandwidth limit, if any.
func (m *UsageMeter) CountUpload(throttle func(context.Context, io.Reader) io.Reader) func(context.Context, io.Reader) io.Reader {
	if m == nil {
		return throttle
	}
	return func(ctx context.Context, r io.Reader) io.Reader {
		if throttle != nil {
			r = throttle(ctx, r)
		}
		return countingReader{r: r, count: func(n int64) { m.AddOut(usageOutUploads, n) }}
	}
}

// usageAmount is one counted quantity with its cap.
type usageAmount struct {
	Used    int64            `json:"used"`
	Cap     int64            `json:"cap"`
	Percent float64          `json:"percent"`
	Level   int              `json:"level"`
	Parts   map[string]int64 `json:"parts,omitempty"`
}

func amount(used, limit int64) usageAmount {
	return usageAmount{Used: used, Cap: limit, Percent: usage.Percent(used, limit), Level: usage.Level(used, limit)}
}

// usageState is GET /api/usage. Every signed-in user sees the totals;
// admins also see the stations, the destinations and the categories.
func (s *Server) usageState(ctx context.Context, admin bool) (map[string]any, error) {
	m := s.Usage
	cfg := m.Config()
	now := time.Now().UTC()
	if m != nil {
		now = m.now()
	}
	reset, month := usage.NextReset(now, cfg.ResetDay), usage.NextMonth(now)
	local := m.Local()
	total := m.Get("data", "total")
	meters := s.capMeters()
	level := 0
	visible := []capMeter{}
	for _, c := range meters {
		if !admin && c.Kind != "local" && c.Kind != "data_in" && c.Kind != "data_out" {
			continue
		}
		visible = append(visible, c)
		level = max(level, c.Level)
	}
	localAmount := amount(local.Total, cfg.StorageCap)
	in, out := amount(total.In, cfg.DataCapIn), amount(total.Out, cfg.DataCapOut)
	result := map[string]any{
		"enabled": m != nil,
		"caps": map[string]any{"storage_cap_bytes": cfg.StorageCap, "storage_action": cfg.StorageAction, "data_cap_in_bytes": cfg.DataCapIn,
			"data_cap_out_bytes": cfg.DataCapOut, "reset_day": cfg.ResetDay, "enforce": cfg.Enforce,
			"retention_delete": s.RetentionDelete, "offload_configured": s.Offload != nil && s.Offload.Err == nil && s.Offload.Store != nil},
		"period": map[string]any{"start": usage.PeriodStart(now, cfg.ResetDay).Format(time.RFC3339), "reset_at": reset.Format(time.RFC3339),
			"days_until_reset": usage.DaysUntil(now, reset), "month_reset_at": month.Format(time.RFC3339),
			"days_until_month_reset": usage.DaysUntil(now, month)},
		"local":  map[string]any{"total": localAmount, "measured_at": stampOrEmpty(local.MeasuredAt)},
		"data":   map[string]any{"in": in, "out": out},
		"meters": visible, "level": level, "header": level >= usage.LevelWarn,
	}
	if neurons, ok, err := s.NeuronMeter(ctx); err == nil && ok {
		result["neurons"] = map[string]any{"budget": neurons, "percent": usage.Percent(int64(neurons.Used), int64(neurons.Limit)),
			"minutes_left": float64(int(neurons.Left/transcribe.WorkersAINeuronsPerMinute*10)) / 10}
	}
	if !admin {
		return result, nil
	}
	localAmount.Parts = local.Categories
	result["local"] = map[string]any{"total": localAmount, "measured_at": stampOrEmpty(local.MeasuredAt), "walked_at": stampOrEmpty(local.WalkedAt)}
	in.Parts, out.Parts = map[string]int64{}, map[string]int64{}
	for _, source := range []string{usageInStreams, usageInFinder, usageInEPG, usageInObserver, usageInDestinations} {
		in.Parts[source] = m.Get("in", source).In
	}
	for _, sink := range []string{usageOutUploads, usageOutWeb, usageOutTelegram} {
		out.Parts[sink] = m.Get("out", sink).Out
	}
	result["data"] = map[string]any{"in": in, "out": out}
	stations := []map[string]any{}
	caps := map[int64]stationCaps{}
	if m != nil {
		caps = m.stationCapsOf()
	}
	ids := make([]int64, 0, len(caps))
	for id := range caps {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		c := caps[id]
		stations = append(stations, map[string]any{"station_id": id, "name": c.Name, "storage": amount(local.Stations[id], c.StorageCap),
			"storage_action": c.Action, "data_in": amount(m.Get("station", strconv.FormatInt(id, 10)).In, c.DataCapIn)})
	}
	result["stations"] = stations
	destinations := []map[string]any{}
	saved, err := storedSettings(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	env := s.Settings.env()
	get := settings.Lookup(saved, env)
	endpoint := get("OASA_S3_ENDPOINT")
	// The edit form shows the caps as they are written in the settings.
	values, locked := map[string]string{}, []string{}
	for key := range usageSettingKeys() {
		values[key] = get(key)
		if d, _ := settings.Find(key); d.Kind == settings.Bool {
			values[key] = settings.BoolText(values[key])
		}
		if settings.Locked(env, key) {
			locked = append(locked, key)
		}
	}
	sort.Strings(locked)
	result["settings"], result["locked"] = values, locked
	for _, name := range destinationNames {
		dc := cfg.Destinations[name]
		c := m.Get("destination", name)
		var stored int64
		if m != nil {
			m.mu.Lock()
			stored = m.stored[name]
			m.mu.Unlock()
		}
		item := map[string]any{"name": name, "label": destinationLabel(name), "configured": s.Destinations[name] != nil,
			"preset": dc.Preset, "stored": amount(stored, dc.MaxStoredBytes), "upload": amount(c.Out, dc.MaxUploadBytes),
			"download_bytes": c.In, "blocked": s.Destinations[name] != nil && m.DestinationBlocked(name), "reconcile": dc.Reconcile}
		if name == destination.NameS3 {
			item["class_a"], item["class_b"] = amount(c.A, dc.MaxClassA), amount(c.B, dc.MaxClassB)
			item["suggested_preset"] = usage.SuggestPreset(endpoint)
			var at string
			var listed, objects, foreign int64
			if err := s.DB.QueryRowContext(ctx, `SELECT listed_bytes,objects,foreign_bytes,at FROM go_usage_reconcile WHERE destination=?`, name).
				Scan(&listed, &objects, &foreign, &at); err == nil {
				item["reconciled"] = map[string]any{"at": at, "listed_bytes": listed, "objects": objects, "foreign_bytes": foreign}
			}
		}
		destinations = append(destinations, item)
	}
	result["destinations"] = destinations
	var blocks []string
	if m != nil {
		m.mu.Lock()
		for scope := range m.blocks {
			blocks = append(blocks, scope)
		}
		m.mu.Unlock()
	}
	sort.Strings(blocks)
	result["blocks"] = append([]string{}, blocks...)
	result["outbound_blocked"] = m.OutboundBlocked(0)
	return result, nil
}

func stampOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (s *Server) usageAPI(w http.ResponseWriter, r *http.Request, user User) {
	switch {
	case r.URL.Path == "/api/usage" && r.Method == http.MethodGet:
		state, err := s.usageState(r.Context(), user.Role == "admin")
		if err != nil {
			log.Printf("usage: %v", err)
			failure(w, http.StatusInternalServerError, "The usage cannot be read")
			return
		}
		jsonResponse(w, http.StatusOK, state)
	case r.URL.Path == "/api/usage/caps" && r.Method == http.MethodPost:
		s.saveUsageCaps(w, r, user)
	default:
		http.NotFound(w, r)
	}
}

// usageSettingKeys are the settings the usage panel may change.
func usageSettingKeys() map[string]bool {
	keys := map[string]bool{}
	for _, d := range settings.Definitions {
		if d.Group == "Data and storage caps" {
			keys[d.Key] = true
		}
	}
	return keys
}

// stationCapsRequest is one station's caps in POST /api/usage/caps.
type stationCapsRequest struct {
	StationID  int64  `json:"station_id"`
	StorageCap int64  `json:"storage_cap_bytes"`
	Action     string `json:"storage_cap_action"`
	DataCapIn  int64  `json:"data_cap_in_bytes"`
}

// saveUsageCaps is POST /api/usage/caps (admin): it saves the caps settings
// and station caps and applies them at once. Raising a cap needs no
// password; switching delete-oldest on, or lowering a storage cap whose
// action is delete-oldest, needs the current password.
func (s *Server) saveUsageCaps(w http.ResponseWriter, r *http.Request, user User) {
	var request struct {
		Settings map[string]string    `json:"settings"`
		Stations []stationCapsRequest `json:"stations"`
		Password string               `json:"password"`
	}
	if decodeJSON(w, r, &request) != nil || len(request.Settings) > 50 || len(request.Stations) > 1000 {
		failure(w, http.StatusBadRequest, "Invalid caps")
		return
	}
	env := s.Settings.env()
	allowed := usageSettingKeys()
	values := make(map[string]string, len(request.Settings))
	for key, value := range request.Settings {
		cleaned, valid := settings.Clean(value)
		if !allowed[key] || !valid || settings.Locked(env, key) {
			failure(w, http.StatusBadRequest, "Invalid caps")
			return
		}
		values[key] = cleaned
	}
	ctx := r.Context()
	// One request at a time, so that the caps saved last are also the ones
	// in effect.
	s.capsMu.Lock()
	defer s.capsMu.Unlock()
	saved, err := s.storeUsageCaps(ctx, user, values, request.Stations, false)
	if errors.Is(err, errSettingsProtected) {
		if !s.requireConfirmation(w, r, user, request.Password, "Enter your current password to let a storage cap delete recordings") {
			return
		}
		saved, err = s.storeUsageCaps(ctx, user, values, request.Stations, true)
	}
	var invalid invalidSettings
	switch {
	case errors.As(err, &invalid):
		failure(w, http.StatusBadRequest, invalid.Error())
		return
	case errors.Is(err, errSettingsUnreadable):
		failure(w, http.StatusInternalServerError, "The settings cannot be read")
		return
	case err != nil:
		failure(w, http.StatusInternalServerError, "The caps cannot be saved")
		return
	}
	// The caps apply at once; nothing waits for "Apply".
	after := settings.Lookup(saved, env)
	if cfg, err := usage.Parse(after); err == nil {
		s.Usage.SetConfig(cfg)
		applied := make(map[string]string, len(allowed))
		for key := range allowed {
			applied[key] = after(key)
		}
		s.appliedCaps.Store(&applied)
	}
	if s.Usage != nil {
		if stations, err := loadStationCaps(ctx, s.DB); err == nil {
			s.Usage.mu.Lock()
			s.Usage.stations = stations
			s.Usage.mu.Unlock()
		}
	}
	log.Printf("usage caps changed by user %d: %d settings, %d stations", user.ID, len(request.Settings), len(request.Stations))
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved"})
}

// storeUsageCaps checks and saves the caps in one transaction, like
// storeSettings, and returns all saved settings.
func (s *Server) storeUsageCaps(ctx context.Context, user User, values map[string]string, stations []stationCapsRequest,
	confirmed bool) (map[string]string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	saved, err := storedSettings(ctx, tx)
	if err != nil {
		return nil, errors.Join(errSettingsUnreadable, err)
	}
	env := s.Settings.env()
	next := maps.Clone(saved)
	maps.Copy(next, values)
	oldCfg, err := usage.Parse(settings.Lookup(saved, env))
	if err != nil {
		oldCfg = usage.Defaults()
	}
	newCfg, err := usage.Parse(settings.Lookup(next, env))
	if err != nil {
		return nil, invalidSettings{err}
	}
	if s.Settings != nil && s.Settings.Validate != nil && len(values) > 0 {
		if err := s.Settings.Validate(settings.Effective(next, env)); err != nil {
			return nil, invalidSettings{err}
		}
	}
	current, err := loadStationCaps(ctx, tx)
	if err != nil {
		return nil, errors.Join(errSettingsUnreadable, err)
	}
	lowered := func(old, next int64) bool { return next > 0 && (old == 0 || next < old) }
	protected := newCfg.StorageAction == usage.ActionDeleteOldest &&
		(oldCfg.StorageAction != usage.ActionDeleteOldest || lowered(oldCfg.StorageCap, newCfg.StorageCap))
	seen := map[int64]bool{}
	for _, st := range stations {
		old, ok := current[st.StationID]
		if !ok || seen[st.StationID] || st.StorageCap < 0 || st.DataCapIn < 0 || st.StorageCap > 1<<60 || st.DataCapIn > 1<<60 ||
			!usage.ValidAction(st.Action, true) || st.StorageCap > 0 && st.StorageCap < 1<<20 {
			return nil, invalidSettings{errors.New("Invalid caps")}
		}
		seen[st.StationID] = true
		effective, oldEffective := st.Action, old.Action
		if effective == "" {
			effective = newCfg.StorageAction
		}
		if oldEffective == "" {
			oldEffective = oldCfg.StorageAction
		}
		if effective == usage.ActionDeleteOldest && (oldEffective != usage.ActionDeleteOldest || lowered(old.StorageCap, st.StorageCap)) {
			protected = true
		}
	}
	if protected && !confirmed {
		return nil, errSettingsProtected
	}
	now := time.Now()
	if err := writeSettings(ctx, tx, values, now); err != nil {
		return nil, err
	}
	for _, st := range stations {
		if err := saveStationCaps(ctx, tx, st, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return nil, err
		}
	}
	kind, actor := actorOf(user)
	if err := writeAudit(ctx, tx, now, auditEntry{ActorKind: kind, Actor: actor, Action: "usage.caps", ObjectKind: "settings",
		ObjectID: "caps", Outcome: "completed", Details: map[string]any{"settings": configKeys(values), "stations": len(stations)}}); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// saveStationCaps stores a station's caps in go_station_options.
func saveStationCaps(ctx context.Context, exec sqlExecer, st stationCapsRequest, stamp string) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,storage_cap_bytes,storage_cap_action,data_cap_in_bytes,updated_at)
		VALUES(?,?,?,?,?) ON CONFLICT(station_id) DO UPDATE SET storage_cap_bytes=excluded.storage_cap_bytes,
		storage_cap_action=excluded.storage_cap_action,data_cap_in_bytes=excluded.data_cap_in_bytes,updated_at=excluded.updated_at`,
		st.StationID, st.StorageCap, st.Action, st.DataCapIn, stamp)
	return err
}

// usageWarnings are the meters at or above 80 % for /api/health.
func (s *Server) usageWarnings(admin bool) []capMeter {
	out := []capMeter{}
	for _, c := range s.capMeters() {
		if c.Level >= usage.LevelWarn && (admin || c.Kind == "local" || c.Kind == "data_in" || c.Kind == "data_out") {
			out = append(out, c)
		}
	}
	return out
}

// usageReport answers /usage in Telegram: the totals for everyone, the
// stations and destinations for admins. It reads through the database pool,
// so the dispatcher runs it through Prepare, outside its write transaction.
func (h *TelegramCommands) usageReport(ctx context.Context, admin bool) (string, error) {
	lang := h.Language
	s := h.App
	if s == nil || s.Usage == nil {
		return i18n.T(lang, "Usage counting is not available."), nil
	}
	cfg := s.Usage.Config()
	now := s.Usage.now()
	local := s.Usage.Local()
	total := s.Usage.Get("data", "total")
	line := func(label string, used, limit int64, ops bool) string {
		text := usage.FormatBytes(used)
		if ops {
			text = strconv.FormatInt(used, 10)
		}
		if limit > 0 {
			capText := usage.FormatBytes(limit)
			if ops {
				capText = strconv.FormatInt(limit, 10)
			}
			return i18n.Tf(lang, "%s: %s of %s (%.1f%%)", label, text, capText, usage.Percent(used, limit))
		}
		return i18n.Tf(lang, "%s: %s (no cap)", label, text)
	}
	lines := []string{
		line(i18n.T(lang, "Local storage"), local.Total, cfg.StorageCap, false),
		line(i18n.T(lang, "Incoming data this month"), total.In, cfg.DataCapIn, false),
		line(i18n.T(lang, "Outgoing data this month"), total.Out, cfg.DataCapOut, false),
		i18n.Tf(lang, "The data caps reset in %d days (day %d of the month, UTC).", usage.DaysUntil(now, usage.NextReset(now, cfg.ResetDay)), cfg.ResetDay),
	}
	if cfg.StorageCap > 0 {
		lines = append(lines, i18n.Tf(lang, "At the storage cap: %s.", cfg.StorageAction))
	}
	if neurons, ok, err := s.NeuronMeter(ctx); err == nil && ok {
		lines = append(lines, i18n.Tf(lang, "Workers AI Neurons today: %.0f of %.0f.", neurons.Used, neurons.Limit))
	}
	if admin {
		for _, name := range destinationNames {
			if s.Destinations[name] == nil {
				continue
			}
			dc := cfg.Destinations[name]
			c := s.Usage.Get("destination", name)
			s.Usage.mu.Lock()
			stored := s.Usage.stored[name]
			s.Usage.mu.Unlock()
			lines = append(lines, "", destinationLabel(name)+":",
				line(i18n.T(lang, "Stored"), stored, dc.MaxStoredBytes, false),
				line(i18n.T(lang, "Uploaded this month"), c.Out, dc.MaxUploadBytes, false))
			if name == destination.NameS3 {
				lines = append(lines, line(i18n.T(lang, "Class A operations this month"), c.A, dc.MaxClassA, true),
					line(i18n.T(lang, "Class B operations this month"), c.B, dc.MaxClassB, true))
			}
			if s.Usage.DestinationBlocked(name) {
				lines = append(lines, i18n.T(lang, "Uploads are held: a cap is reached."))
			}
		}
		for _, c := range s.usageWarnings(true) {
			if c.Kind == "station_storage" || c.Kind == "station_in" {
				lines = append(lines, capAlertText(lang, c))
			}
		}
	}
	return strings.Join(append([]string{i18n.T(lang, "Data and storage")}, lines...), "\n"), nil
}

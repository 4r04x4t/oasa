package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/usage"
)

// Local storage categories, measured by walking the data directory.
var usageCategories = []string{"recordings", "metadata", "exports", "day_files", "backups", "epg", "database", "other"}

// usageWalkInterval is how often the data directory is walked; between
// walks the sizes of newly indexed segments are added from the database.
// Near a storage cap the walk runs at every check.
const usageWalkInterval = 10 * time.Minute

// localUsage is the measured local storage.
type localUsage struct {
	MeasuredAt time.Time        `json:"measured_at"`
	WalkedAt   time.Time        `json:"walked_at"`
	Total      int64            `json:"total"`
	Categories map[string]int64 `json:"categories"`
	// Stations are each station's recordings, title logs and day files.
	Stations map[int64]int64 `json:"-"`

	walk         map[string]int64
	walkStations map[int64]int64
	walkSegment  int64
}

func (l localUsage) clone() localUsage {
	out := l
	out.Categories = make(map[string]int64, len(l.Categories))
	for k, v := range l.Categories {
		out.Categories[k] = v
	}
	out.Stations = make(map[int64]int64, len(l.Stations))
	for k, v := range l.Stations {
		out.Stations[k] = v
	}
	return out
}

// Local returns the last local storage measurement.
func (m *UsageMeter) Local() localUsage {
	if m == nil {
		return localUsage{Categories: map[string]int64{}, Stations: map[int64]int64{}}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.local.clone()
}

// freed lowers the measured storage after OASA removed n bytes of station,
// so the next check does not free the same space twice.
func (m *UsageMeter) freed(station, n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.local.Categories == nil || m.local.Stations == nil {
		return
	}
	m.local.Total -= n
	m.local.Categories["recordings"] -= n
	m.local.Stations[station] -= n
	if m.local.walk != nil {
		m.local.walk["recordings"] -= n
		m.local.walkStations[station] -= n
	}
}

// stationCapsOf returns the station caps and names.
func (m *UsageMeter) stationCapsOf() map[int64]stationCaps {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int64]stationCaps, len(m.stations))
	for k, v := range m.stations {
		out[k] = v
	}
	return out
}

// loadStationCaps reads every station's name, slug and caps.
func loadStationCaps(ctx context.Context, q rowQuerier) (map[int64]stationCaps, error) {
	rows, err := q.QueryContext(ctx, `SELECT s.id,COALESCE(s.name,''),s.slug,COALESCE(o.storage_cap_bytes,0),
		COALESCE(o.storage_cap_action,''),COALESCE(o.data_cap_in_bytes,0)
		FROM stations s LEFT JOIN go_station_options o ON o.station_id=s.id ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]stationCaps{}
	for rows.Next() {
		var id int64
		var c stationCaps
		if err := rows.Scan(&id, &c.Name, &c.Slug, &c.StorageCap, &c.Action, &c.DataCapIn); err != nil {
			return nil, err
		}
		out[id] = c
	}
	return out, rows.Err()
}

// walkStorage measures the data directory by category and by station slug.
func (s *Server) walkStorage(ctx context.Context) (map[string]int64, map[string]int64, error) {
	categories := map[string]int64{}
	slugs := map[string]int64{}
	walk := func(root string, classify func(parts []string) (string, string)) error {
		if root == "" {
			return nil
		}
		return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
					return nil
				}
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return nil
			}
			category, slug := classify(strings.Split(filepath.ToSlash(rel), "/"))
			categories[category] += info.Size()
			if slug != "" {
				slugs[slug] += info.Size()
			}
			return nil
		})
	}
	if err := walk(s.Recordings, func(parts []string) (string, string) {
		if len(parts) == 1 {
			return "recordings", ""
		}
		if len(parts) > 2 && parts[1] == "metadata" {
			return "metadata", parts[0]
		}
		return "recordings", parts[0]
	}); err != nil {
		return nil, nil, err
	}
	if err := walk(s.Exports, func(parts []string) (string, string) {
		if len(parts) > 2 && parts[0] == "daily" {
			return "day_files", parts[1]
		}
		if len(parts) > 1 && (parts[0] == "daily" || parts[0] == "index") {
			return "day_files", ""
		}
		return "exports", ""
	}); err != nil {
		return nil, nil, err
	}
	if s.Storage != "" {
		entries, err := os.ReadDir(s.Storage)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
		skip := map[string]bool{}
		for _, dir := range []string{s.Recordings, s.Exports} {
			if abs, err := filepath.Abs(dir); err == nil && dir != "" {
				skip[abs] = true
			}
		}
		for _, entry := range entries {
			path := filepath.Join(s.Storage, entry.Name())
			if abs, err := filepath.Abs(path); err == nil && skip[abs] {
				continue
			}
			category := "other"
			switch {
			case entry.Name() == "epg":
				category = "epg"
			case entry.Name() == ".backup":
				category = "backups"
			case strings.HasPrefix(entry.Name(), "data.db"):
				category = "database"
			}
			if err := walk(path, func([]string) (string, string) { return category, "" }); err != nil {
				return nil, nil, err
			}
		}
	}
	return categories, slugs, nil
}

// measureLocal updates the local storage measurement: a walk when one is
// due (or force), plus the segments indexed since that walk.
func (s *Server) measureLocal(ctx context.Context, force bool) error {
	m := s.Usage
	now := m.now()
	m.mu.Lock()
	due := force || m.local.walk == nil || now.Sub(m.local.WalkedAt) >= usageWalkInterval
	m.mu.Unlock()
	stations := m.stationCapsOf()
	if due {
		var top int64
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(max(id),0) FROM segments`).Scan(&top); err != nil {
			return err
		}
		categories, slugs, err := s.walkStorage(ctx)
		if err != nil {
			return err
		}
		bySlug := map[string]int64{}
		for id, c := range stations {
			bySlug[c.Slug] = id
		}
		perStation := map[int64]int64{}
		for slug, n := range slugs {
			if id, ok := bySlug[slug]; ok {
				perStation[id] += n
			}
		}
		m.mu.Lock()
		m.local.walk, m.local.walkStations, m.local.walkSegment, m.local.WalkedAt = categories, perStation, top, now
		m.mu.Unlock()
	}
	m.mu.Lock()
	since := m.local.walkSegment
	m.mu.Unlock()
	// Segments without a local file, such as those a re-index added, take no
	// space here.
	rows, err := s.DB.QueryContext(ctx, `SELECT station_id,COALESCE(sum(size_bytes),0) FROM segments WHERE id>?
		AND NOT EXISTS (SELECT 1 FROM go_segment_offloads o WHERE o.segment_id=segments.id AND o.local_state='removed') GROUP BY station_id`, since)
	if err != nil {
		return err
	}
	growth := map[int64]int64{}
	for rows.Next() {
		var id, n int64
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return err
		}
		growth[id] = n
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	local := localUsage{MeasuredAt: now, WalkedAt: m.local.WalkedAt, Categories: map[string]int64{}, Stations: map[int64]int64{},
		walk: m.local.walk, walkStations: m.local.walkStations, walkSegment: m.local.walkSegment}
	for _, c := range usageCategories {
		local.Categories[c] = local.walk[c]
	}
	for id, n := range local.walkStations {
		local.Stations[id] = n
	}
	for id, n := range growth {
		local.Categories["recordings"] += n
		local.Stations[id] += n
	}
	for _, n := range local.Categories {
		local.Total += n
	}
	m.local = local
	return nil
}

// manifestStored is what OASA has stored at each destination by its own
// records: private copies, offloaded segments and their kept tombstones,
// and backups. running includes copies that are being uploaded now.
func manifestStored(ctx context.Context, q rowQuerier, running bool) (map[string]int64, error) {
	copies := `'uncertain','verified','deleting'`
	if running {
		copies += `,'uploading'`
	}
	out := map[string]int64{}
	for _, query := range []struct{ table, sql string }{
		{"go_destination_uploads", `SELECT destination,COALESCE(sum(size_bytes),0) FROM go_destination_uploads
			WHERE status IN (` + copies + `) GROUP BY destination`},
		{"go_segment_offloads", `SELECT destination,COALESCE(sum(size_bytes),0) FROM go_segment_offloads WHERE status='verified' GROUP BY destination`},
		{"go_offload_remote_deletions", `SELECT destination,COALESCE(sum(size_bytes),0) FROM go_offload_remote_deletions
			WHERE state IN ('pending','kept','failed') GROUP BY destination`},
		{"go_backups", `SELECT destination,COALESCE(sum(size_bytes),0) FROM go_backups WHERE status IN ('verified','restored') GROUP BY destination`},
	} {
		if exists, err := tableExists(ctx, q, query.table); err != nil {
			return nil, err
		} else if !exists {
			continue
		}
		rows, err := q.QueryContext(ctx, query.sql)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var dest string
			var n int64
			if err := rows.Scan(&dest, &n); err != nil {
				rows.Close()
				return nil, err
			}
			out[dest] += n
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// refreshStored sets each destination's stored bytes: the manifest plus
// the other objects the last reconciliation found. Uploads that run now are
// left out: PlanUpload has reserved their bytes.
func (s *Server) refreshStored(ctx context.Context) error {
	stored, err := manifestStored(ctx, s.DB, false)
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT destination,foreign_bytes FROM go_usage_reconcile`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var dest string
		var n int64
		if err := rows.Scan(&dest, &n); err != nil {
			rows.Close()
			return err
		}
		stored[dest] += n
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	s.Usage.setStored(stored)
	return nil
}

// reconcileStored lists the S3 bucket under OASA's prefix at most once a
// day, when OASA_S3_RECONCILE is on, and remembers the bytes of objects that
// are not in OASA's manifest. The listing counts as class A operations and
// stops when the cap refuses it.
func (s *Server) reconcileStored(ctx context.Context) error {
	caps := s.Usage.Config().Destinations[destination.NameS3]
	store := s.Destinations[destination.NameS3]
	if !caps.Reconcile || store == nil {
		return nil
	}
	now := s.Usage.now()
	var at string
	err := s.DB.QueryRowContext(ctx, `SELECT at FROM go_usage_reconcile WHERE destination=?`, destination.NameS3).Scan(&at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if last, perr := time.Parse(time.RFC3339Nano, at); perr == nil && now.Sub(last) < 24*time.Hour {
		return nil
	}
	var listed, objects int64
	after := ""
	for page := 0; page < 10000; page++ {
		list, next, err := store.List(ctx, "", after, 1000)
		if err != nil {
			return fmt.Errorf("reconcile stored bytes: %w", err)
		}
		for _, o := range list {
			listed += o.Size
			objects++
		}
		if next == "" {
			break
		}
		after = next
	}
	manifest, err := manifestStored(ctx, s.DB, true)
	if err != nil {
		return err
	}
	foreign := max(listed-manifest[destination.NameS3], 0)
	_, err = s.DB.ExecContext(ctx, `INSERT INTO go_usage_reconcile(destination,listed_bytes,objects,foreign_bytes,at) VALUES(?,?,?,?,?)
		ON CONFLICT(destination) DO UPDATE SET listed_bytes=excluded.listed_bytes,objects=excluded.objects,
		foreign_bytes=excluded.foreign_bytes,at=excluded.at`, destination.NameS3, listed, objects, foreign, now.Format(time.RFC3339Nano))
	return err
}

// capMeter is one capped quantity: its use, cap and warning level.
type capMeter struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	StationID   int64   `json:"station_id,omitempty"`
	Name        string  `json:"name,omitempty"`
	Destination string  `json:"destination,omitempty"`
	Used        int64   `json:"used"`
	Cap         int64   `json:"cap"`
	Percent     float64 `json:"percent"`
	Level       int     `json:"level"`
	Unit        string  `json:"unit"`
	// Action is what happens at 100 % of a storage cap.
	Action string `json:"action,omitempty"`
	period string
}

func newCapMeter(id, kind string, used, limit int64, unit, period string) capMeter {
	return capMeter{ID: id, Kind: kind, Used: used, Cap: limit, Percent: usage.Percent(used, limit), Level: usage.Level(used, limit),
		Unit: unit, period: period}
}

// capMeters lists every quantity that has a cap, with its current use.
func (s *Server) capMeters() []capMeter {
	m := s.Usage
	if m == nil {
		return []capMeter{}
	}
	cfg := m.Config()
	local := m.Local()
	now := m.now()
	period := usage.PeriodKey(now, cfg.ResetDay)
	month := usage.MonthKey(now)
	var meters []capMeter
	if cfg.StorageCap > 0 {
		c := newCapMeter("local", "local", local.Total, cfg.StorageCap, "bytes", "")
		c.Action = cfg.StorageAction
		meters = append(meters, c)
	}
	stations := m.stationCapsOf()
	ids := make([]int64, 0, len(stations))
	for id := range stations {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		st := stations[id]
		if st.StorageCap > 0 {
			c := newCapMeter("station:"+strconv.FormatInt(id, 10), "station_storage", local.Stations[id], st.StorageCap, "bytes", "")
			c.StationID, c.Name, c.Action = id, st.Name, st.Action
			if c.Action == "" {
				c.Action = cfg.StorageAction
			}
			meters = append(meters, c)
		}
		if st.DataCapIn > 0 {
			c := newCapMeter("station_in:"+strconv.FormatInt(id, 10), "station_in", m.Get("station", strconv.FormatInt(id, 10)).In,
				st.DataCapIn, "bytes", period)
			c.StationID, c.Name = id, st.Name
			meters = append(meters, c)
		}
	}
	total := m.Get("data", "total")
	if cfg.DataCapIn > 0 {
		meters = append(meters, newCapMeter("data_in", "data_in", total.In, cfg.DataCapIn, "bytes", period))
	}
	if cfg.DataCapOut > 0 {
		meters = append(meters, newCapMeter("data_out", "data_out", total.Out, cfg.DataCapOut, "bytes", period))
	}
	m.mu.Lock()
	stored := make(map[string]int64, len(m.stored))
	for k, v := range m.stored {
		stored[k] = v
	}
	m.mu.Unlock()
	for _, dest := range destinationNames {
		caps := cfg.Destinations[dest]
		if s.Destinations[dest] == nil || !caps.Any() {
			continue
		}
		c := m.Get("destination", dest)
		for _, q := range []struct {
			kind        string
			used, limit int64
			unit        string
			period      string
		}{{"dest_stored", stored[dest], caps.MaxStoredBytes, "bytes", ""}, {"dest_class_a", c.A, caps.MaxClassA, "operations", month},
			{"dest_class_b", c.B, caps.MaxClassB, "operations", month}, {"dest_upload", c.Out, caps.MaxUploadBytes, "bytes", month}} {
			if q.limit > 0 {
				meter := newCapMeter(dest+":"+q.kind, q.kind, q.used, q.limit, q.unit, q.period)
				meter.Destination = dest
				meters = append(meters, meter)
			}
		}
	}
	return meters
}

// meterLabel names a meter in alerts and Telegram.
func meterLabel(lang string, c capMeter) string {
	switch c.Kind {
	case "local":
		return i18n.T(lang, "local storage")
	case "station_storage":
		return i18n.Tf(lang, "local storage of %s", c.Name)
	case "station_in":
		return i18n.Tf(lang, "incoming data of %s this month", c.Name)
	case "data_in":
		return i18n.T(lang, "incoming data this month")
	case "data_out":
		return i18n.T(lang, "outgoing data this month")
	case "dest_stored":
		return i18n.Tf(lang, "bytes stored at %s", destinationLabel(c.Destination))
	case "dest_class_a":
		return i18n.Tf(lang, "class A operations at %s this month", destinationLabel(c.Destination))
	case "dest_class_b":
		return i18n.Tf(lang, "class B operations at %s this month", destinationLabel(c.Destination))
	case "dest_upload":
		return i18n.Tf(lang, "bytes uploaded to %s this month", destinationLabel(c.Destination))
	}
	return c.ID
}

func meterAmount(c capMeter, n int64) string {
	if c.Unit == "operations" {
		return strconv.FormatInt(n, 10)
	}
	return usage.FormatBytes(n)
}

// capAlertText is the alert of a meter that reached level.
func capAlertText(lang string, c capMeter) string {
	if c.Level >= usage.LevelFull {
		return i18n.Tf(lang, "Data and storage: %s reached its cap (%s of %s).", meterLabel(lang, c), meterAmount(c, c.Used), meterAmount(c, c.Cap))
	}
	return i18n.Tf(lang, "Data and storage: %s is at %d%% of its cap (%s of %s).", meterLabel(lang, c), c.Level,
		meterAmount(c, c.Used), meterAmount(c, c.Cap))
}

// checkCapAlerts warns once per meter, threshold and period: at 80 %, 95 %
// and 100 %, in the log and the Telegram alert chats. A storage meter warns
// again after it dropped below 80 %.
func (s *Server) checkCapAlerts(ctx context.Context, meters []capMeter, notifier LivenessNotifier) error {
	notifier = s.alerts(alertCaps, notifier)
	seen := map[string]bool{}
	for _, c := range meters {
		seen[c.ID] = true
		var period string
		var level int
		err := s.DB.QueryRowContext(ctx, `SELECT period,level FROM go_usage_alerts WHERE meter=?`, c.ID).Scan(&period, &level)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && period != c.period {
			level = 0
		}
		if c.Level < usage.LevelWarn {
			if err == nil {
				if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_usage_alerts WHERE meter=?`, c.ID); err != nil {
					return err
				}
			}
			continue
		}
		if c.Level <= level {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_usage_alerts(meter,period,level,at) VALUES(?,?,?,?)
			ON CONFLICT(meter) DO UPDATE SET period=excluded.period,level=excluded.level,at=excluded.at`,
			c.ID, c.period, c.Level, s.Usage.now().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		log.Print(capAlertText(i18n.English, c))
		if notifier != nil {
			if err := notifier.Notify(ctx, capAlertText(s.Language, c)); err != nil && ctx.Err() == nil {
				log.Printf("usage alert not delivered: %v", err)
			}
		}
	}
	// A meter whose cap was removed is forgotten.
	rows, err := s.DB.QueryContext(ctx, `SELECT meter FROM go_usage_alerts`)
	if err != nil {
		return err
	}
	var stale []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && !seen[id] {
			stale = append(stale, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range stale {
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_usage_alerts WHERE meter=?`, id); err != nil {
			return err
		}
	}
	return nil
}

// activeRecorders are the stations whose recorder runs now, of ids (nil:
// every station).
func (s *Server) activeRecorders(ids []int64) []int64 {
	if s.Recorders == nil {
		return nil
	}
	if ids == nil {
		for id := range s.Usage.stationCapsOf() {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	var active []int64
	for _, id := range ids {
		state, _, _ := s.Recorders.Snapshot(id)
		if state != "stopped" && state != "failed" && state != "unavailable" && state != "" {
			active = append(active, id)
		}
	}
	return active
}

// stopForCap stops running recorders cleanly. Their recording intent stays
// (an autostarted station gets one), so they start again once the cap
// allows it.
func (s *Server) stopForCap(ctx context.Context, ids []int64, why string) {
	for _, id := range s.activeRecorders(ids) {
		if err := KeepRecordingIntent(ctx, s.DB, id); err != nil {
			log.Printf("usage caps: the start request of station %d could not be saved: %v", id, err)
		}
		stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err := s.Recorders.Stop(stopCtx, id)
		cancel()
		if err != nil {
			log.Printf("usage caps: station %d could not be stopped: %v", id, err)
			continue
		}
		log.Printf("usage caps: station %d stopped (%s)", id, why)
		s.systemAudit(ctx, "usage.stop", "station", strconv.FormatInt(id, 10), map[string]any{"reason": why})
	}
}

// applyCapActions runs the action of every storage cap at 100 %, refuses
// new recordings at a full inbound cap, and stores the storage blocks that
// clips check. At startup it frees nothing, because reading copies back can
// take long: the first regular check does that.
func (s *Server) applyCapActions(ctx context.Context, meters []capMeter, startup bool) error {
	cfg := s.Usage.Config()
	blocks := map[string]bool{}
	var failures []error
	for _, c := range meters {
		if c.Level < usage.LevelFull {
			continue
		}
		switch c.Kind {
		case "local", "station_storage":
			scope := "storage:" + strconv.FormatInt(c.StationID, 10)
			need := c.Used - c.Cap*99/100
			var freed int64
			var pending bool
			var err error
			switch c.Action {
			case usage.ActionDeleteOldest:
				if !s.RetentionDelete {
					log.Printf("usage caps: %s is full; delete-oldest needs OASA_RETENTION_DELETE=true, so new recordings are refused instead", c.ID)
					break
				}
				if startup {
					pending = true
					break
				}
				freed, err = s.capDeleteOldest(ctx, c.StationID, need)
			case usage.ActionOffload:
				if s.Offload == nil || s.Offload.Err != nil || s.Offload.Store == nil {
					log.Printf("usage caps: %s is full; offload is not configured, so new recordings are refused instead", c.ID)
					break
				}
				if startup {
					pending = true
					break
				}
				// Uploads that already run may take the use up to 105 % of
				// the cap.
				freed, pending, err = s.capOffloadOldest(ctx, c.StationID, need, c.Used <= c.Cap*105/100)
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", c.ID, err))
			}
			if freed >= need || pending {
				continue
			}
			// stop, or nothing could be freed: refuse new recordings and
			// clips, and stop the recorders over the cap.
			blocks[scope] = true
			s.Usage.block(scope)
			var ids []int64
			if c.StationID > 0 {
				ids = []int64{c.StationID}
			}
			s.stopForCap(ctx, ids, "storage cap")
		case "data_in", "station_in":
			scope := "in:" + strconv.FormatInt(c.StationID, 10)
			blocks[scope] = true
			s.Usage.block(scope)
			if cfg.Enforce == usage.EnforceStop {
				var ids []int64
				if c.StationID > 0 {
					ids = []int64{c.StationID}
				}
				s.stopForCap(ctx, ids, "incoming data cap")
			}
		}
	}
	s.Usage.setBlocks(blocks)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_usage_blocks`); err != nil {
		return errors.Join(append(failures, err)...)
	}
	stamp := s.Usage.now().Format(time.RFC3339Nano)
	for scope := range blocks {
		if !strings.HasPrefix(scope, "storage:") {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_usage_blocks(scope,since) VALUES(?,?)`, scope, stamp); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	return errors.Join(append(failures, tx.Commit())...)
}

// verifiedDays returns days marked verified or updating for a station with an
// enabled daily archive rule; ok is false when it has no such rule. The day
// status alone does not establish coverage of every segment.
func verifiedDays(ctx context.Context, q rowQuerier, station int64) (map[string]bool, bool, error) {
	var enabled int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_rules WHERE station_id=? AND enabled=1`, station).Scan(&enabled)
	if err != nil || enabled == 0 {
		return nil, false, err
	}
	rows, err := q.QueryContext(ctx, `SELECT day FROM go_daily_archive_days WHERE station_id=? AND status IN ('verified','updating')`, station)
	if err != nil {
		return nil, true, err
	}
	days := map[string]bool{}
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			return nil, true, errors.Join(err, rows.Close())
		}
		days[day] = true
	}
	return days, true, errors.Join(rows.Err(), rows.Close())
}

// daysVerified reports whether every UTC day [start, end) touches is in
// days.
func daysVerified(days map[string]bool, start, end time.Time) bool {
	day := time.Date(start.UTC().Year(), start.UTC().Month(), start.UTC().Day(), 0, 0, 0, 0, time.UTC)
	for ; day.Before(end); day = day.AddDate(0, 0, 1) {
		if !days[day.Format(dayLayout)] {
			return false
		}
	}
	return true
}

// capCandidate is a segment a storage cap may free, with its station.
type capCandidate struct {
	station int64
	cand    retentionCandidate
}

// capCandidates lists the oldest local segments of station (0: every
// station) that nothing protects, oldest first. With a daily archive rule
// only segments of days verified at their destinations are listed.
func (s *Server) capCandidates(ctx context.Context, station int64, verified bool) ([]capCandidate, error) {
	ids := []int64{station}
	if station == 0 {
		ids = nil
		for id := range s.Usage.stationCapsOf() {
			ids = append(ids, id)
		}
	}
	now := s.clock()
	var out []capCandidate
	for _, id := range ids {
		protections, err := loadProtections(ctx, s.DB, id, now)
		if err != nil {
			return nil, err
		}
		if !verified {
			protections.offload = nil
		}
		days, rule, err := verifiedDays(ctx, s.DB, id)
		if err != nil {
			return nil, err
		}
		var plan rangePlan
		if err := s.scanCandidates(ctx, s.DB, id, func(retentionCandidate) string { return "in" }, protections, &plan); err != nil {
			return nil, err
		}
		for _, c := range plan.Candidates {
			if verified && rule && !daysVerified(days, c.start, c.end) {
				continue
			}
			info, err := os.Stat(c.path)
			if err != nil || !info.Mode().IsRegular() || !withinRoot(s.Recordings, c.path) {
				// Remote-only (offloaded) segments free nothing here.
				continue
			}
			c.size = info.Size()
			out = append(out, capCandidate{station: id, cand: c})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].cand.start.Before(out[j].cand.start) })
	return out, nil
}

// capDeleteOldest removes local copies of the oldest eligible offloaded
// recordings until need bytes are freed. Their remote index remains intact.
func (s *Server) capDeleteOldest(ctx context.Context, station, need int64) (int64, error) {
	s.retentionMu.Lock()
	defer s.retentionMu.Unlock()
	candidates, err := s.capCandidates(ctx, station, true)
	if err != nil {
		return 0, err
	}
	byStation := make(map[int64]map[int64]int64)
	daily := make(map[int64]*dailyCoverageChecker)
	var eligible []capCandidate
	var freeable int64
	for _, c := range candidates {
		copies, ok := byStation[c.station]
		if !ok {
			copies, err = s.eligibleOffloads(ctx, c.station)
			if err != nil {
				return 0, err
			}
			byStation[c.station] = copies
		}
		if size, ok := copies[c.cand.id]; !ok || size != c.cand.size {
			continue
		}
		checker := daily[c.station]
		if checker == nil {
			checker, err = newDailyCoverageChecker(ctx, s.DB, c.station)
			if err != nil {
				return 0, err
			}
			daily[c.station] = checker
		}
		covered, err := checker.covers(ctx, c.cand)
		if err != nil {
			return 0, err
		}
		if !covered {
			continue
		}
		eligible = append(eligible, c)
		freeable += c.cand.size
	}
	if freeable < need {
		// The space is used by files this action cannot free (exports,
		// day files, the database, protected or unverified recordings):
		// deleting recordings would not bring the usage under the cap, so
		// nothing is deleted and new recordings are refused instead.
		log.Printf("usage caps: deleting every deletable recording would free %d of the %d bytes needed; nothing is deleted, new recordings are refused", freeable, need)
		return 0, nil
	}
	var freed int64
	var failures []error
	for i, c := range eligible {
		if freed >= need || i >= retentionBatch {
			break
		}
		removed, err := s.startLocalRemoval(ctx, c.cand.id, &automaticRemoval{station: c.station, candidate: c.cand, reason: "cap", capScope: station})
		if err != nil {
			failures = append(failures, fmt.Errorf("station %d: %w", c.station, err))
			continue
		}
		if removed {
			freed += c.cand.size
			s.Usage.freed(c.station, c.cand.size)
			s.systemAudit(ctx, "usage.delete_oldest", "station", strconv.FormatInt(c.station, 10),
				map[string]any{"deleted": 1, "freed_bytes": c.cand.size, "local_only": true})
		}
	}
	if freed > 0 {
		log.Printf("usage caps: removed local copies of the oldest offloaded segments, %d bytes", freed)
	}
	return freed, errors.Join(failures...)
}

// capOffloadOldest frees space by moving the oldest segments to the offload
// destination: segments already verified there lose their local copy; the
// others are queued for upload first, at most 50 per check. pending is true
// when copies were queued, or, with mayWait, when the copies that are
// queued already will free enough: space is freed once they are verified,
// and meanwhile recording continues. Copies that are held or keep failing do
// not count.
func (s *Server) capOffloadOldest(ctx context.Context, station, need int64, mayWait bool) (int64, bool, error) {
	candidates, err := s.capCandidates(ctx, station, false)
	if err != nil {
		return 0, false, err
	}
	var freed, waiting int64
	queued := 0
	var failures []error
	for _, c := range candidates {
		if freed >= need || queued >= 50 || ctx.Err() != nil {
			break
		}
		var status, grade, local, dest, message string
		var attempts int
		err := s.DB.QueryRowContext(ctx, `SELECT status,verify_grade,local_state,destination,error,attempts FROM go_segment_offloads
			WHERE segment_id=?`, c.cand.id).Scan(&status, &grade, &local, &dest, &message, &attempts)
		if errors.Is(err, sql.ErrNoRows) && mayWait && freed+waiting >= need {
			// Enough is on its way already.
			break
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			ok, err := s.queueSegmentOffload(ctx, c.station, c.cand)
			if err != nil {
				failures = append(failures, err)
			} else if ok {
				queued++
			}
			continue
		case err != nil:
			return freed, queued > 0, err
		}
		if status == "pending" && attempts < 3 && message != msgCapHeld && s.offloadStore(dest) != nil {
			waiting += c.cand.size
			continue
		}
		if status != "verified" || local != "present" || grade != destination.GradeChecksum && grade != destination.GradeDownload {
			continue
		}
		if err := s.removeLocal(ctx, c.cand.id); err != nil {
			failures = append(failures, fmt.Errorf("segment %d: %w", c.cand.id, err))
			continue
		}
		var state string
		if s.DB.QueryRowContext(ctx, `SELECT local_state FROM go_segment_offloads WHERE segment_id=?`, c.cand.id).Scan(&state) == nil && state == "removed" {
			freed += c.cand.size
			s.Usage.freed(c.station, c.cand.size)
		}
	}
	if queued > 0 {
		s.WakeOffload()
		log.Printf("usage caps: %d of the oldest segments queued for offload", queued)
	}
	if freed > 0 {
		log.Printf("usage caps: the local copies of offloaded segments were removed, %d bytes", freed)
	}
	return freed, queued > 0 || mayWait && freed+waiting >= need, errors.Join(failures...)
}

// UsagePass measures, counts, warns and enforces once.
func (s *Server) UsagePass(ctx context.Context, notifier LivenessNotifier) error {
	m := s.Usage
	if m == nil {
		return nil
	}
	var failures []error
	if counter, ok := s.Recorders.(interface{ InboundBytes() map[int64]int64 }); ok {
		m.SampleInbound(counter.InboundBytes())
	}
	if stations, err := loadStationCaps(ctx, s.DB); err != nil {
		failures = append(failures, err)
	} else {
		m.mu.Lock()
		m.stations = stations
		m.mu.Unlock()
	}
	near := func() bool {
		for _, c := range s.capMeters() {
			if (c.Kind == "local" || c.Kind == "station_storage") && c.Level >= usage.LevelHigh {
				return true
			}
		}
		return false
	}
	force := near()
	if err := s.measureLocal(ctx, force); err != nil {
		failures = append(failures, fmt.Errorf("measure storage: %w", err))
	} else if local := m.Local(); !force && near() && local.WalkedAt.Before(local.MeasuredAt) {
		// The sizes added since the last walk brought the use near a cap.
		// They can be too high (the walk also counted the part of a segment
		// that was being written), so no cap acts on them without a new
		// walk.
		if err := s.measureLocal(ctx, true); err != nil {
			failures = append(failures, fmt.Errorf("measure storage: %w", err))
		}
	}
	if err := s.reconcileStored(ctx); err != nil {
		failures = append(failures, err)
	}
	if err := s.refreshStored(ctx); err != nil {
		failures = append(failures, err)
	}
	meters := s.capMeters()
	if err := s.checkCapAlerts(ctx, meters, notifier); err != nil {
		failures = append(failures, err)
	}
	if err := s.applyCapActions(ctx, meters, false); err != nil {
		failures = append(failures, err)
	}
	if err := m.Flush(ctx); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// FlushUsage counts the recorders' last incoming bytes and saves the
// counters. run() calls it once HTTP responses are drained and the
// recorders are stopped, so their final bytes are not lost.
func (s *Server) FlushUsage(ctx context.Context) error {
	if s.Usage == nil {
		return nil
	}
	if counter, ok := s.Recorders.(interface{ InboundBytes() map[int64]int64 }); ok {
		s.Usage.SampleInbound(counter.InboundBytes())
	}
	return s.Usage.Flush(ctx)
}

// RunUsage checks the caps every minute until ctx ends, then saves the
// counters.
func (s *Server) RunUsage(ctx context.Context, notifier LivenessNotifier) error {
	if s.Usage == nil {
		return nil
	}
	interval := s.usagePoll
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.UsagePass(ctx, notifier); err != nil && ctx.Err() == nil {
			log.Printf("usage caps: %v", err)
		}
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.Usage.Flush(flushCtx)
			cancel()
			if err != nil {
				log.Printf("usage caps: %v", err)
			}
			return nil
		case <-ticker.C:
		}
	}
}

// PrepareUsage measures once and sets the blocks before the recorders
// start, so a station over its cap is not started only to be stopped a
// moment later. Alerts, and freeing space, are left to the first regular
// check.
func (s *Server) PrepareUsage(ctx context.Context) error {
	if s.Usage == nil {
		return nil
	}
	stations, err := loadStationCaps(ctx, s.DB)
	if err != nil {
		return err
	}
	s.Usage.mu.Lock()
	s.Usage.stations = stations
	s.Usage.mu.Unlock()
	if err := s.measureLocal(ctx, true); err != nil {
		return err
	}
	if err := s.refreshStored(ctx); err != nil {
		return err
	}
	return s.applyCapActions(ctx, s.capMeters(), true)
}

package limits

import (
	"strings"
	"sync"
)

// Pool names. Upload pools are named "upload:" plus the destination.
const (
	PoolExports    = "exports"
	PoolRenders    = "renders"
	PoolIndex      = "index"
	PoolFinder     = "finder"
	PoolEPG        = "epg"
	PoolObserver   = "observer"
	PoolTranscribe = "transcribe"
	// PoolLLM runs language model jobs; it has no setting and runs one job
	// at a time, so a local model server or the shared Workers AI budget
	// is never asked for two answers at once.
	PoolLLM     = "llm"
	PoolUploads = "upload"
)

// Limiter names.
const (
	LimitLogin        = "login"
	LimitAPI          = "api"
	LimitDownload     = "download"
	LimitDownloadPar  = "download_parallel"
	LimitShare        = "share"
	LimitTelegram     = "telegram_commands"
	LimitScrape       = "scrape"
	LimitTelegramSend = "telegram_send"
	LimitUploadKbps   = "upload_bandwidth"
	LimitDownloadKbps = "download_bandwidth"
	// LimitUsageCaps counts the operations and downloads the data and
	// storage caps (usage-caps) held or refused.
	LimitUsageCaps = "usage_caps"
)

// ArchiveOrg is the destination name of Archive.org uploads. Its upload
// pool is always 1 per account, whatever OASA_UPLOAD_PARALLEL says.
const ArchiveOrg = "archiveorg"

// Registry holds the pools and limiters of one run. A nil *Registry hands
// out nil pools and limiters, which do not limit anything.
type Registry struct {
	cfg               Config
	pools             []*Pool
	byName            map[string]*Pool
	login             *Keyed
	api               *Keyed
	download          *Keyed
	share             *Keyed
	telegram          *Keyed
	parallel          *Concurrency
	hosts             *Hosts
	pacer             *TelegramPacer
	downloadThrottled history
	capHeld           history

	mu        sync.Mutex
	uploadBW  map[string]*Throttle
	uploadSet []string
}

// New builds the pools and limiters of cfg.
func New(cfg Config) *Registry {
	cfg = cfg.Normalized()
	r := &Registry{cfg: cfg, byName: map[string]*Pool{}, uploadBW: map[string]*Throttle{}}
	for _, p := range []*Pool{
		NewPool(PoolExports, cfg.ExportWorkers),
		NewPool(PoolRenders, cfg.RenderWorkers),
		NewPool(PoolIndex, cfg.IndexWorkers),
		NewPool(PoolFinder, cfg.FinderMaxRequests),
		NewPool(PoolEPG, cfg.EPGParallel),
		NewPool(PoolObserver, cfg.ObserverParallel),
		NewPool(PoolTranscribe, cfg.TranscribeParallel),
		NewPool(PoolLLM, 1),
	} {
		r.pools = append(r.pools, p)
		r.byName[p.Name] = p
	}
	r.login = NewKeyed(LimitLogin, cfg.LoginRate, cfg.LoginRate)
	r.api = NewKeyed(LimitAPI, cfg.APIRate, cfg.APIBurst)
	// Downloads and playback fetch segment after segment, so their burst is
	// a quarter of a minute's requests.
	r.download = NewKeyed(LimitDownload, cfg.DownloadRate, max(cfg.DownloadRate/4, 1))
	r.share = NewKeyed(LimitShare, cfg.ShareRate, max(cfg.ShareRate/4, 1))
	r.telegram = NewKeyed(LimitTelegram, cfg.TelegramRate, max(cfg.TelegramRate/4, 1))
	r.parallel = NewConcurrency(LimitDownloadPar, cfg.DownloadParallel)
	r.hosts = NewHosts(cfg.ScrapeRate)
	r.pacer = NewTelegramPacer(cfg.TelegramSendRate, cfg.TelegramChatRate)
	return r
}

// Config is the configuration the registry was built from.
func (r *Registry) Config() Config {
	if r == nil {
		return Defaults()
	}
	return r.cfg
}

// Pool returns a named pool (nil when unknown or r is nil).
func (r *Registry) Pool(name string) *Pool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byName[name]
}

// UploadPool is the pool of one upload destination, created on first use.
// Archive.org always gets 1: its pacing rules allow one upload at a time per
// account. S3 and FTP destinations get OASA_UPLOAD_PARALLEL.
func (r *Registry) UploadPool(destination string) *Pool {
	if r == nil {
		return nil
	}
	name := PoolUploads + ":" + destination
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.byName[name]; p != nil {
		return p
	}
	size := r.cfg.UploadParallel
	if destination == ArchiveOrg || strings.HasPrefix(destination, ArchiveOrg+":") {
		size = 1
	}
	p := NewPool(name, max(size, 1))
	r.pools = append(r.pools, p)
	r.byName[name] = p
	return p
}

// UploadThrottle is the bandwidth throttle of one destination (nil: no
// limit). Parallel uploads to that destination share it.
func (r *Registry) UploadThrottle(destination string) *Throttle {
	if r == nil || r.cfg.UploadKbps <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.uploadBW[destination]; t != nil {
		return t
	}
	t := NewThrottle(r.cfg.UploadKbps)
	r.uploadBW[destination] = t
	r.uploadSet = append(r.uploadSet, destination)
	return t
}

// NewDownloadThrottle returns the throttle of one download stream (nil when
// OASA_DOWNLOAD_KBPS is 0). Each stream gets its own rate.
func (r *Registry) NewDownloadThrottle() *Throttle {
	if r == nil || r.cfg.DownloadKbps <= 0 {
		return nil
	}
	t := NewThrottle(r.cfg.DownloadKbps)
	t.hist = &r.downloadThrottled
	return t
}

// Login, API, Download, Share and Telegram return the inbound limiters.
func (r *Registry) Login() *Keyed {
	if r == nil {
		return nil
	}
	return r.login
}

func (r *Registry) API() *Keyed {
	if r == nil {
		return nil
	}
	return r.api
}

func (r *Registry) Download() *Keyed {
	if r == nil {
		return nil
	}
	return r.download
}

func (r *Registry) Share() *Keyed {
	if r == nil {
		return nil
	}
	return r.share
}

func (r *Registry) Telegram() *Keyed {
	if r == nil {
		return nil
	}
	return r.telegram
}

// DownloadParallel bounds concurrent downloads per user.
func (r *Registry) DownloadParallel() *Concurrency {
	if r == nil {
		return nil
	}
	return r.parallel
}

// Hosts is the shared outbound per-host limiter.
func (r *Registry) Hosts() *Hosts {
	if r == nil {
		return nil
	}
	return r.hosts
}

// TelegramPacer spaces Bot API sends.
func (r *Registry) TelegramPacer() *TelegramPacer {
	if r == nil {
		return nil
	}
	return r.pacer
}

// LimitStats is one limiter's state for the capacity view.
type LimitStats struct {
	Name string `json:"name"`
	// Rate is per minute for request limits, per second for Telegram
	// sends, kbit/s for bandwidth and concurrent operations for
	// download_parallel; 0 means off.
	Rate  int    `json:"rate"`
	Burst int    `json:"burst,omitempty"`
	Unit  string `json:"unit"`
	// Keys is how many sessions, users, IP addresses or hosts are tracked.
	Keys int `json:"keys"`
	// LimitedLastHour counts refused, delayed or throttled operations.
	LimitedLastHour int64 `json:"limited_last_hour"`
}

// Snapshot is the state of every pool and limiter.
type Snapshot struct {
	Pools  []PoolStats  `json:"pools"`
	Limits []LimitStats `json:"limits"`
}

// Snapshot reports the pools and limiters.
func (r *Registry) Snapshot() Snapshot {
	out := Snapshot{Pools: []PoolStats{}, Limits: []LimitStats{}}
	if r == nil {
		return out
	}
	r.mu.Lock()
	pools := append([]*Pool(nil), r.pools...)
	uploads := make(map[string]*Throttle, len(r.uploadBW))
	for k, v := range r.uploadBW {
		uploads[k] = v
	}
	r.mu.Unlock()
	for _, p := range pools {
		out.Pools = append(out.Pools, p.Stats())
	}
	keyed := func(k *Keyed, unit string) LimitStats {
		return LimitStats{Name: k.Name, Rate: k.PerMinute(), Burst: k.Burst(), Unit: unit, Keys: k.Keys(), LimitedLastHour: k.LimitedLastHour()}
	}
	out.Limits = append(out.Limits,
		LimitStats{Name: LimitLogin, Rate: r.cfg.LoginRate, Unit: "failures/min", Keys: r.login.Keys(), LimitedLastHour: r.login.LimitedLastHour()},
		keyed(r.api, "requests/min"),
		keyed(r.download, "requests/min"),
		LimitStats{Name: LimitDownloadPar, Rate: r.parallel.Max(), Unit: "downloads", Keys: r.parallel.Active(), LimitedLastHour: r.parallel.LimitedLastHour()},
		LimitStats{Name: LimitDownloadKbps, Rate: r.cfg.DownloadKbps, Unit: "kbit/s", LimitedLastHour: r.downloadThrottled.lastHour(timeNow())},
		keyed(r.share, "requests/min"),
		keyed(r.telegram, "commands/min"),
		keyed(r.hosts.limiter, "requests/min"),
		LimitStats{Name: LimitTelegramSend, Rate: r.cfg.TelegramSendRate, Unit: "messages/s", LimitedLastHour: r.pacer.Delayed()},
		LimitStats{Name: LimitUsageCaps, Unit: "operations", LimitedLastHour: r.capHeld.lastHour(timeNow())},
	)
	var uploadThrottled int64
	for _, t := range uploads {
		uploadThrottled += t.ThrottledLastHour()
	}
	out.Limits = append(out.Limits, LimitStats{Name: LimitUploadKbps, Rate: r.cfg.UploadKbps, Unit: "kbit/s", Keys: len(uploads), LimitedLastHour: uploadThrottled})
	return out
}

// NoteCapHeld counts an operation or download a data or storage cap held
// or refused; the capacity view shows them under usage_caps.
func (r *Registry) NoteCapHeld() {
	if r == nil {
		return
	}
	r.capHeld.add(timeNow())
}

package limits

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/settings"
)

// The defaults must equal the constants the settings replaced, so an
// upgrade without new settings behaves exactly as before.
func TestDefaultsEqualPreviousConstants(t *testing.T) {
	previous := map[string]int{
		"OASA_FFMPEG_THREADS":      0, // no -threads option
		"OASA_EXPORT_WORKERS":      1, // one export loop
		"OASA_RENDER_WORKERS":      1, // one day at a time
		"OASA_INDEX_WORKERS":       0, // every recorder indexes its own segments
		"OASA_FINDER_PARALLEL":     6, // streamfind parallelProbes
		"OASA_FINDER_MAX_REQUESTS": 1, // Server.finderBusy
		"OASA_EPG_PARALLEL":        1, // sources refreshed one by one
		"OASA_OBSERVER_PARALLEL":   4, // observer.Service default
		"OASA_UPLOAD_PARALLEL":     1, // one upload queue
		"OASA_TRANSCRIBE_PARALLEL": 1, // one transcription loop
		"OASA_LOGIN_RATE":          5, // 5 failed logins per minute
		"OASA_DOWNLOAD_KBPS":       0, // no bandwidth limit
		"OASA_DOWNLOAD_PARALLEL":   0, // no concurrency limit
		"OASA_UPLOAD_KBPS":         0, // no upload throttle
		"OASA_TELEGRAM_SEND_RATE":  TelegramMaxPerSecond,
		"OASA_TELEGRAM_CHAT_RATE":  TelegramMaxChatMinute,
		"OASA_TELEGRAM_RATE":       0, // no bot command limit
		"OASA_SHARE_RATE":          0, // no shared-link limit
	}
	defaults := Defaults()
	for key, want := range previous {
		got, ok := defaults.Value(key)
		if !ok || got != want {
			t.Errorf("%s default %d, previous behaviour %d", key, got, want)
		}
	}
	// Limits that did not exist before and are on by default. Each is keyed
	// by session (API, downloads) or protects other people's servers
	// (scraping, which the spec gives a polite default); a new entry here
	// must be a deliberate decision.
	newLimits := map[string]int{
		"OASA_API_RATE":      600,
		"OASA_API_BURST":     120,
		"OASA_DOWNLOAD_RATE": 600,
		"OASA_SCRAPE_RATE":   30,
	}
	for key, want := range newLimits {
		if got, _ := defaults.Value(key); got != want {
			t.Errorf("%s default %d, want %d", key, got, want)
		}
	}
	for _, s := range Specs {
		_, old := previous[s.Key]
		_, added := newLimits[s.Key]
		if !old && !added {
			t.Errorf("%s: default not covered by this test", s.Key)
		}
	}
	// A configuration built without Parse never refuses every login or
	// stops the queues.
	if zero := (Config{}).Normalized(); zero.LoginRate != 5 || zero.ExportWorkers != 1 || zero.TelegramSendRate != TelegramMaxPerSecond {
		t.Fatalf("zero configuration: %+v", zero)
	}
}

func TestParseValidatesRanges(t *testing.T) {
	for _, s := range Specs {
		for value, ok := range map[string]bool{
			strconv.Itoa(s.Min): true, strconv.Itoa(s.Max): true,
			strconv.Itoa(s.Min - 1): false, strconv.Itoa(s.Max + 1): false, "x": false, "1.5": false,
		} {
			c, err := Parse(func(key string) string {
				if key == s.Key {
					return value
				}
				return ""
			})
			if (err == nil) != ok {
				t.Errorf("%s=%s: err=%v", s.Key, value, err)
			}
			if ok {
				if got, _ := c.Value(s.Key); strconv.Itoa(got) != value {
					t.Errorf("%s=%s parsed as %d", s.Key, value, got)
				}
			}
		}
	}
	if c, err := Parse(func(string) string { return "" }); err != nil || c != Defaults() {
		t.Fatal("unset settings must give the defaults")
	}
}

// Every setting is in the registry with the same default, as a number, in
// the agreed group. Only the limit of failed logins, which also protects the
// password of the sensitive settings, needs that password itself.
func TestSettingsRegistryMatchesSpecs(t *testing.T) {
	groups := map[string]string{"OASA_LOGIN_RATE": "Security", "OASA_API_RATE": "Security", "OASA_SCRAPE_RATE": "Network",
		"OASA_UPLOAD_KBPS": "Network", "OASA_EXPORT_WORKERS": "Performance", "OASA_TELEGRAM_CHAT_RATE": "Network"}
	for _, s := range Specs {
		d, ok := settings.Find(s.Key)
		if !ok {
			t.Errorf("%s is not in the settings registry", s.Key)
			continue
		}
		if d.Default != strconv.Itoa(s.Default) || d.Kind != settings.Number || d.Sensitive != (s.Key == "OASA_LOGIN_RATE") {
			t.Errorf("%s: registry %+v, spec default %d", s.Key, d, s.Default)
		}
		if want := groups[s.Key]; want != "" && d.Group != want {
			t.Errorf("%s in group %s, want %s", s.Key, d.Group, want)
		}
		if !strings.Contains(d.Help, strconv.Itoa(s.Min)) || !strings.Contains(d.Help, strconv.Itoa(s.Max)) {
			t.Errorf("%s: help does not name the range %d to %d", s.Key, s.Min, s.Max)
		}
	}
}

// Each pool runs at most its size of blocking fake jobs at once and counts
// the waiting ones.
func TestPoolsRespectTheirSize(t *testing.T) {
	cfg := Defaults()
	cfg.ExportWorkers, cfg.RenderWorkers, cfg.IndexWorkers, cfg.FinderMaxRequests = 3, 2, 2, 2
	cfg.EPGParallel, cfg.ObserverParallel, cfg.TranscribeParallel, cfg.UploadParallel = 2, 3, 2, 4
	r := New(cfg)
	sizes := map[string]int{PoolExports: 3, PoolRenders: 2, PoolIndex: 2, PoolFinder: 2, PoolEPG: 2, PoolObserver: 3,
		PoolTranscribe: 2, "upload:s3-main": 4, "upload:" + ArchiveOrg: 1}
	r.UploadPool("s3-main")
	r.UploadPool(ArchiveOrg)
	for name, size := range sizes {
		pool := r.Pool(name)
		if pool == nil || pool.Size() != size {
			t.Fatalf("%s: %v", name, pool.Stats())
		}
		var running, peak atomic.Int64
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < size*3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release, err := pool.Acquire(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				defer release()
				n := running.Add(1)
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				<-gate
				running.Add(-1)
			}()
		}
		deadline := time.Now().Add(5 * time.Second)
		for pool.Stats().Busy != int64(size) || pool.Stats().Queued != int64(size*2) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", name, pool.Stats())
			}
			time.Sleep(time.Millisecond)
		}
		if _, ok := pool.TryAcquire(); ok {
			t.Fatalf("%s: TryAcquire succeeded on a full pool", name)
		}
		close(gate)
		wg.Wait()
		if peak.Load() != int64(size) || pool.Stats().Busy != 0 || pool.Stats().Queued != 0 {
			t.Fatalf("%s: peak %d, stats %+v", name, peak.Load(), pool.Stats())
		}
	}
}

func TestArchiveOrgUploadsStayOneAtATime(t *testing.T) {
	cfg := Defaults()
	cfg.UploadParallel = 8
	r := New(cfg)
	if r.UploadPool(ArchiveOrg).Size() != 1 || r.UploadPool(ArchiveOrg+":other-account").Size() != 1 || r.UploadPool("ftp").Size() != 8 {
		t.Fatal("Archive.org must stay at one upload per account")
	}
	var nilRegistry *Registry
	if release, err := nilRegistry.Pool(PoolExports).Acquire(context.Background()); err != nil {
		t.Fatal(err)
	} else {
		release()
	}
}

func TestKeyedAllowsBurstThenRefuses(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := NewKeyed("api", 60, 3)
	k.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if d := k.Allow("a"); !d.OK {
			t.Fatalf("request %d refused within the burst", i)
		}
	}
	d := k.Allow("a")
	if d.OK || !d.First || d.RetryAfter <= 0 || d.RetryAfter > time.Second || RetryAfterSeconds(d.RetryAfter) != 1 {
		t.Fatalf("over the burst: %+v", d)
	}
	if d := k.Allow("a"); d.OK || d.First {
		t.Fatalf("second refusal must not be first: %+v", d)
	}
	if !k.Allow("b").OK {
		t.Fatal("keys must not share a bucket")
	}
	now = now.Add(time.Second)
	if d := k.Allow("a"); !d.OK {
		t.Fatalf("token not refilled: %+v", d)
	}
	if k.LimitedLastHour() != 2 {
		t.Fatalf("limited count %d", k.LimitedLastHour())
	}
	now = now.Add(61 * time.Minute)
	if k.LimitedLastHour() != 0 {
		t.Fatal("events older than an hour still counted")
	}
	if !NewKeyed("off", 0, 1).Allow("x").OK {
		t.Fatal("rate 0 must not limit")
	}
}

func TestIdleKeysAreEvicted(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := NewKeyed("share", 60, 5)
	k.now = func() time.Time { return now }
	k.maxKeys = 100
	for i := 0; i < 1000; i++ {
		k.Allow(fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	if n := k.Keys(); n > 100 {
		t.Fatalf("%d keys held, bound 100", n)
	}
	now = now.Add(10 * time.Minute)
	k.Allow("new")
	if n := k.Keys(); n != 1 {
		t.Fatalf("idle keys not evicted: %d left", n)
	}
	c := NewConcurrency("downloads", 2)
	var releases []func()
	for i := 0; i < 2; i++ {
		release, ok := c.Enter("user:1")
		if !ok {
			t.Fatal("within the bound")
		}
		releases = append(releases, release)
	}
	if _, ok := c.Enter("user:1"); ok {
		t.Fatal("over the bound")
	}
	for _, release := range releases {
		release()
		release()
	}
	if c.Active() != 0 || c.LimitedLastHour() != 1 {
		t.Fatalf("active %d limited %d", c.Active(), c.LimitedLastHour())
	}
}

func TestHostCapsNeverLoosen(t *testing.T) {
	h := NewHosts(30)
	h.Cap("de1.api.radio-browser.info", 60, 1)
	if len(h.caps) != 0 {
		t.Fatal("a cap above the shared rate must be ignored")
	}
	h.Cap("onlinestream.live", 6, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := h.Wait(ctx, "OnlineStream.live"); err != nil {
		t.Fatal(err)
	}
	if err := h.Wait(ctx, "onlinestream.live"); err == nil {
		t.Fatal("the stricter cap did not hold the second request")
	}
}

func TestTelegramPacerClampsToTelegramLimits(t *testing.T) {
	p := NewTelegramPacer(1000, 1000)
	if p.global.perSecond != TelegramMaxPerSecond || p.chats.PerMinute() != TelegramMaxChatMinute || p.groups.PerMinute() != TelegramMaxGroupMin {
		t.Fatalf("not clamped: %v %d %d", p.global.perSecond, p.chats.PerMinute(), p.groups.PerMinute())
	}
	if p.chats.Reserve("5") != 0 {
		t.Fatal("first message to a chat must not wait")
	}
	if wait := p.chats.Reserve("5"); wait < 900*time.Millisecond || wait > time.Second {
		t.Fatalf("second message to the same chat waits %s, want about 1 s", wait)
	}
	if p.chats.Reserve("6") != 0 {
		t.Fatal("chats must not share a bucket")
	}
	if wait := (func() time.Duration { p.groups.Reserve("-7"); return p.groups.Reserve("-7") })(); wait < 2900*time.Millisecond {
		t.Fatalf("groups allow at most 20 per minute: waited %s", wait)
	}
}

// Uploading through the throttle to a fake server keeps within ±15 % of the
// configured rate over 5 seconds.
func TestUploadThrottleAccuracy(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 5 seconds")
	}
	t.Parallel()
	var received atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
	}))
	defer server.Close()
	cfg := Defaults()
	cfg.UploadKbps = 400 // 50,000 bytes per second
	r := New(cfg)
	throttle := r.UploadThrottle("s3-main")
	if throttle == nil || r.UploadThrottle("s3-main") != throttle {
		t.Fatal("one throttle per destination")
	}
	const size = 250_000
	start := time.Now()
	ctx := context.Background()
	body := throttle.Reader(ctx, strings.NewReader(strings.Repeat("x", size)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = size
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	elapsed := time.Since(start)
	rate := float64(received.Load()) / elapsed.Seconds()
	if received.Load() != size || rate < 50_000*0.85 || rate > 50_000*1.15 {
		t.Fatalf("sent %d bytes in %s: %.0f B/s, want 50000 ±15%%", received.Load(), elapsed, rate)
	}
	if throttle.ThrottledLastHour() != 1 {
		t.Fatalf("throttled streams: %d", throttle.ThrottledLastHour())
	}
	snap := r.Snapshot()
	last := snap.Limits[len(snap.Limits)-1]
	if last.Name != LimitUploadKbps || last.Rate != 400 || last.LimitedLastHour != 1 {
		t.Fatalf("snapshot: %+v", last)
	}
}

func TestDownloadWriterThrottles(t *testing.T) {
	cfg := Defaults()
	cfg.DownloadKbps = 800 // 100,000 bytes per second; burst 10,000
	r := New(cfg)
	w := httptest.NewRecorder()
	throttled := r.NewDownloadThrottle().Writer(context.Background(), w)
	start := time.Now()
	if n, err := throttled.Write(make([]byte, 30_000)); n != 30_000 || err != nil {
		t.Fatal(n, err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond || elapsed > 600*time.Millisecond {
		t.Fatalf("30 kB at 100 kB/s with a 10 kB burst took %s", elapsed)
	}
	if w.Body.Len() != 30_000 || New(Defaults()).NewDownloadThrottle() != nil {
		t.Fatal("writer")
	}
}

// The page shows the ranges of the definitions; Parse enforces those of Specs.
func TestDefinitionsNameTheRangesOfSpecs(t *testing.T) {
	for _, s := range Specs {
		d, ok := settings.Find(s.Key)
		if !ok || d.Kind != settings.Number || d.Min != strconv.Itoa(s.Min) || d.Max != strconv.Itoa(s.Max) || d.Default != strconv.Itoa(s.Default) || d.Step != "" {
			t.Errorf("%s: %q to %q, default %q; Specs has %d to %d, default %d", s.Key, d.Min, d.Max, d.Default, s.Min, s.Max, s.Default)
		}
	}
}

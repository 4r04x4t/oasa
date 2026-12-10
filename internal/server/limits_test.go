package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/telegram"
)

func limitedServer(t *testing.T, change func(*limits.Config)) *Server {
	t.Helper()
	s := streamTestServer(t)
	cfg := limits.Defaults()
	change(&cfg)
	s.Limits = limits.New(cfg)
	return s
}

func limitCall(s *Server, method, path, remote string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://example.test"+path, nil)
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	if remote != "" {
		r.RemoteAddr = remote
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func retryAfter(t *testing.T, w *httptest.ResponseRecorder) int {
	t.Helper()
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429: %s", w.Code, w.Body)
	}
	seconds, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || seconds < 1 {
		t.Fatalf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	return seconds
}

// The API limit allows its burst per session and then answers 429 with
// Retry-After; downloads are exempt but have their own limit.
func TestAPIAndDownloadRateLimits(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.APIRate, c.APIBurst, c.DownloadRate = 60, 3, 4 })
	for i := 0; i < 3; i++ {
		if w := limitCall(s, http.MethodGet, "/api/auth/me", ""); w.Code != http.StatusOK {
			t.Fatalf("request %d within the burst: %d", i, w.Code)
		}
	}
	if seconds := retryAfter(t, limitCall(s, http.MethodGet, "/api/auth/me", "")); seconds != 1 {
		t.Fatalf("Retry-After %d, want 1 at 60/min", seconds)
	}
	var body map[string]string
	_ = json.Unmarshal(limitCall(s, http.MethodGet, "/api/stations", "").Body.Bytes(), &body)
	if body["detail"] != msgTooManyRequests || i18n.T(i18n.Hungarian, msgTooManyRequests) == msgTooManyRequests {
		t.Fatalf("detail %q", body["detail"])
	}
	// The download limit has a burst of 1 at 4/min, separate from the API.
	if w := limitCall(s, http.MethodGet, "/api/exports/go-missing/download", ""); w.Code == http.StatusTooManyRequests {
		t.Fatal("downloads must not count toward the API limit")
	}
	if seconds := retryAfter(t, limitCall(s, http.MethodGet, "/api/timeshift/segment/1", "")); seconds < 14 || seconds > 15 {
		t.Fatalf("download Retry-After %d, want 15 at 4/min", seconds)
	}
	snap := s.Limits.Snapshot()
	counts := map[string]int64{}
	for _, l := range snap.Limits {
		counts[l.Name] = l.LimitedLastHour
	}
	if counts[limits.LimitAPI] != 2 || counts[limits.LimitDownload] != 1 {
		t.Fatalf("limited counts: %v", counts)
	}
}

func TestDownloadsAtOncePerUser(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.DownloadParallel = 1 })
	user := User{ID: 7, Role: "user"}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/exports/go-a/download", nil)
	_, release, ok := s.limitRequest(httptest.NewRecorder(), r, user)
	if !ok {
		t.Fatal("first download refused")
	}
	w := httptest.NewRecorder()
	if _, _, ok := s.limitRequest(w, r, user); ok {
		t.Fatal("second download at once allowed")
	}
	retryAfter(t, w)
	if _, other, ok := s.limitRequest(httptest.NewRecorder(), r, User{ID: 8}); !ok {
		t.Fatal("another user blocked")
	} else {
		other()
	}
	release()
	if _, again, ok := s.limitRequest(httptest.NewRecorder(), r, user); !ok {
		t.Fatal("download after the first finished refused")
	} else {
		again()
	}
}

func TestShareLinksLimitedPerIP(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.ShareRate = 4 })
	if w := limitCall(s, http.MethodGet, "/share/abc", "192.0.2.1:1000"); w.Code == http.StatusTooManyRequests {
		t.Fatal("first share request limited")
	}
	retryAfter(t, limitCall(s, http.MethodGet, "/share/abc", "192.0.2.1:1001"))
	if w := limitCall(s, http.MethodGet, "/share/abc", "192.0.2.2:1000"); w.Code == http.StatusTooManyRequests {
		t.Fatal("another IP address limited")
	}
}

func TestLoginRateSetting(t *testing.T) {
	ctx := context.Background()
	s := limitedServer(t, func(c *limits.Config) { c.LoginRate = 2 })
	if err := Bootstrap(ctx, s.DB, "TEST-IDENTITY-02", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	login := func(password string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://example.test/api/auth/login",
			strings.NewReader(`{"identifier":"TEST-IDENTITY-02","password":"`+password+`"}`))
		r.RemoteAddr = "127.0.0.9:1"
		r.Header.Set("Origin", "http://example.test")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	for i := 0; i < 2; i++ {
		if w := login("wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if seconds := retryAfter(t, login("test-passphrase-long")); seconds > 60 {
		t.Fatalf("Retry-After %d", seconds)
	}
	if s.loginLimit() != 2 || (&Server{}).loginLimit() != 5 {
		t.Fatal("login limit default must stay 5")
	}
}

func TestFinderRequestsAtOnce(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.FinderMaxRequests = 2 })
	a, ok1 := s.finderSlot()
	b, ok2 := s.finderSlot()
	if _, ok3 := s.finderSlot(); !ok1 || !ok2 || ok3 {
		t.Fatalf("slots: %v %v %v", ok1, ok2, ok3)
	}
	a()
	b()
	plain := &Server{}
	release, ok := plain.finderSlot()
	if _, again := plain.finderSlot(); !ok || again {
		t.Fatal("without settings one search runs at a time, as before")
	}
	release()
}

// The export queue runs as many workers as OASA_EXPORT_WORKERS, never more.
func TestQueueWorkersRespectPoolSize(t *testing.T) {
	for _, size := range []int{1, 3} {
		s := limitedServer(t, func(c *limits.Config) { c.ExportWorkers = size })
		ctx, cancel := context.WithCancel(context.Background())
		var running, peak, jobs atomic.Int64
		gate := make(chan struct{})
		var once sync.Once
		job := func(ctx context.Context) error {
			if jobs.Add(1) > int64(size)*2 {
				return nil
			}
			n := running.Add(1)
			defer running.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			select {
			case <-gate:
			case <-ctx.Done():
			}
			return nil
		}
		done := make(chan error)
		go func() { done <- s.runQueue(ctx, limits.PoolExports, 5*time.Millisecond, "test", job) }()
		deadline := time.Now().Add(5 * time.Second)
		for s.Limits.Pool(limits.PoolExports).Stats().Busy != int64(size) {
			if time.Now().After(deadline) {
				t.Fatalf("size %d: busy %+v", size, s.Limits.Pool(limits.PoolExports).Stats())
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond)
		if peak.Load() != int64(size) {
			t.Fatalf("size %d: %d jobs ran at once", size, peak.Load())
		}
		once.Do(func() { close(gate) })
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestRenderWorkersClaimEachDayOnce(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.RenderWorkers = 4 })
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','pending','x','x')`); err != nil {
		t.Fatal(err)
	}
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := s.claimDay(context.Background(), 1, "2026-12-01"); err != nil {
				t.Error(err)
			} else if ok {
				claimed.Add(1)
			}
		}()
	}
	wg.Wait()
	if claimed.Load() != 1 {
		t.Fatalf("day claimed %d times", claimed.Load())
	}
}

func TestEPGGroupsKeepSharedDownloadsTogether(t *testing.T) {
	sources := []epgSource{
		{ID: 1, Kind: "xmltv", URL: "https://guide.example/a.xml"},
		{ID: 2, Kind: "html", URL: "https://radio.example/"},
		{ID: 3, Kind: "xmltv", URL: "https://guide.example/a.xml"},
		{ID: 4, Kind: "xmltv", URL: "https://guide.example/a.xml", UserAgent: "other"},
	}
	groups := epgGroups(sources)
	if len(groups) != 3 || len(groups[0]) != 2 || groups[0][0].ID != 1 || groups[0][1].ID != 3 || groups[1][0].ID != 2 || groups[2][0].ID != 4 {
		t.Fatalf("groups: %+v", groups)
	}
	s := limitedServer(t, func(c *limits.Config) { c.EPGParallel = 2 })
	var running, peak atomic.Int64
	err := s.refreshGroups(context.Background(), groups, func(epgSource) error {
		n := running.Add(1)
		defer running.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	if err != nil || peak.Load() != 2 {
		t.Fatalf("parallel refresh: %v, peak %d", err, peak.Load())
	}
	if s.epgPerPass() != epgRefreshPerPass || limitedServer(t, func(c *limits.Config) { c.EPGParallel = 8 }).epgPerPass() != 8 {
		t.Fatal("sources per pass")
	}
}

type capacityRecorder struct{ fakeRecorder }

func (*capacityRecorder) Usage() []recorder.Usage { return nil }
func (*capacityRecorder) RecorderLimits() recorder.Limits {
	return recorder.Limits{MaxRecorders: 3, MaxCPUPercent: 80}
}

func TestCapacityReportsPoolsAndLimits(t *testing.T) {
	s := limitedServer(t, func(c *limits.Config) { c.ExportWorkers = 2 })
	s.Recorders = &capacityRecorder{}
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-q1',1,'a','b','pending','x')`); err != nil {
		t.Fatal(err)
	}
	code, out := adminCall(t, s, http.MethodGet, "/api/capacity", "")
	if code != http.StatusOK {
		t.Fatalf("capacity: %d %v", code, out)
	}
	limitsOut := out["limits"].(map[string]any)
	if limitsOut["max_recorders"] != float64(3) || len(limitsOut["rates"].([]any)) < 10 {
		t.Fatalf("limits: %v", limitsOut)
	}
	pools := out["pools"].([]any)
	first := pools[0].(map[string]any)
	if first["name"] != limits.PoolExports || first["size"] != float64(2) || first["queued"] != float64(1) {
		t.Fatalf("pools: %v", pools)
	}
	// Transcription and language model jobs run on the shared pools too.
	names := map[string]bool{}
	for _, p := range pools {
		names[p.(map[string]any)["name"].(string)] = true
	}
	if !names[limits.PoolTranscribe] || !names[limits.PoolLLM] || !names[limits.PoolObserver] {
		t.Fatalf("pools: %v", pools)
	}
	report := (&TelegramCommands{Language: "hu", Limits: s.Limits}).limitsReport()
	if !strings.Contains(report, "Exportok és részletek: 0/2") || !strings.Contains(report, "Sebességkorlátok") {
		t.Fatalf("Hungarian /limits: %s", report)
	}
	if text, err := (&TelegramCommands{}).Handle(context.Background(), nil, telegramUpdate("limits")); err != nil ||
		!strings.Contains(text, "Requests per web host: 30/min, 0") || !strings.Contains(text, "Segment indexing: 0/no limit") {
		t.Fatalf("/limits: %v %s", err, text)
	}
}

func telegramUpdate(command string) telegram.AcceptedUpdate {
	return telegram.AcceptedUpdate{Command: command, Admin: true}
}

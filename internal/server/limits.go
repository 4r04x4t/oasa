package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
)

// Messages of limited requests; the interface translates them.
const (
	msgTooManyRequests  = "Too many requests; wait a moment and try again"
	msgTooManyDownloads = "Too many downloads at once; wait until one finishes"
)

// finderRetry is the Retry-After of a refused stream finder search.
const finderRetry = 5 * time.Second

// tooMany answers HTTP 429 with Retry-After.
func tooMany(w http.ResponseWriter, wait time.Duration, detail string) {
	w.Header().Set("Retry-After", strconv.Itoa(limits.RetryAfterSeconds(wait)))
	failure(w, http.StatusTooManyRequests, detail)
}

// isDownload reports requests that send files or playback audio: they are
// exempt from the API rate and count toward the download rate instead.
func isDownload(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	return strings.HasPrefix(p, "/api/timeshift/segment/") ||
		strings.HasPrefix(p, "/api/exports/") && strings.HasSuffix(p, "/download") ||
		strings.HasPrefix(p, "/api/daily-archive/files/") && strings.HasSuffix(p, "/download") ||
		strings.HasPrefix(p, "/api/stations/") && strings.HasSuffix(p, "/metadata-log") ||
		p == "/api/timeshift/tracks/export"
}

// sessionKey identifies a session in the limiters without keeping its
// token.
func sessionKey(r *http.Request) string {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(cookie.Value))
	return hex.EncodeToString(sum[:12])
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return "unknown"
	}
	return host
}

// limitRequest applies the per-session API or download rate, the
// concurrent downloads per user and the download bandwidth. It returns the
// writer to use and a function to call when the request ends; ok is false
// when the request was answered with 429.
func (s *Server) limitRequest(w http.ResponseWriter, r *http.Request, user User) (http.ResponseWriter, func(), bool) {
	if s.Limits == nil {
		return w, func() {}, true
	}
	key := sessionKey(r)
	if !isDownload(r) {
		if d := s.Limits.API().Allow(key); !d.OK {
			tooMany(w, d.RetryAfter, msgTooManyRequests)
			return w, nil, false
		}
		return w, func() {}, true
	}
	if d := s.Limits.Download().Allow(key); !d.OK {
		tooMany(w, d.RetryAfter, msgTooManyRequests)
		return w, nil, false
	}
	release, ok := s.Limits.DownloadParallel().Enter("user:" + strconv.FormatInt(user.ID, 10))
	if !ok {
		tooMany(w, 5*time.Second, msgTooManyDownloads)
		return w, nil, false
	}
	return s.Limits.NewDownloadThrottle().Writer(r.Context(), w), release, true
}

// limitShare applies the per-IP limits of shared and public links.
func (s *Server) limitShare(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func(), bool) {
	if s.Limits == nil {
		return w, func() {}, true
	}
	ip := clientIP(r)
	if d := s.Limits.Share().Allow(ip); !d.OK {
		tooMany(w, d.RetryAfter, msgTooManyRequests)
		return w, nil, false
	}
	release, ok := s.Limits.DownloadParallel().Enter("ip:" + ip)
	if !ok {
		tooMany(w, 5*time.Second, msgTooManyDownloads)
		return w, nil, false
	}
	return s.Limits.NewDownloadThrottle().Writer(r.Context(), w), release, true
}

// loginLimit is OASA_LOGIN_RATE: failures within a minute before further
// attempts are refused (5 before the setting existed).
func (s *Server) loginLimit() int {
	return s.Limits.Config().LoginRate
}

// noteLoginLimited counts a refused login for the capacity view.
func (s *Server) noteLoginLimited(w http.ResponseWriter, until time.Time) {
	s.Limits.Login().Note()
	w.Header().Set("Retry-After", strconv.Itoa(limits.RetryAfterSeconds(time.Until(until))))
}

// finderSlot takes one of OASA_FINDER_MAX_REQUESTS search slots.
func (s *Server) finderSlot() (func(), bool) {
	if pool := s.Limits.Pool(limits.PoolFinder); pool != nil {
		return pool.TryAcquire()
	}
	if !s.finderBusy.CompareAndSwap(false, true) {
		return func() {}, false
	}
	return func() { s.finderBusy.Store(false) }, true
}

// runQueue runs a polling job queue with as many worker loops as the pool's
// size. Each worker claims jobs atomically, so one worker behaves exactly
// like the single loop before the setting existed.
func (s *Server) runQueue(ctx context.Context, poolName string, interval time.Duration, label string, next func(context.Context) error) error {
	pool := s.Limits.Pool(poolName)
	workers := pool.Workers()
	done := make(chan struct{}, workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				release, err := pool.Acquire(ctx)
				if err == nil {
					func() {
						defer release()
						defer logPanic(label)
						err = next(ctx)
					}()
				}
				if err != nil && ctx.Err() == nil {
					log.Printf("%s: %v", label, err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	for i := 0; i < workers; i++ {
		<-done
	}
	return nil
}

// parallelEach runs fn for every item with at most n at once.
func parallelEach[T any](n int, items []T, fn func(T)) {
	if n < 1 {
		n = 1
	}
	sem := make(chan struct{}, n)
	done := make(chan struct{}, len(items))
	for _, item := range items {
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; done <- struct{}{} }()
			defer logPanic("parallel background job")
			fn(item)
		}()
	}
	for range items {
		<-done
	}
}

// claimDay marks a pending day as rendering; false means another render
// worker took it first.
func (s *Server) claimDay(ctx context.Context, station int64, day string) (bool, error) {
	result, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='rendering',error='',updated_at=?
		WHERE station_id=? AND day=? AND status='pending'`, s.clock().Format(time.RFC3339Nano), station, day)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// limitsSnapshot is the pools and limits part of /api/capacity, with the
// queued jobs of the queues counted from the database.
func (s *Server) limitsSnapshot(ctx context.Context) limits.Snapshot {
	snap := s.Limits.Snapshot()
	if s.Limits == nil {
		return snap
	}
	queued := map[string]string{
		limits.PoolExports:    `SELECT COUNT(*) FROM export_jobs WHERE id LIKE 'go-%' AND status='pending'`,
		limits.PoolRenders:    `SELECT COUNT(*) FROM go_daily_archive_days WHERE status='pending'`,
		limits.PoolTranscribe: `SELECT COUNT(*) FROM go_transcript_jobs WHERE status='pending'`,
		limits.PoolLLM:        `SELECT COUNT(*) FROM go_llm_jobs WHERE status='pending'`,
	}
	for i, p := range snap.Pools {
		if query, ok := queued[p.Name]; ok {
			var n int64
			if err := s.DB.QueryRowContext(ctx, query).Scan(&n); err == nil {
				snap.Pools[i].Queued += n
			}
		}
	}
	return snap
}

// renderPending renders pending days with OASA_RENDER_WORKERS workers; each
// worker renders days until none is left. One worker is the loop of
// earlier versions.
func (s *Server) renderPending(ctx context.Context) error {
	pool := s.Limits.Pool(limits.PoolRenders)
	workers := pool.Workers()
	errs := make([]error, workers)
	ids := make([]int, workers)
	for i := range ids {
		ids[i] = i
	}
	parallelEach(workers, ids, func(i int) {
		for ctx.Err() == nil {
			release, err := pool.Acquire(ctx)
			if err != nil {
				return
			}
			// Deferred: a panic is recovered above and must not keep the slot.
			rendered, err := func() (bool, error) {
				defer release()
				return s.renderNextDay(ctx)
			}()
			if err != nil {
				errs[i] = err
				return
			}
			if !rendered {
				return
			}
		}
	})
	return errors.Join(errs...)
}

// capacityLimits is the "limits" object of /api/capacity: the recorder
// limits as before, plus "rates", every rate limiter with its refused or
// delayed requests in the last hour.
func capacityLimits(recorderLimits any, snap limits.Snapshot) map[string]any {
	out := map[string]any{}
	if data, err := json.Marshal(recorderLimits); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	out["rates"] = snap.Limits
	return out
}

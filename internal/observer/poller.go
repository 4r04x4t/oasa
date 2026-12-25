package observer

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
)

// TitleSink receives the title changes of mounts linked to stations, after
// each poll has been stored.
type TitleSink interface {
	ObservedTitle(context.Context, TitleEvent) error
}

// Service polls the enabled observed servers.
type Service struct {
	DB     *sql.DB
	Getter Getter
	// GlobalUserAgent returns OASA_SCRAPER_USER_AGENT, used when a server has
	// no User-Agent of its own; nil or "" falls back to oasa-observer/1.0.
	GlobalUserAgent func() string
	Sink            TitleSink
	RetentionDays   int
	// Now and Tick are replaced in tests.
	Now  func() time.Time
	Tick time.Duration
	// Parallel is the most servers polled at once (default 4) when Pool is
	// nil.
	Parallel int
	// Pool, when set, is OASA_OBSERVER_PARALLEL: each status poll takes one
	// of its slots, so the capacity view shows busy and queued polls.
	Pool Slots

	mu         sync.Mutex
	next       map[int64]time.Time
	running    map[int64]bool
	validators map[int64][2]string
	requested  map[int64]bool
	redetect   map[int64]bool
	wake       chan struct{}
}

// Slots bounds concurrent polls; *limits.Pool implements it.
type Slots interface {
	Acquire(context.Context) (func(), error)
}

// chanSlots is the fixed bound used without a Pool.
type chanSlots chan struct{}

func (c chanSlots) Acquire(ctx context.Context) (func(), error) {
	select {
	case c <- struct{}{}:
		return func() { <-c }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) init() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next == nil {
		s.next = map[int64]time.Time{}
		s.running = map[int64]bool{}
		s.validators = map[int64][2]string{}
		s.requested = map[int64]bool{}
		s.redetect = map[int64]bool{}
		s.wake = make(chan struct{}, 1)
	}
}

// Backoff is the wait after the given number of consecutive errors: the
// interval doubled per error, at most 30 minutes, but never less than the
// interval itself (a server polled hourly is not polled more often because
// it fails).
func Backoff(interval time.Duration, failures int) time.Duration {
	if failures <= 0 || interval >= MaxBackoff {
		return interval
	}
	wait := interval
	for i := 0; i < failures; i++ {
		wait *= 2
		if wait >= MaxBackoff {
			return MaxBackoff
		}
	}
	return wait
}

// RedetectAfter is how many consecutive errors make a server's status page
// kind be detected again (it may have been upgraded or moved).
const RedetectAfter = 3

// PollNow makes a server due at once (for example after it was added or
// edited), and detects its status page kind again.
func (s *Service) PollNow(id int64) {
	if s == nil {
		return
	}
	s.init()
	s.mu.Lock()
	s.next[id] = time.Time{}
	s.redetect[id] = true
	if s.running[id] {
		s.requested[id] = true
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// NextPoll returns when a server is polled next; zero means as soon as
// possible.
func (s *Service) NextPoll(id int64) time.Time {
	if s == nil {
		return time.Time{}
	}
	s.init()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next[id]
}

type pollTarget struct {
	id        int64
	baseURL   string
	kind      string
	interval  int
	userAgent string
	failures  int
}

// Run polls until ctx ends, and downsamples and prunes the history hourly.
func (s *Service) Run(ctx context.Context) error {
	if s.DB == nil || s.Getter == nil {
		return errors.New("invalid observer configuration")
	}
	s.init()
	tick := s.Tick
	if tick <= 0 {
		tick = time.Second
	}
	slots := s.Pool
	if slots == nil {
		parallel := s.Parallel
		if parallel <= 0 {
			parallel = 4
		}
		slots = make(chanSlots, parallel)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var lastMaintenance time.Time
	for {
		now := s.now()
		if now.Sub(lastMaintenance) >= time.Hour {
			lastMaintenance = now
			if err := Maintain(ctx, s.DB, now, s.RetentionDays); err != nil && ctx.Err() == nil {
				log.Printf("observer maintenance: %v", err)
			}
		}
		targets, err := s.due(ctx, now)
		if err != nil && ctx.Err() == nil {
			log.Printf("observer: %v", err)
		}
		for _, target := range targets {
			release, err := slots.Acquire(ctx)
			if err != nil {
				return nil
			}
			wg.Add(1)
			go func(target pollTarget) {
				defer wg.Done()
				defer release()
				s.poll(ctx, target)
			}(target)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// due returns the enabled servers whose next poll time has come and marks
// them running.
func (s *Service) due(ctx context.Context, now time.Time) ([]pollTarget, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,base_url,kind,interval_seconds,user_agent,failures FROM go_observed_servers WHERE enabled=1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []pollTarget
	for rows.Next() {
		var t pollTarget
		if err := rows.Scan(&t.id, &t.baseURL, &t.kind, &t.interval, &t.userAgent, &t.failures); err != nil {
			return nil, err
		}
		all = append(all, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	present := map[int64]bool{}
	var targets []pollTarget
	for _, t := range all {
		present[t.id] = true
		if s.running[t.id] || now.Before(s.next[t.id]) {
			continue
		}
		s.running[t.id] = true
		if s.redetect[t.id] || t.failures >= RedetectAfter {
			delete(s.redetect, t.id)
			t.kind = KindAuto
		}
		targets = append(targets, t)
	}
	for id := range s.next {
		if !present[id] && !s.running[id] {
			delete(s.next, id)
			delete(s.validators, id)
			delete(s.redetect, id)
		}
	}
	return targets, nil
}

func (s *Service) poll(ctx context.Context, t pollTarget) {
	interval := time.Duration(t.interval) * time.Second
	defer func() {
		// A panic would end the process and with it every recording. Here
		// it ends this poll, and the server is not tried again at once.
		p := recover()
		if p != nil {
			log.Printf("observer: server %d: panic: %v\n%s", t.id, p, debug.Stack())
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.running, t.id)
		if p != nil {
			s.next[t.id] = s.now().Add(Backoff(interval, t.failures+1))
		}
	}()
	failures, err := s.PollOnce(ctx, t.id, t.baseURL, t.kind, t.userAgent)
	if ctx.Err() != nil {
		return
	}
	next := s.now().Add(interval)
	if err != nil {
		next = s.now().Add(Backoff(interval, failures))
	}
	s.mu.Lock()
	// A PollNow during this poll makes the server due again at once.
	if s.requested[t.id] {
		delete(s.requested, t.id)
		s.next[t.id] = time.Time{}
	} else {
		s.next[t.id] = next
	}
	s.mu.Unlock()
}

// PollOnce reads one server's status and stores the result. It returns the
// consecutive error count after this poll.
func (s *Service) PollOnce(ctx context.Context, id int64, baseURL, kind, serverUA string) (int, error) {
	s.init()
	global := ""
	if s.GlobalUserAgent != nil {
		global = s.GlobalUserAgent()
	}
	ua := EffectiveUserAgent(serverUA, global)
	s.mu.Lock()
	validators := s.validators[id]
	s.mu.Unlock()
	result, err := Fetch(ctx, s.Getter, baseURL, kind, ua, validators[0], validators[1])
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		failures, recordErr := RecordFailure(context.WithoutCancel(ctx), s.DB, id, baseURL, describe(err))
		if recordErr != nil && !errors.Is(recordErr, ErrNotFound) {
			log.Printf("observer: server %d: %v", id, recordErr)
		}
		if recordErr == nil {
			// The status cannot be read, so it has no title for the
			// title_source=status stations either: they fall back.
			s.send(ctx, s.missingEvents(ctx, id))
		}
		return failures, err
	}
	events, err := RecordResult(context.WithoutCancel(ctx), s.DB, id, result, s.now())
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			log.Printf("observer: server %d: storing the poll: %v", id, err)
		}
		return 0, err
	}
	s.mu.Lock()
	s.validators[id] = [2]string{result.ETag, result.LastModified}
	s.mu.Unlock()
	s.send(ctx, events)
	return 0, nil
}

func (s *Service) missingEvents(ctx context.Context, id int64) []TitleEvent {
	if s.Sink == nil {
		return nil
	}
	events, err := StatusLinkEvents(context.WithoutCancel(ctx), s.DB, id, nil, s.now())
	if err != nil {
		log.Printf("observer: server %d: %v", id, err)
	}
	return events
}

func (s *Service) send(ctx context.Context, events []TitleEvent) {
	if s.Sink != nil {
		for _, event := range events {
			if err := s.Sink.ObservedTitle(ctx, event); err != nil && ctx.Err() == nil {
				log.Printf("observer: station %d title: %v", event.StationID, err)
			}
		}
	}
}

// describe turns a poll error into a short, stable message for the
// interface; it never contains credentials because none are used.
func describe(err error) string {
	switch {
	case errors.Is(err, streamfind.ErrBlockedAddress):
		return "The address points to a local or private network; it is not read, for security"
	case errors.Is(err, ErrNoStatusPage):
		return "No public Icecast or SHOUTcast status page was found"
	case errors.Is(err, ErrNotRecognized):
		return "The status page could not be read"
	case errors.Is(err, streamfind.ErrNotStatusPage):
		return "The address returned audio, not a status page"
	case errors.Is(err, streamfind.ErrTooLarge):
		return "The status page is larger than 2 MiB"
	}
	return err.Error()
}

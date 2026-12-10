package limits

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Hosts is the outbound request limit per host, shared by every feature that
// reads other people's web servers: the stream finder, programme guide pages
// and feeds, the Icecast observer and the directories.
type Hosts struct {
	limiter *Keyed
	mu      sync.Mutex
	// caps are stricter limits for hosts with their own documented
	// etiquette; the shared setting can never loosen them.
	caps map[string]*Keyed
}

// NewHosts allows perMinute requests per host, with a burst of a third of a
// minute's requests (at most 10).
func NewHosts(perMinute int) *Hosts {
	burst := max(1, min(perMinute/3, 10))
	return &Hosts{limiter: NewKeyed("scrape", perMinute, burst), caps: map[string]*Keyed{}}
}

// No directory used today (radio-browser, rcast, onlinestream.live)
// documents a request spacing, so none registers a cap yet.
// Cap sets a stricter limit for one host, for example a directory's own
// request etiquette. A cap looser than the shared rate has no effect.
func (h *Hosts) Cap(host string, perMinute, burst int) {
	if h == nil || perMinute <= 0 {
		return
	}
	host = strings.ToLower(host)
	if perMinute > h.limiter.PerMinute() {
		return
	}
	h.mu.Lock()
	h.caps[host] = NewKeyed("scrape:"+host, perMinute, burst)
	h.mu.Unlock()
}

// Wait delays a request to host until the host's bucket allows it. When ctx
// ends first, or its deadline comes before the request may be made, the
// reservation is given back, so an abandoned request costs the host nothing.
func (h *Hosts) Wait(ctx context.Context, host string) error {
	if h == nil {
		return ctx.Err()
	}
	host = strings.ToLower(host)
	h.mu.Lock()
	capped := h.caps[host]
	h.mu.Unlock()
	wait := h.limiter.Reserve(host)
	if capped != nil {
		wait = max(wait, capped.Reserve(host))
	}
	if wait > 0 && capped != nil {
		// Delays from a cap count as throttling too.
		h.limiter.Note()
	}
	return waitReserved(ctx, wait, func() {
		h.limiter.Cancel(host)
		if capped != nil {
			capped.Cancel(host)
		}
	})
}

// Limiter is the shared per-host limiter, for reports.
func (h *Hosts) Limiter() *Keyed {
	if h == nil {
		return nil
	}
	return h.limiter
}

// TelegramPacer spaces Bot API sends: a global rate per second and a rate
// per chat per minute, never above Telegram's own limits. When Telegram
// answers 429 with retry_after, Hold stops every send until that time.
type TelegramPacer struct {
	global *Keyed
	chats  *Keyed
	groups *Keyed

	mu        sync.Mutex
	holdUntil time.Time
	held      history
}

// NewTelegramPacer clamps the rates to Telegram's limits.
func NewTelegramPacer(perSecond, chatPerMinute int) *TelegramPacer {
	perSecond = min(max(perSecond, 1), TelegramMaxPerSecond)
	chatPerMinute = min(max(chatPerMinute, 1), TelegramMaxChatMinute)
	return &TelegramPacer{
		global: newKeyedPerSecond("telegram_send", float64(perSecond), perSecond),
		chats:  NewKeyed("telegram_chat", chatPerMinute, 1),
		groups: NewKeyed("telegram_group", min(chatPerMinute, TelegramMaxGroupMin), 1),
	}
}

// Hold records a retry_after from a Telegram 429 answer: no send leaves
// until d has passed, whichever goroutine or chat it belongs to.
func (p *TelegramPacer) Hold(d time.Duration) {
	if p == nil || d <= 0 {
		return
	}
	now := timeNow()
	p.mu.Lock()
	if until := now.Add(d); until.After(p.holdUntil) {
		p.holdUntil = until
	}
	p.mu.Unlock()
	p.held.add(now)
}

// HeldFor is how long sends are still held by a Telegram retry_after.
func (p *TelegramPacer) HeldFor() time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(p.holdUntil.Sub(timeNow()), 0)
}

// Wait delays a send to chat (0: no particular chat) until both the global
// and the chat's rate allow it and no Telegram retry_after is pending. When
// ctx ends first, the reserved send slots are given back.
func (p *TelegramPacer) Wait(ctx context.Context, chat int64) error {
	if p == nil {
		return ctx.Err()
	}
	wait := p.global.Reserve("")
	var per *Keyed
	if chat != 0 {
		per = p.chats
		if chat < 0 {
			per = p.groups
		}
		wait = max(wait, per.Reserve(chatKey(chat)))
	}
	wait = max(wait, p.HeldFor())
	return waitReserved(ctx, wait, func() {
		p.global.Cancel("")
		if per != nil {
			per.Cancel(chatKey(chat))
		}
	})
}

// Delayed counts sends delayed in the last hour.
func (p *TelegramPacer) Delayed() int64 {
	if p == nil {
		return 0
	}
	return p.global.LimitedLastHour() + p.chats.LimitedLastHour() + p.groups.LimitedLastHour() + p.held.lastHour(timeNow())
}

func chatKey(chat int64) string { return strconv.FormatInt(chat, 10) }

// interface checks for the hooks other packages define.
var _ interface {
	Wait(context.Context, string) error
} = (*Hosts)(nil)

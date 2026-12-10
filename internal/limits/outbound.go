package limits

import (
	"context"
	"strconv"
	"strings"
	"sync"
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

// TODO(merge): the onlinestream.live and radio-browser directory clients
// register their documented request spacing here.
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

// Wait delays a request to host until the host's bucket allows it.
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
	return sleep(ctx, wait)
}

// Limiter is the shared per-host limiter, for reports.
func (h *Hosts) Limiter() *Keyed {
	if h == nil {
		return nil
	}
	return h.limiter
}

// TelegramPacer spaces Bot API sends: a global rate per second and a rate
// per chat per minute, never above Telegram's own limits.
type TelegramPacer struct {
	global *Keyed
	chats  *Keyed
	groups *Keyed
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

// Wait delays a send to chat (0: no particular chat) until both the global
// and the chat's rate allow it.
func (p *TelegramPacer) Wait(ctx context.Context, chat int64) error {
	if p == nil {
		return ctx.Err()
	}
	wait := p.global.Reserve("")
	if chat != 0 {
		per := p.chats
		if chat < 0 {
			per = p.groups
		}
		wait = max(wait, per.Reserve(chatKey(chat)))
	}
	return sleep(ctx, wait)
}

// Delayed counts sends delayed in the last hour.
func (p *TelegramPacer) Delayed() int64 {
	if p == nil {
		return 0
	}
	return p.global.LimitedLastHour() + p.chats.LimitedLastHour() + p.groups.LimitedLastHour()
}

func chatKey(chat int64) string { return strconv.FormatInt(chat, 10) }

// interface checks for the hooks other packages define.
var _ interface {
	Wait(context.Context, string) error
} = (*Hosts)(nil)

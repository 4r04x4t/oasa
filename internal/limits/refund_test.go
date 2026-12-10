package limits

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// Abandoned waits give their reservation back: forty requests to a host
// that all time out leave the host's bucket as it was.
func TestCancelledHostWaitsLeaveNoDebt(t *testing.T) {
	h := NewHosts(30) // burst 10, then one request every 2 s
	for i := 0; i < 10; i++ {
		if err := h.Wait(context.Background(), "radio.example"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 40; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		err := h.Wait(ctx, "radio.example")
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait %d: %v", i, err)
		}
	}
	if wait := h.limiter.Reserve("radio.example"); wait > 2100*time.Millisecond {
		t.Fatalf("cancelled waits left a debt: next request waits %s", wait)
	}
}

// A wait longer than the caller's deadline fails at once instead of
// sleeping until the deadline.
func TestWaitBeyondDeadlineFailsAtOnce(t *testing.T) {
	k := NewKeyed("scrape", 6, 1) // one request every 10 s
	if err := k.Wait(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := k.Wait(ctx, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waited %s before failing", elapsed)
	}
	if wait := k.Reserve("a"); wait > 10*time.Second {
		t.Fatalf("refused wait kept its token: %s", wait)
	}
}

// A full map evicts the least recently used key without walking the map,
// and a key in use is never the one evicted.
func TestFullMapEvictsLeastRecentlyUsed(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := NewKeyed("share", 60, 2)
	k.now = func() time.Time { return now }
	k.maxKeys = 3
	k.Allow("a")
	k.Allow("b")
	k.Allow("c")
	k.Allow("a") // a is now the most recent; b is the oldest
	k.Allow("d")
	if _, ok := k.keys["b"]; ok || k.Keys() != 3 {
		t.Fatalf("keys %v", k.keys)
	}
	if d := k.Allow("a"); d.OK {
		t.Fatal("the most recently used key lost its bucket")
	}
}

// With a full map of active keys, a request for a new key stays cheap.
func TestFullMapStaysFast(t *testing.T) {
	k := NewKeyed("share", 60, 15)
	for i := 0; i < DefaultMaxKeys; i++ {
		k.Allow(fmt.Sprintf("k%d", i))
		k.Allow(fmt.Sprintf("k%d", i))
	}
	start := time.Now()
	for i := 0; i < 20000; i++ {
		k.Allow(fmt.Sprintf("n%d", i))
	}
	if per := time.Since(start) / 20000; per > 20*time.Microsecond {
		t.Fatalf("%s per request with a full map", per)
	}
	if k.Keys() > DefaultMaxKeys {
		t.Fatalf("%d keys held", k.Keys())
	}
}

// A Telegram retry_after holds every send, from any goroutine or chat,
// and a cancelled send gives its slots back.
func TestTelegramPacerHoldsAfterRetryAfter(t *testing.T) {
	p := NewTelegramPacer(30, 60)
	p.Hold(300 * time.Millisecond)
	start := time.Now()
	if err := p.Wait(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("send during the hold after %s", elapsed)
	}
	p.Hold(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := p.Wait(ctx, 7); err == nil {
		t.Fatal("send to another chat ignored the hold")
	}
	if p.chats.Reserve("7") != 0 {
		t.Fatal("the cancelled send kept its chat slot")
	}
	if p.Delayed() < 2 {
		t.Fatalf("holds not counted: %d", p.Delayed())
	}
}

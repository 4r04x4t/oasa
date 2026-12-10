package metadata

import (
	"testing"
	"time"
)

func TestICYClockUsesFinalBurstAnchor(t *testing.T) {
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	c := icyClock{bitrate: 320, start: start}
	c.update(start.Add(time.Second), 2*40000)
	c.update(start.Add(2*time.Second), 26*40000)
	c.update(start.Add(4*time.Second), 28*40000)
	if !c.settled {
		t.Fatal("burst did not settle")
	}

	if got, want := c.anchor.Add(c.position(2*40000)), start.Add(-22*time.Second); !got.Equal(want) {
		t.Fatalf("first title time %s, want %s", got, want)
	}
	if got, want := c.anchor.Add(c.position(28*40000)), start.Add(4*time.Second); !got.Equal(want) {
		t.Fatalf("live-edge title time %s, want %s", got, want)
	}
}

func TestICYClockBoundsUnsettledBurst(t *testing.T) {
	start := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	c := icyClock{bitrate: 320, start: start}
	for i := 1; i <= 30; i++ {
		c.update(start.Add(time.Duration(i)*time.Second), int64(i)*44000)
	}
	if !c.settled || !c.uncertain {
		t.Fatalf("unsettled clock: %+v", c)
	}
}

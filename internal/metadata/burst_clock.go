package metadata

import "time"

// icyClock estimates the UTC position of the beginning of a separate ICY
// connection. As in the recorder's burst anchor, the earliest observed
// wall-clock-minus-media position is retained while the burst settles.
type icyClock struct {
	bitrate   int64
	start     time.Time
	anchor    time.Time
	calmFrom  time.Time
	lastMove  time.Time
	settled   bool
	uncertain bool
}

func (c *icyClock) position(bytes int64) time.Duration {
	return time.Duration(float64(bytes) * 8 / float64(c.bitrate*1000) * float64(time.Second))
}

func (c *icyClock) update(now time.Time, bytes int64) {
	candidate := now.Add(-c.position(bytes))
	if c.anchor.IsZero() || candidate.Before(c.anchor) {
		if c.calmFrom.IsZero() || c.calmFrom.Sub(candidate) > 100*time.Millisecond {
			c.lastMove = now
			c.calmFrom = candidate
		}
		c.anchor = candidate
	}
	if now.Sub(c.start) >= burstWindow && now.Sub(c.lastMove) >= 1500*time.Millisecond {
		c.settled = true
	} else if now.Sub(c.start) >= 30*time.Second {
		c.settled, c.uncertain = true, true
	}
}

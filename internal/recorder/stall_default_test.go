package recorder

import (
	"testing"
	"time"
)

func TestStallAfterDefault(t *testing.T) {
	for set, want := range map[time.Duration]time.Duration{0: 45 * time.Second, 20 * time.Second: 20 * time.Second, 10 * time.Minute: 10 * time.Minute} {
		if got := (&Worker{StallAfter: set}).stallAfter(); got != want {
			t.Errorf("%s: %s", set, got)
		}
	}
}

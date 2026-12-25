package recorder

import (
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// The end of a run waits for its indexing, and the next connection to the
// station waits for that. With attempts that each wait out the database's busy
// timeout, the retries must end by time, not only by their number.
func TestRetriesOfALockedDatabaseEndByTime(t *testing.T) {
	before := retryBudget
	retryBudget = 100 * time.Millisecond
	t.Cleanup(func() { retryBudget = before })
	calls := 0
	delays := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	err := retryLocked(delays, func() error {
		calls++
		time.Sleep(60 * time.Millisecond)
		return sqlite3.Error{Code: sqlite3.ErrBusy}
	})
	if err == nil || calls != 2 {
		t.Fatalf("%d attempts, error %v", calls, err)
	}
}

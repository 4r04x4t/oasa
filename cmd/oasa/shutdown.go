package main

import (
	"context"
	"errors"
	"sort"
	"time"
)

// shutdownGrace is how long a run waits for its workers and recorders after
// its context ended before giving up on a plain shutdown (the process exits
// anyway). restartGrace is the longer, bounded wait of an in-process
// settings restart: the next run must not start while workers of this one
// still run, so the slow ones are waited for and named in the log.
const (
	shutdownGrace = 30 * time.Second
	restartGrace  = 90 * time.Second
)

// worker is a background loop of one run, named for the shutdown log.
type worker struct {
	name string
	run  func() error
}

// workerExit is the end of a worker.
type workerExit struct {
	name string
	err  error
}

// awaitWorkers receives worker exits until every worker in pending has
// reported or ctx ends. It removes the finished workers from pending and
// returns the names still running (sorted) and the joined errors of the
// finished ones; an exit by context cancellation is not an error.
func awaitWorkers(ctx context.Context, exits <-chan workerExit, pending map[string]bool) (slow []string, err error) {
	for len(pending) > 0 {
		select {
		case exit := <-exits:
			delete(pending, exit.name)
			if exit.err != nil && !errors.Is(exit.err, context.Canceled) {
				err = errors.Join(err, exit.err)
			}
		case <-ctx.Done():
			for name := range pending {
				slow = append(slow, name)
			}
			sort.Strings(slow)
			return slow, err
		}
	}
	return nil, err
}

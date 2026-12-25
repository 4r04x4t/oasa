package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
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
	// httpGrace is how long open HTTP responses may still finish.
	httpGrace = 3 * time.Second
)

// worker is a background loop of one run, named for the shutdown log.
type worker struct {
	name string
	run  func() error
}

// A worker that ended early runs again after firstPause, doubled up to
// mostPause each time it ends early again.
const (
	firstPause = time.Second
	mostPause  = time.Minute
)

// keepRunning runs w until ctx ends. A worker that returns earlier, such as
// a queue whose first write failed, is logged and started again: it must
// never end the run, which would stop every recording.
func keepRunning(ctx context.Context, w worker) error {
	pause := firstPause
	for {
		started := time.Now()
		err := runWorker(w)
		if ctx.Err() != nil {
			return err
		}
		if err == nil {
			err = errors.New("stopped unexpectedly")
		}
		if time.Since(started) > mostPause {
			pause = firstPause
		}
		log.Printf("background worker %s: %v; starting it again in %s", w.name, err, pause)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
		pause = min(2*pause, mostPause)
	}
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
			if len(exits) > 0 {
				continue // exits reported in time still count
			}
			for name := range pending {
				slow = append(slow, name)
			}
			sort.Strings(slow)
			return slow, err
		}
	}
	return nil, err
}

// runWorker turns a panic of w into its error: it would end the process and
// with it every recording.
func runWorker(w worker) (err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("background worker %s: panic: %v\n%s", w.name, p, debug.Stack())
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return w.run()
}

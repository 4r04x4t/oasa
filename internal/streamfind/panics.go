package streamfind

import (
	"log"
	"runtime/debug"
)

// logPanic is deferred in a goroutine that reads a page, playlist or stream a
// stranger wrote: a panic there would end the process and with it every
// recording, so only that one probe ends.
func logPanic() {
	if p := recover(); p != nil {
		log.Printf("stream finder: panic: %v\n%s", p, debug.Stack())
	}
}

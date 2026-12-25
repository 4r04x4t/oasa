package server

import (
	"log"
	"runtime/debug"
)

// logPanic is deferred around one piece of background work: a panic would
// end the process and with it every recording, so only that piece ends.
func logPanic(what string) {
	if p := recover(); p != nil {
		log.Printf("%s: panic: %v\n%s", what, p, debug.Stack())
	}
}

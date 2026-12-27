// Package safego starts goroutines that cannot take the process down.
//
// chi's Recoverer only protects the goroutine that serves a request. A panic in
// any goroutine a handler or the cache starts ends the whole process, so every
// such goroutine goes through Go.
package safego

import (
	"errors"
	"log"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// ErrPanicked is the error a caller stores as a goroutine's result before
// starting it, so a recovered panic reads as that goroutine's failure instead
// of as a zero value that looks like success.
var ErrPanicked = errors.New("goroutine panicked")

var (
	panics   atomic.Int64
	inflight sync.WaitGroup
)

// Go runs fn in a new goroutine. A panic in fn is logged with its stack,
// counted and then dropped. fn's own deferred calls (a WaitGroup's Done, a
// channel send) still run first, as the panic unwinds through them.
//
// label names the goroutine in the log line; it is not an identifier.
func Go(label string, fn func()) {
	inflight.Add(1)
	go func() {
		defer inflight.Done()
		defer recoverPanic(label)
		fn()
	}()
}

// Wait blocks until every goroutine started by Go has returned, including the
// recovery of a panic. Tests use it to join background work without polling.
func Wait() {
	inflight.Wait()
}

// Panics returns how many panics Go has recovered since the process started.
func Panics() int64 {
	return panics.Load()
}

// recoverPanic must be the deferred function itself: recover returns nil when
// a function called by the deferred function calls it.
func recoverPanic(label string) {
	if p := recover(); p != nil {
		Recovered(label, p)
	}
}

// Recovered logs and counts a panic that the caller recovered itself. A
// function that singleflight runs on its own goroutine cannot go through Go, but
// its panics belong in the same count. Call it from the deferred function that
// recovers, so the logged stack still shows the panic.
func Recovered(label string, p any) {
	n := panics.Add(1)
	log.Printf("safego: recovered panic in %s (panic %d since start): %v\n%s", label, n, p, debug.Stack())
}

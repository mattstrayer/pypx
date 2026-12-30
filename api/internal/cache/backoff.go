package cache

import (
	"log"
	"sync"
	"time"
)

const (
	// minRetryDelay is how long a key whose build just failed is served stale
	// before its upstream is asked again. Each further failure in a row doubles
	// it, up to maxRetryDelay.
	minRetryDelay = 30 * time.Second
	maxRetryDelay = 5 * time.Minute
)

// retries remembers, per flight key, the keys whose last build failed, so a
// down or rate-limited upstream is asked once per interval instead of once per
// stale hit. It lives in memory only: a restart forgets it, and the first stale
// hit after a restart asks once.
var retries = newRetryBackoff(minRetryDelay, maxRetryDelay, time.Now)

type retryBackoff struct {
	mu                 sync.Mutex
	minDelay, maxDelay time.Duration
	now                func() time.Time
	keys               map[string]retryState
	lastPrune          time.Time
}

type retryState struct {
	until time.Time     // no upstream call for the key before this
	delay time.Duration // the interval that ends at until
}

func newRetryBackoff(minDelay, maxDelay time.Duration, now func() time.Time) *retryBackoff {
	return &retryBackoff{minDelay: minDelay, maxDelay: maxDelay, now: now, keys: make(map[string]retryState)}
}

// waiting reports whether the last build of key failed less than its interval
// ago, so a caller holding a stale value must serve it without asking the
// upstream.
func (b *retryBackoff) waiting(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.keys[key]
	return ok && b.now().Before(s.until)
}

// failed records a failed build of key and returns how long the key now waits.
// The interval doubles on each failure in a row. A key that has had no failure
// for maxRetryDelay after its interval ended starts again from minRetryDelay.
func (b *retryBackoff) failed(key string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	delay := b.minDelay
	if s, ok := b.keys[key]; ok && now.Before(s.until.Add(b.maxDelay)) {
		delay = min(s.delay*2, b.maxDelay)
	}
	b.keys[key] = retryState{until: now.Add(delay), delay: delay}
	b.pruneLocked(now)
	return delay
}

func (b *retryBackoff) succeeded(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.keys, key)
}

// pruneLocked drops the keys that failed would treat as new, at most once a
// minute, so keys that failed once and were never asked for again do not
// accumulate. b.mu must be held.
func (b *retryBackoff) pruneLocked(now time.Time) {
	if now.Sub(b.lastPrune) < time.Minute {
		return
	}
	b.lastPrune = now
	for k, s := range b.keys {
		if !now.Before(s.until.Add(b.maxDelay)) {
			delete(b.keys, k)
		}
	}
}

// settle records the outcome of a build that asked the upstream. It must run
// inside the flight, before singleflight forgets the key: a caller that starts
// the next flight then already sees the failure.
func (b *retryBackoff) settle(flight, key string, ok bool) {
	if ok {
		b.succeeded(flight)
		return
	}
	log.Printf("cache: build for %q failed; its stale value is served without asking the upstream for %s", key, b.failed(flight))
}

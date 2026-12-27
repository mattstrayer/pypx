package circuitbreaker

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// ErrOpen is returned by Allow when the circuit breaker is open.
var ErrOpen = errors.New("circuit breaker is open")

// State represents the current state of a Breaker.
type State int

const (
	Closed   State = iota // normal operation
	Open                  // tripped; requests rejected
	HalfOpen              // cooldown expired; one probe allowed
)

// Breaker is a simple three-state circuit breaker.
// It trips to Open after threshold consecutive failures, then transitions to
// HalfOpen after the cooldown period to allow one probe request. A probe that
// has not reported back within another cooldown is treated as lost and
// replaced, so a missing report cannot keep the breaker out of Closed.
type Breaker struct {
	mu           sync.Mutex
	state        State
	failures     int
	threshold    int
	cooldown     time.Duration
	lastFailedAt time.Time
	probeAt      time.Time
}

// New creates a Breaker that opens after threshold consecutive failures
// and remains open for cooldown before allowing a probe.
func New(threshold int, cooldown time.Duration) *Breaker {
	return &Breaker{
		threshold: threshold,
		cooldown:  cooldown,
	}
}

// Allow returns nil if the request should proceed, or ErrOpen if the breaker
// is open and not yet ready to probe. Prefer Do, which also records the
// outcome; a caller of Allow must report through RecordSuccess,
// RecordFailure or Abandon.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case Closed:
		return nil
	case Open:
		if time.Since(b.lastFailedAt) > b.cooldown {
			b.state = HalfOpen
			b.probeAt = time.Now()
			return nil // allow one probe
		}
		return ErrOpen
	case HalfOpen:
		if time.Since(b.probeAt) > b.cooldown {
			b.probeAt = time.Now()
			return nil // the earlier probe never reported; allow another
		}
		return ErrOpen // only one probe at a time
	}
	return nil
}

// RecordSuccess resets the breaker to Closed and clears the failure count.
func (b *Breaker) RecordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures = 0
	b.state = Closed
}

// RecordFailure increments the failure count. If failures reach the threshold
// the breaker trips to Open.
func (b *Breaker) RecordFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	b.lastFailedAt = time.Now()
	if b.failures >= b.threshold {
		b.state = Open
	}
}

// Abandon ends an attempt that says nothing about the upstream, such as one
// the caller cancelled. It leaves the failure count alone. A HalfOpen probe
// goes back to Open with its old failure time, so the next Allow probes again
// at once instead of waiting out a new cooldown.
func (b *Breaker) Abandon() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == HalfOpen {
		b.state = Open
	}
}

// State returns the current state of the breaker.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Do runs call when the breaker lets it through and records the outcome, so
// no return path of call can leave a HalfOpen probe unresolved. call reports
// whether the upstream answered healthily; its error is returned unchanged.
// An unhealthy outcome counts as a failure, except when ctx is already done:
// the caller cancelled or ran out of its own time, which says nothing about
// the upstream, so the attempt is abandoned. A client timeout shorter than
// ctx still counts, because then the upstream really was too slow.
// When the breaker rejects the call, Do returns ErrOpen without running it.
func (b *Breaker) Do(ctx context.Context, call func() (healthy bool, err error)) error {
	if err := b.Allow(); err != nil {
		return err
	}
	resolved := false
	defer func() {
		if !resolved { // call panicked
			b.RecordFailure()
		}
	}()
	healthy, err := call()
	resolved = true
	switch {
	case healthy:
		b.RecordSuccess()
	case ctx.Err() != nil:
		b.Abandon()
	default:
		b.RecordFailure()
	}
	return err
}

// HealthyStatus reports whether an HTTP status shows an upstream that is up
// and answering. A 404 or 403 is the upstream saying no to one request, so it
// is healthy; 5xx, 429 and 408 show an upstream that is failing or throttling.
func HealthyStatus(code int) bool {
	return code < http.StatusInternalServerError &&
		code != http.StatusTooManyRequests &&
		code != http.StatusRequestTimeout
}

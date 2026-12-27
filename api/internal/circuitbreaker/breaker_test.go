package circuitbreaker_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/pypx/api/internal/circuitbreaker"
)

func TestAllowedWhenClosed(t *testing.T) {
	b := circuitbreaker.New(3, 30*time.Second)
	if err := b.Allow(); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("expected Closed, got %v", b.State())
	}
}

func TestTripsToOpenAfterThresholdFailures(t *testing.T) {
	b := circuitbreaker.New(3, 30*time.Second)

	b.RecordFailure()
	b.RecordFailure()
	if b.State() != circuitbreaker.Closed {
		t.Fatal("expected Closed before threshold")
	}

	b.RecordFailure() // 3rd failure hits threshold
	if b.State() != circuitbreaker.Open {
		t.Fatalf("expected Open after threshold, got %v", b.State())
	}
}

func TestRejectsWhenOpen(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Second)
	b.RecordFailure()

	if b.State() != circuitbreaker.Open {
		t.Fatal("expected Open")
	}
	err := b.Allow()
	if !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Fatalf("expected ErrOpen, got %v", err)
	}
}

func TestHalfOpenAfterCooldown(t *testing.T) {
	b := circuitbreaker.New(1, 10*time.Millisecond)
	b.RecordFailure()

	// Still open immediately
	if err := b.Allow(); !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Fatalf("expected ErrOpen immediately after trip, got %v", err)
	}

	time.Sleep(20 * time.Millisecond)

	// After cooldown one probe is allowed
	if err := b.Allow(); err != nil {
		t.Fatalf("expected probe to be allowed after cooldown, got %v", err)
	}
	if b.State() != circuitbreaker.HalfOpen {
		t.Fatalf("expected HalfOpen, got %v", b.State())
	}
}

func TestSuccessfulProbeResetsToClose(t *testing.T) {
	b := circuitbreaker.New(1, 10*time.Millisecond)
	b.RecordFailure()
	time.Sleep(20 * time.Millisecond)
	_ = b.Allow() // enter HalfOpen

	b.RecordSuccess()
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("expected Closed after successful probe, got %v", b.State())
	}
	// Subsequent requests should succeed
	if err := b.Allow(); err != nil {
		t.Fatalf("expected nil after reset, got %v", err)
	}
}

func TestFailedProbeReOpens(t *testing.T) {
	b := circuitbreaker.New(1, 10*time.Millisecond)
	b.RecordFailure()
	time.Sleep(20 * time.Millisecond)
	_ = b.Allow() // enter HalfOpen

	b.RecordFailure() // probe fails
	if b.State() != circuitbreaker.Open {
		t.Fatalf("expected Open after failed probe, got %v", b.State())
	}
}

func TestOnlyOneProbeAllowedInHalfOpen(t *testing.T) {
	b := circuitbreaker.New(1, 10*time.Millisecond)
	b.RecordFailure()
	time.Sleep(20 * time.Millisecond)

	_ = b.Allow() // first Allow transitions to HalfOpen and returns nil
	err := b.Allow() // second Allow should be rejected
	if !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Fatalf("expected ErrOpen for second probe attempt, got %v", err)
	}
}

func TestSuccessResetsFailureCount(t *testing.T) {
	b := circuitbreaker.New(3, 30*time.Second)

	b.RecordFailure()
	b.RecordFailure()
	b.RecordSuccess() // reset
	b.RecordFailure()
	b.RecordFailure()

	// Only 2 failures since reset — should still be Closed
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("expected Closed (failure count was reset), got %v", b.State())
	}
}

// A probe that never reports back (a code path that returned without calling
// RecordSuccess or RecordFailure) must not keep the breaker HalfOpen forever.
func TestLostProbeIsReplacedAfterDeadline(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Millisecond)
	b.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	if err := b.Allow(); err != nil { // the probe, which never reports
		t.Fatalf("probe not allowed: %v", err)
	}
	if err := b.Allow(); !errors.Is(err, circuitbreaker.ErrOpen) {
		t.Fatalf("second Allow within the probe deadline = %v, want ErrOpen", err)
	}

	time.Sleep(60 * time.Millisecond)
	if err := b.Allow(); err != nil {
		t.Fatalf("Allow after the probe deadline = %v, want a replacement probe", err)
	}
	b.RecordSuccess()
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("state after replacement probe succeeded = %v, want Closed", b.State())
	}
}

func TestAbandonedProbeIsRetriedAtOnce(t *testing.T) {
	b := circuitbreaker.New(2, 30*time.Millisecond)
	b.RecordFailure()
	b.RecordFailure()
	time.Sleep(60 * time.Millisecond)
	if err := b.Allow(); err != nil {
		t.Fatalf("probe not allowed: %v", err)
	}

	b.Abandon()
	if err := b.Allow(); err != nil {
		t.Fatalf("Allow right after an abandoned probe = %v, want a new probe without a new cooldown", err)
	}
}

func TestDoClosesBreakerOnHealthyNotFound(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Millisecond)
	b.RecordFailure()
	time.Sleep(60 * time.Millisecond)

	notFound := errors.New("not found")
	err := b.Do(context.Background(), func() (bool, error) { return true, notFound })
	if !errors.Is(err, notFound) {
		t.Fatalf("Do returned %v, want the call's own error", err)
	}
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("state after a healthy 404-style answer = %v, want Closed", b.State())
	}
}

func TestDoRejectsWithoutRunningWhenOpen(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Second)
	b.RecordFailure()
	ran := false
	err := b.Do(context.Background(), func() (bool, error) { ran = true; return true, nil })
	if !errors.Is(err, circuitbreaker.ErrOpen) || ran {
		t.Fatalf("Do = %v, ran = %v; want ErrOpen without running", err, ran)
	}
}

func TestDoCountsUpstreamFailures(t *testing.T) {
	b := circuitbreaker.New(3, 30*time.Second)
	boom := errors.New("boom")
	for i := 0; i < 3; i++ {
		_ = b.Do(context.Background(), func() (bool, error) { return false, boom })
	}
	if b.State() != circuitbreaker.Open {
		t.Fatalf("state after 3 unhealthy calls = %v, want Open", b.State())
	}
}

// A visitor closing the tab, or running out of their own time, says nothing
// about the upstream.
func TestDoIgnoresCallersOwnCancellationAndDeadline(t *testing.T) {
	b := circuitbreaker.New(2, 30*time.Second)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelExpired()
	<-expired.Done()

	for i := 0; i < 5; i++ {
		_ = b.Do(cancelled, func() (bool, error) { return false, context.Canceled })
		_ = b.Do(expired, func() (bool, error) { return false, context.DeadlineExceeded })
	}
	if b.State() != circuitbreaker.Closed {
		t.Fatalf("state after 10 caller-ended calls = %v, want Closed", b.State())
	}
}

// When the call's own timeout fires while the caller's context is still live,
// the upstream was too slow, and that counts.
func TestDoCountsTimeoutThatIsNotTheCallers(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Second)
	_ = b.Do(context.Background(), func() (bool, error) { return false, context.DeadlineExceeded })
	if b.State() != circuitbreaker.Open {
		t.Fatalf("state = %v, want Open", b.State())
	}
}

func TestDoResolvesProbeThatEndsInCallersCancellation(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Millisecond)
	b.RecordFailure()
	time.Sleep(60 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = b.Do(ctx, func() (bool, error) { return false, context.Canceled })

	if err := b.Allow(); err != nil {
		t.Fatalf("Allow after a cancelled probe = %v, want the next caller to probe", err)
	}
}

func TestDoRecordsFailureWhenCallPanics(t *testing.T) {
	b := circuitbreaker.New(1, 30*time.Second)
	func() {
		defer func() { _ = recover() }()
		_ = b.Do(context.Background(), func() (bool, error) { panic("boom") })
	}()
	if b.State() != circuitbreaker.Open {
		t.Fatalf("state after a panicking call = %v, want Open", b.State())
	}
}

func TestHealthyStatus(t *testing.T) {
	cases := map[int]bool{
		http.StatusOK:                  true,
		http.StatusNotFound:            true,
		http.StatusForbidden:           true,
		http.StatusGone:                true,
		http.StatusRequestURITooLong:   true,
		http.StatusRequestTimeout:      false,
		http.StatusTooManyRequests:     false,
		http.StatusInternalServerError: false,
		http.StatusBadGateway:          false,
		http.StatusServiceUnavailable:  false,
	}
	for code, want := range cases {
		if got := circuitbreaker.HealthyStatus(code); got != want {
			t.Errorf("HealthyStatus(%d) = %v, want %v", code, got, want)
		}
	}
}

package cache

import (
	"sync"
	"testing"
	"time"
)

// FakeClock moves only when a test advances it.
type FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// UseFakeRetryClock makes the refresh backoff read the returned clock, and
// start with no failed keys, until t ends: a failure recorded on the wall clock
// would read as years long on the fake one.
func UseFakeRetryClock(t testing.TB) *FakeClock {
	t.Helper()
	clock := &FakeClock{now: time.Unix(1_700_000_000, 0)}
	setRetryClock(clock.Now)
	t.Cleanup(func() { setRetryClock(time.Now) })
	return clock
}

func setRetryClock(now func() time.Time) {
	retries.mu.Lock()
	defer retries.mu.Unlock()
	retries.now = now
	retries.keys = make(map[string]retryState)
	retries.lastPrune = time.Time{}
}

package cache_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
	"github.com/pypx/api/internal/safego"
)

// fakeCache is a minimal in-memory Cacher stub for unit testing.
type fakeCache struct {
	mu   sync.Mutex
	data map[string][]byte
	sets atomic.Int32
}

func newFakeCache(t *testing.T) *fakeCache {
	cache.ForgetRetries(t)
	return &fakeCache{data: make(map[string][]byte)}
}

func (f *fakeCache) Get(key string, _ time.Duration) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.data[key]
	if !ok {
		return nil, false, nil
	}
	return v, true, nil
}

func (f *fakeCache) Set(key string, value []byte, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets.Add(1)
	f.data[key] = value
	return nil
}

func (f *fakeCache) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.data, key)
	return nil
}

func (f *fakeCache) Close() error { return nil }

// Intent: concurrent stale hits on one package page start one refresh.
func TestRefreshInBackground_DeduplicatesConcurrentCalls(t *testing.T) {
	const concurrency = 50
	const key = "pkg:requests"

	fc := newFakeCache(t)
	var fetchCount atomic.Int32
	gate := make(chan struct{})
	fetch := func() ([]byte, error) {
		fetchCount.Add(1)
		<-gate
		return []byte(`{"ok":true}`), nil
	}

	// RefreshInBackground joins the flight before it returns, and the gate
	// keeps the first flight running until every call has returned.
	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() { cache.RefreshInBackground(fc, key, time.Hour, fetch) })
	}
	wg.Wait()
	close(gate)
	safego.Wait()

	if got := fetchCount.Load(); got != 1 {
		t.Errorf("%d concurrent refreshes fetched %d times, want 1", concurrency, got)
	}
	if got := fc.sets.Load(); got != 1 {
		t.Errorf("%d concurrent refreshes stored %d times, want 1", concurrency, got)
	}
}

// Intent: a failed refresh never replaces the stale value.
func TestRefreshInBackground_FailedFetchDoesNotWrite(t *testing.T) {
	const key = "pkg:requests"
	fc := newFakeCache(t)
	var fetches atomic.Int32

	cache.RefreshInBackground(fc, key, time.Hour, func() ([]byte, error) {
		fetches.Add(1)
		return nil, errors.New("pypi: 503 Service Unavailable")
	})
	safego.Wait()

	if got := fetches.Load(); got != 1 {
		t.Fatalf("fetch ran %d times, want 1", got)
	}
	if got := fc.sets.Load(); got != 0 {
		t.Errorf("a failed refresh stored %d entries, want 0", got)
	}
}

// Intent: once a refresh of a package page had failed, every stale hit after it
// called PyPI again. Now PyPI is asked once per interval.
func TestRefreshInBackground_FailedRefreshAsksOncePerInterval(t *testing.T) {
	const key = "pkg:requests"
	fc := newFakeCache(t)
	clock := cache.UseFakeRetryClock(t)
	var upstream atomic.Int32
	down := func() ([]byte, error) {
		upstream.Add(1)
		return nil, errors.New("pypi: 503 Service Unavailable")
	}
	staleHits := func(n int) {
		for range n {
			cache.RefreshInBackground(fc, key, time.Hour, down)
			safego.Wait()
		}
	}

	staleHits(20)
	clock.Advance(29 * time.Second)
	staleHits(20)
	if got := upstream.Load(); got != 1 {
		t.Fatalf("40 stale hits within 30s of a failed refresh called PyPI %d times, want 1", got)
	}
	clock.Advance(time.Second)
	staleHits(20)
	if got := upstream.Load(); got != 2 {
		t.Errorf("20 stale hits once the 30s passed called PyPI %d times in all, want 2", got)
	}
}

// A fetch that panics must not end the process: the flight runs on a goroutine
// outside the request's Recoverer. The panic counts as a failed refresh, and
// once its interval passes the key refreshes again.
func TestRefreshInBackground_RecoversFromFetchPanic(t *testing.T) {
	const key = "pkg:requests"
	fc := newFakeCache(t)
	clock := cache.UseFakeRetryClock(t)
	ok := func() ([]byte, error) { return []byte(`{"ok":true}`), nil }

	cache.RefreshInBackground(fc, key, time.Hour, func() ([]byte, error) {
		var s []string
		return []byte(s[3]), nil // index out of range
	})
	safego.Wait()
	if got := fc.sets.Load(); got != 0 {
		t.Fatalf("a panicking fetch stored %d entries, want 0", got)
	}

	cache.RefreshInBackground(fc, key, time.Hour, ok)
	safego.Wait()
	if got := fc.sets.Load(); got != 0 {
		t.Fatalf("a refresh within 30s of the panic stored %d entries, want 0", got)
	}

	clock.Advance(30 * time.Second)
	cache.RefreshInBackground(fc, key, time.Hour, ok)
	safego.Wait()
	got, _, _ := fc.Get(key, time.Hour)
	if string(got) != `{"ok":true}` {
		t.Errorf("a refresh once the 30s passed stored %q, want {\"ok\":true}", got)
	}
}

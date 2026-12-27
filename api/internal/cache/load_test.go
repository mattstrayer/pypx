package cache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newLoadCache returns the two-tier cache the server runs, over a real SQLite
// file so that rows can be aged the way time ages them.
func newLoadCache(t *testing.T) (*MemoryCache, *Cache) {
	t.Helper()
	sq, err := New(t.TempDir() + "/cache.db")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	mc := NewMemoryCache(sq, 100)
	t.Cleanup(func() { _ = mc.Close() })
	return mc, sq
}

// age moves a row's timestamp into the past and empties the memory tier, so the
// next Get reads the aged row from SQLite.
func age(t *testing.T, mc *MemoryCache, sq *Cache, key string, by time.Duration) {
	t.Helper()
	if _, err := sq.db.Exec(`UPDATE cache SET created_at = created_at - ? WHERE key = ?`, int64(by.Seconds()), key); err != nil {
		t.Fatalf("age %s: %v", key, err)
	}
	mc.Clear()
}

// waitFor polls until cond holds, failing the test at the deadline.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func fetchReturning(calls *atomic.Int32, body string) Fetcher {
	return func(context.Context) (Value, error) {
		calls.Add(1)
		return Value{Data: []byte(body)}, nil
	}
}

func TestLoad_FreshHitDoesNotFetch(t *testing.T) {
	mc, _ := newLoadCache(t)
	var calls atomic.Int32

	if _, err := Load(context.Background(), mc, "security:requests", time.Hour, fetchReturning(&calls, `{"v":1}`)); err != nil {
		t.Fatal(err)
	}
	got, err := Load(context.Background(), mc, "security:requests", time.Hour, fetchReturning(&calls, `{"v":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Data) != `{"v":1}` || !got.Fresh {
		t.Errorf("second Load = %q fresh=%v, want the stored {\"v\":1} fresh", got.Data, got.Fresh)
	}
	if calls.Load() != 1 {
		t.Errorf("fetch ran %d times, want 1", calls.Load())
	}
}

// A row past its TTL is served at once and rebuilt in the background; the
// request after the rebuild sees the new value. Intent: security, extras,
// changelog and raw entries were served for ever after their TTL.
func TestLoad_StaleValueIsServedThenRefreshedOnce(t *testing.T) {
	mc, sq := newLoadCache(t)
	var calls atomic.Int32
	ctx := context.Background()

	if _, err := Load(ctx, mc, "security:requests", time.Hour, fetchReturning(&calls, `{"checked":"old"}`)); err != nil {
		t.Fatal(err)
	}
	age(t, mc, sq, "security:requests", 2*time.Hour)

	release := make(chan struct{})
	slow := func(context.Context) (Value, error) {
		calls.Add(1)
		<-release
		return Value{Data: []byte(`{"checked":"new"}`)}, nil
	}

	// Ten stale hits while one rebuild is running start one fetch between them.
	for range 10 {
		got, err := Load(ctx, mc, "security:requests", time.Hour, slow)
		if err != nil {
			t.Fatal(err)
		}
		if string(got.Data) != `{"checked":"old"}` || got.Fresh {
			t.Fatalf("stale hit = %q fresh=%v, want the old value, not fresh", got.Data, got.Fresh)
		}
	}
	close(release)

	waitFor(t, "the refreshed value", func() bool {
		got, _ := Load(ctx, mc, "security:requests", time.Hour, slow)
		return string(got.Data) == `{"checked":"new"}`
	})
	if calls.Load() != 2 {
		t.Errorf("fetch ran %d times, want 2 (the first build and one refresh)", calls.Load())
	}
}

// Intent: a cold package fetched by many visitors at once costs one upstream
// call, not one per visitor.
func TestLoad_ConcurrentMissesShareOneFetch(t *testing.T) {
	mc, _ := newLoadCache(t)
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func(context.Context) (Value, error) {
		calls.Add(1)
		<-release
		return Value{Data: []byte(`{"ok":true}`)}, nil
	}

	const visitors = 20
	var wg sync.WaitGroup
	results := make([]string, visitors)
	for i := range visitors {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := Load(context.Background(), mc, "stats:requests:4w", time.Hour, fetch)
			if err != nil {
				results[i] = "error: " + err.Error()
				return
			}
			results[i] = string(got.Data)
		}()
	}
	waitFor(t, "the fetch to start", func() bool { return calls.Load() == 1 })
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Errorf("fetch ran %d times for %d visitors, want 1", calls.Load(), visitors)
	}
	for i, r := range results {
		if r != `{"ok":true}` {
			t.Errorf("visitor %d got %q", i, r)
		}
	}
}

// Intent: a visitor who closes the tab must not leave an empty answer behind.
// The fetch runs on a context that outlives the caller, and its result is stored.
func TestLoad_FetchOutlivesTheCallerThatStartedIt(t *testing.T) {
	mc, _ := newLoadCache(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var fetchErr atomic.Value
	fetch := func(ctx context.Context) (Value, error) {
		close(started)
		<-release
		if err := ctx.Err(); err != nil {
			fetchErr.Store(err)
			return Value{}, err
		}
		return Value{Data: []byte(`{"entries":[1]}`)}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := Load(ctx, mc, "changelog:requests", time.Hour, fetch)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller got %v, want context.Canceled", err)
	}
	close(release)

	waitFor(t, "the build to be stored", func() bool {
		data, fresh, _ := mc.Get("changelog:requests", time.Hour)
		return data != nil && fresh
	})
	if err, _ := fetchErr.Load().(error); err != nil {
		t.Errorf("fetch saw its context end: %v", err)
	}
	data, _, _ := mc.Get("changelog:requests", time.Hour)
	if string(data) != `{"entries":[1]}` {
		t.Errorf("stored %q", data)
	}
}

// Intent: a failure is never stored as an answer.
func TestLoad_ErrorIsNotStoredAndStaleSurvivesIt(t *testing.T) {
	mc, sq := newLoadCache(t)
	ctx := context.Background()
	boom := errors.New("osv: 503")
	failing := func(context.Context) (Value, error) { return Value{}, boom }

	if _, err := Load(ctx, mc, "security:foo", time.Hour, failing); !errors.Is(err, boom) {
		t.Fatalf("miss with failing upstream = %v, want %v", err, boom)
	}
	if data, _, _ := mc.Get("security:foo", time.Hour); data != nil {
		t.Errorf("a failure was stored: %q", data)
	}

	var calls atomic.Int32
	if _, err := Load(ctx, mc, "security:foo", time.Hour, fetchReturning(&calls, `{"vulns":[]}`)); err != nil {
		t.Fatal(err)
	}
	age(t, mc, sq, "security:foo", 2*time.Hour)

	var refreshes atomic.Int32
	failingRefresh := func(context.Context) (Value, error) { refreshes.Add(1); return Value{}, boom }
	got, err := Load(ctx, mc, "security:foo", time.Hour, failingRefresh)
	if err != nil || string(got.Data) != `{"vulns":[]}` {
		t.Fatalf("stale hit while the upstream fails = %q, %v", got.Data, err)
	}
	waitFor(t, "the failed refresh", func() bool { return refreshes.Load() == 1 })
	got, _ = Load(ctx, mc, "security:foo", time.Hour, failingRefresh)
	if string(got.Data) != `{"vulns":[]}` {
		t.Errorf("a failed refresh replaced the stale value with %q", got.Data)
	}
}

// Intent: an answer built while an upstream failed (a rate-limited GitHub, a
// pypistats 429) is served but not stored as if it were complete.
func TestLoad_PartialValueIsServedNotStored(t *testing.T) {
	mc, sq := newLoadCache(t)
	ctx := context.Background()
	partial := func(context.Context) (Value, error) {
		return Value{Data: []byte(`{"entries":[]}`), Partial: true}, nil
	}

	got, err := Load(ctx, mc, "changelog:foo", time.Hour, partial)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Data) != `{"entries":[]}` || got.Fresh || !got.Partial {
		t.Errorf("partial miss = %q fresh=%v partial=%v", got.Data, got.Fresh, got.Partial)
	}
	if data, _, _ := mc.Get("changelog:foo", time.Hour); data != nil {
		t.Errorf("a partial value was stored: %q", data)
	}

	var calls atomic.Int32
	if _, err := Load(ctx, mc, "changelog:foo", time.Hour, fetchReturning(&calls, `{"entries":[1]}`)); err != nil {
		t.Fatalf("the next request after a partial one: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("the next request fetched %d times, want 1: a partial answer must not be remembered", calls.Load())
	}

	// A partial refresh must not replace the complete value it was refreshing.
	age(t, mc, sq, "changelog:foo", 2*time.Hour)
	var refreshes atomic.Int32
	partialRefresh := func(context.Context) (Value, error) {
		refreshes.Add(1)
		return Value{Data: []byte(`{"entries":[]}`), Partial: true}, nil
	}
	if _, err := Load(ctx, mc, "changelog:foo", time.Hour, partialRefresh); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the partial refresh", func() bool { return refreshes.Load() == 1 })
	data, _, _ := mc.Get("changelog:foo", time.Hour)
	if string(data) != `{"entries":[1]}` {
		t.Errorf("a partial refresh replaced the stored value with %q", data)
	}
}

func TestLoad_RefetchStaleWaitsForTheNewValueAndFallsBackOnError(t *testing.T) {
	mc, sq := newLoadCache(t)
	ctx := context.Background()
	var calls atomic.Int32
	if _, err := Load(ctx, mc, "raw:foo", time.Hour, fetchReturning(&calls, `{"version":"1"}`)); err != nil {
		t.Fatal(err)
	}
	age(t, mc, sq, "raw:foo", 2*time.Hour)

	got, err := Load(ctx, mc, "raw:foo", time.Hour, fetchReturning(&calls, `{"version":"2"}`), RefetchStale())
	if err != nil || string(got.Data) != `{"version":"2"}` || !got.Fresh {
		t.Fatalf("RefetchStale = %q fresh=%v err=%v, want the new value, fresh", got.Data, got.Fresh, err)
	}

	age(t, mc, sq, "raw:foo", 2*time.Hour)
	failing := func(context.Context) (Value, error) { return Value{}, errors.New("pypi: 502") }
	got, err = Load(ctx, mc, "raw:foo", time.Hour, failing, RefetchStale())
	if err != nil || string(got.Data) != `{"version":"2"}` || got.Fresh {
		t.Errorf("RefetchStale with a failing upstream = %q fresh=%v err=%v, want the stale value", got.Data, got.Fresh, err)
	}
}

func TestLoad_PanicInFetchIsAnErrorNotACrash(t *testing.T) {
	mc, _ := newLoadCache(t)
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })

	_, err := Load(context.Background(), mc, "changelog:foo", time.Hour, func(context.Context) (Value, error) {
		panic("decoder blew up on a payload")
	})
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Errorf("err = %v, want a panic error", err)
	}
}

func TestLoadJSON_UndecodableRowIsRebuilt(t *testing.T) {
	mc, _ := newLoadCache(t)
	type doc struct {
		N int `json:"n"`
	}
	if err := mc.Set("stats:foo:4w", []byte(`{"n": "not a number"`), time.Hour); err != nil {
		t.Fatal(err)
	}

	got, entry, err := LoadJSON(context.Background(), mc, "stats:foo:4w", time.Hour, func(context.Context) (doc, bool, error) {
		return doc{N: 7}, false, nil
	})
	if err != nil || got.N != 7 || !entry.Fresh {
		t.Fatalf("LoadJSON over a corrupt row = %+v fresh=%v err=%v, want the rebuilt value", got, entry.Fresh, err)
	}
	data, _, _ := mc.Get("stats:foo:4w", time.Hour)
	if string(data) != `{"n":7}` {
		t.Errorf("stored %q after the rebuild", data)
	}
}

// Two caches that hold the same key must not share a build: a flight is scoped
// to the cache that started it.
func TestLoad_FlightsAreScopedToTheirCache(t *testing.T) {
	a, _ := newLoadCache(t)
	b, _ := newLoadCache(t)
	release := make(chan struct{})
	started := make(chan struct{})

	go func() {
		_, _ = Load(context.Background(), a, "security:foo", time.Hour, func(context.Context) (Value, error) {
			close(started)
			<-release
			return Value{Data: []byte(`"from a"`)}, nil
		})
	}()
	<-started

	// A cache that wrongly joined a's build would wait for it until release is
	// closed, so the wait is bounded and the test fails instead of hanging.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := Load(ctx, b, "security:foo", time.Hour, func(context.Context) (Value, error) {
		return Value{Data: []byte(`"from b"`)}, nil
	})
	close(release)
	if err != nil || string(got.Data) != `"from b"` {
		t.Errorf("second cache got %q, %v; it joined the first cache's build", got.Data, err)
	}
}

func TestMemoryCacheClear_DropsRowsDeletedBehindItsBack(t *testing.T) {
	mc, sq := newLoadCache(t)
	if err := mc.Set("stats:requests:4w", []byte(`{"old":true}`), time.Hour); err != nil {
		t.Fatal(err)
	}
	// What the Invalidate Cache workflow does: delete from the database file.
	if _, err := sq.db.Exec(`DELETE FROM cache WHERE key LIKE 'stats:%'`); err != nil {
		t.Fatal(err)
	}

	if data, fresh, _ := mc.Get("stats:requests:4w", time.Hour); data == nil || !fresh {
		t.Fatalf("precondition: the memory tier should still answer, got %q fresh=%v", data, fresh)
	}
	mc.Clear()
	if data, _, _ := mc.Get("stats:requests:4w", time.Hour); data != nil {
		t.Errorf("after Clear the purged row is still served: %q", data)
	}

	// The tier refills from SQLite and its byte count starts again from zero.
	if err := mc.Set("k", []byte("v"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := mc.Get("k", time.Hour); string(got) != "v" {
		t.Errorf("Get after Clear and Set = %q", got)
	}
}

func TestSetFailureIsLoggedOncePerFamily(t *testing.T) {
	sq, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	orig := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(orig) })
	setFailureLog.Lock()
	setFailureLog.last = nil
	setFailureLog.Unlock()

	_ = sq.Close() // every Set now fails
	for i := range 5 {
		if err := sq.Set(fmt.Sprintf("changelog:pkg%d", i), []byte("x"), time.Hour); err == nil {
			t.Fatal("Set on a closed database succeeded")
		}
	}
	_ = sq.Set("security:pkg", []byte("x"), time.Hour)

	out := logs.String()
	if n := strings.Count(out, `set "changelog:`); n != 1 {
		t.Errorf("changelog family logged %d times, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, `set "security:`); n != 1 {
		t.Errorf("security family logged %d times, want 1:\n%s", n, out)
	}
}

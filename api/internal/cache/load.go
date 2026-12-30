package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"strconv"
	"time"

	"github.com/pypx/api/internal/safego"
	"golang.org/x/sync/singleflight"
)

const (
	// defaultLoadTimeout bounds one upstream build. It is deliberately longer
	// than any single upstream client timeout (15s) so a build that makes two
	// sequential calls still finishes.
	defaultLoadTimeout = 30 * time.Second
)

// loadGroup coalesces builds per cache key: concurrent cold misses, and stale
// refreshes, for one key run a single fetch.
var loadGroup singleflight.Group

// Value is what a Fetcher builds.
type Value struct {
	Data []byte

	// Partial marks Data as assembled from a failed or incomplete upstream
	// answer. The callers waiting on the build still receive it, but it is not
	// stored and never replaces an existing value, so the next request asks the
	// upstream again.
	Partial bool
}

// Fetcher builds the value for a key from the live source. It runs on a context
// that outlives the request that started it. A returned error means nothing
// was learned: it is never stored.
type Fetcher func(ctx context.Context) (Value, error)

// Entry is what Load returns.
type Entry struct {
	// Data must be treated as read-only: callers waiting on one build share it.
	Data []byte

	// Fresh is true when Data is complete and within ttl, so a client may keep
	// it for as long as the ttl allows. It is false for a stale value and for a
	// Partial one.
	Fresh bool

	// Partial is true when Data was built from a failed or incomplete upstream
	// answer.
	Partial bool
}

type loadOptions struct {
	timeout time.Duration
	refetch bool
}

// LoadOption adjusts one Load call.
type LoadOption func(*loadOptions)

// Timeout bounds the build instead of the default 30s.
func Timeout(d time.Duration) LoadOption {
	return func(o *loadOptions) { o.timeout = d }
}

// RefetchStale makes Load fetch again before answering when the cached value is
// stale, and fall back to the stale value only if that fetch fails or the key
// is still waiting after a failed build. Use it where
// the caller derives another cached value from this one and must not stamp it
// fresh from stale input.
func RefetchStale() LoadOption {
	return func(o *loadOptions) { o.refetch = true }
}

// Load returns the value cached under key, building it with fetch when it is
// missing or stale.
//
//   - A fresh value is returned as it is.
//   - A stale value is returned at once and rebuilt in the background.
//   - On a miss the caller waits for the build. Concurrent misses for one key
//     share a single fetch.
//   - After a build of key fails or is Partial, a stale value is served without
//     a fetch for 30s, doubling with each failure in a row up to 5 minutes,
//     until a build succeeds. A miss still fetches: it has nothing to serve.
//
// The build runs on a context detached from ctx, with its own timeout, so a
// visitor who closes the tab neither cancels the fetch for the others waiting
// on it nor leaves a half-built result behind. ctx only bounds how long this
// caller waits.
func Load(ctx context.Context, c Cacher, key string, ttl time.Duration, fetch Fetcher, opts ...LoadOption) (Entry, error) {
	o := loadOptions{timeout: defaultLoadTimeout}
	for _, opt := range opts {
		opt(&o)
	}

	data, fresh, err := c.Get(key, ttl)
	have := err == nil && data != nil
	if have && fresh {
		return Entry{Data: data, Fresh: true}, nil
	}

	if have && retries.waiting(flightKey(c, key)) {
		return Entry{Data: data}, nil
	}
	if have && !o.refetch {
		build(ctx, c, key, ttl, fetch, o.timeout) // the build stores its result; nobody waits on it
		return Entry{Data: data}, nil
	}

	select {
	case res := <-build(ctx, c, key, ttl, fetch, o.timeout):
		if res.Err != nil {
			if have {
				return Entry{Data: data}, nil
			}
			return Entry{}, res.Err
		}
		v := res.Val.(Value)
		if v.Partial && have {
			return Entry{Data: data}, nil
		}
		return Entry{Data: v.Data, Fresh: !v.Partial, Partial: v.Partial}, nil
	case <-ctx.Done():
		return Entry{}, ctx.Err()
	}
}

// build starts fetch for key unless a build for it is already running, and
// returns the channel its result arrives on. It spawns no goroutine for a key
// already in flight, so a burst of stale hits costs one goroutine, not one per hit.
func build(ctx context.Context, c Cacher, key string, ttl time.Duration, fetch Fetcher, timeout time.Duration) <-chan singleflight.Result {
	fk := flightKey(c, key)
	return loadGroup.DoChan(fk, func() (v any, err error) {
		// ok stays false when fetch panics, so a panic counts as a failure.
		fetched, ok := false, false
		defer func() {
			if fetched {
				retries.settle(c, fk, key, ok)
			}
		}()
		defer recoverFlight("cache.Load", key, &err)

		// A caller can read the cache, and then start its flight just after the
		// previous flight for this key finished and stored its value, or failed;
		// singleflight has forgotten that flight by then. Looking again closes
		// that window.
		data, fresh, gerr := c.Get(key, ttl)
		have := gerr == nil && data != nil
		if have && fresh {
			return Value{Data: data}, nil
		}
		if have && retries.waiting(fk) {
			// Partial, so that a caller waiting on this flight serves the stale
			// value it holds, or this one, and nothing is stored.
			return Value{Data: data, Partial: true}, nil
		}

		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		defer cancel()

		fetched = true
		val, err := fetch(fctx)
		if err != nil {
			log.Printf("cache: fetch for %q failed: %v", key, err)
			return nil, err
		}
		ok = !val.Partial
		if ok {
			// Cache.Set logs a failed write; the value is still good for the callers.
			_ = c.Set(key, val.Data, ttl)
		}
		return val, nil
	})
}

// recoverFlight turns a panic inside a flight into the flight's error. It must
// be deferred directly. singleflight runs the function on a goroutine of its
// own and, when a DoChan waiter exists, ends the process on a panic that
// escapes it, so one bad upstream payload would otherwise take the API down.
func recoverFlight(label, key string, err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("cache: %s for %q panicked: %v", label, key, r)
		safego.Recovered(label, r)
	}
}

// flightKey scopes a flight to one cache, so two caches that happen to hold the
// same key never share a build. A Cacher that is not a pointer shares the
// unscoped flight.
func flightKey(c Cacher, key string) string {
	if v := reflect.ValueOf(c); v.Kind() == reflect.Pointer {
		return strconv.FormatUint(uint64(v.Pointer()), 16) + "|" + key
	}
	return "|" + key
}

// JSONFetcher builds a value of type T. Partial has the meaning it has on Value.
type JSONFetcher[T any] func(ctx context.Context) (value T, partial bool, err error)

// LoadJSON is Load for a key that holds the JSON encoding of a T. It returns the
// decoded value as well as the entry, whose Data is the encoded form to write
// to a client. A cached row that does not decode is deleted and rebuilt.
func LoadJSON[T any](ctx context.Context, c Cacher, key string, ttl time.Duration, fetch JSONFetcher[T], opts ...LoadOption) (T, Entry, error) {
	encode := func(ctx context.Context) (Value, error) {
		v, partial, err := fetch(ctx)
		if err != nil {
			return Value{}, err
		}
		b, err := json.Marshal(v)
		if err != nil {
			return Value{}, err
		}
		return Value{Data: b, Partial: partial}, nil
	}

	var zero T
	for attempt := 0; ; attempt++ {
		e, err := Load(ctx, c, key, ttl, encode, opts...)
		if err != nil {
			return zero, Entry{}, err
		}
		var v T
		if err := json.Unmarshal(e.Data, &v); err != nil {
			if attempt > 0 {
				return zero, Entry{}, fmt.Errorf("cache: decode %q: %w", key, err)
			}
			log.Printf("cache: dropping undecodable value for %q: %v", key, err)
			_ = c.Delete(key)
			continue
		}
		return v, e, nil
	}
}

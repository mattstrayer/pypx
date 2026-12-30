package cache

import (
	"log"
	"time"

	"github.com/pypx/api/internal/safego"
)

// RefreshInBackground runs fetch in a goroutine and stores its result under
// key with ttl. Concurrent calls for the same key while a refresh is in
// flight are coalesced into one, and join a Load build for the same key. Errors
// are logged, never returned — SWR refreshes are best-effort. A panic in fetch
// is recovered and counted: this goroutine is not under the request's
// Recoverer, so it would end the process.
//
// After a refresh of key fails or panics, calls for key start no fetch for the
// interval Load waits after a failed build, so the caller keeps serving its
// stale value.
//
// Load covers the handlers that cache a rebuildable response; this remains for
// the one caller that refreshes a derived value through another key.
func RefreshInBackground(c Cacher, key string, ttl time.Duration, fetch func() ([]byte, error)) {
	fk := flightKey(c, key)
	if retries.waiting(fk) {
		return
	}
	// The flight is joined here, on the caller's goroutine, so a call made
	// while a refresh runs always shares it. The goroutine only waits for the
	// flight, so that safego.Wait joins the refresh.
	ch := loadGroup.DoChan(fk, func() (v any, err error) {
		fetched, ok := false, false
		defer func() {
			if fetched {
				retries.settle(c, fk, key, ok)
			}
		}()
		defer recoverFlight("cache.RefreshInBackground", key, &err)
		// The previous flight may have failed after this caller looked.
		if retries.waiting(fk) {
			return nil, nil
		}
		fetched = true
		data, err := fetch()
		if err != nil {
			log.Printf("background refresh failed for %q: %v", key, err)
			return nil, err
		}
		ok = true
		if err := c.Set(key, data, ttl); err != nil {
			log.Printf("background refresh cache set failed for %q: %v", key, err)
		}
		return nil, nil
	})
	safego.Go("cache.RefreshInBackground", func() { <-ch })
}

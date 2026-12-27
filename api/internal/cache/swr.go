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
// Load covers the handlers that cache a rebuildable response; this remains for
// the one caller that refreshes a derived value through another key.
func RefreshInBackground(c Cacher, key string, ttl time.Duration, fetch func() ([]byte, error)) {
	// The goroutine waits for the flight so that safego.Wait joins the refresh.
	safego.Go("cache.RefreshInBackground", func() {
		<-loadGroup.DoChan(flightKey(c, key), func() (v any, err error) {
			defer recoverFlight("cache.RefreshInBackground", key, &err)
			data, err := fetch()
			if err != nil {
				log.Printf("background refresh failed for %q: %v", key, err)
				return nil, err
			}
			if err := c.Set(key, data, ttl); err != nil {
				log.Printf("background refresh cache set failed for %q: %v", key, err)
			}
			return nil, nil
		})
	})
}

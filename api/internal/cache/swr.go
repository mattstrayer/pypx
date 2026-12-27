package cache

import (
	"log"
	"time"

	"github.com/pypx/api/internal/safego"
	"golang.org/x/sync/singleflight"
)

// refreshGroup dedupes concurrent background refreshes per cache key.
var refreshGroup singleflight.Group

// RefreshInBackground runs fetch in a goroutine and stores its result under
// key with ttl. Concurrent calls for the same key while a refresh is in
// flight are coalesced into one. Errors are logged, never returned — SWR
// refreshes are best-effort. A panic in fetch is recovered and counted: this
// goroutine is not under the request's Recoverer, so it would end the process.
func RefreshInBackground(c Cacher, key string, ttl time.Duration, fetch func() ([]byte, error)) {
	safego.Go("cache.RefreshInBackground", func() {
		_, _, _ = refreshGroup.Do(key, func() (any, error) {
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

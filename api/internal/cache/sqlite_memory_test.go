package cache

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/pypx/api/internal/safego"
)

// The package handler's singleflight test exposed that a second pooled
// connection to ":memory:" opens a separate database with no cache table.
func TestInMemoryCacheSharesEntriesBetweenConcurrentReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newTestCache(t)
		const key = "raw:requests"
		const want = `{"info":{"name":"requests","version":"2.32.3"}}`
		const ttl = time.Hour
		if err := c.Set(key, []byte(want), ttl); err != nil {
			t.Fatalf("Set(%q): %v", key, err)
		}

		conn, err := c.db.Conn(t.Context())
		if err != nil {
			t.Fatalf("checkout initialized connection: %v", err)
		}
		var results [2]struct {
			data []byte
			err  error
		}
		for i := range results {
			safego.Go("in-memory cache test reader", func() {
				results[i].data, _, results[i].err = c.Get(key, ttl)
			})
		}

		// Keep the initialized connection checked out until both reads have
		// blocked or completed, so an unrestricted pool cannot reuse it.
		synctest.Wait()
		if err := conn.Close(); err != nil {
			t.Fatalf("return initialized connection: %v", err)
		}
		synctest.Wait()

		for i, result := range results {
			if result.err != nil || string(result.data) != want {
				t.Errorf("reader %d: Get(%q) = %q, error %v; want %q with no error", i+1, key, result.data, result.err, want)
			}
		}
	})
}

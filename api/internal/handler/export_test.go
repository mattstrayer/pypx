package handler

import "time"

// TTLCache is the stand-in cache of the internal tests, shared with the
// handler_test package so one implementation owns the "row older than its ttl
// is stale" rule the SQLite tier applies.
type TTLCache = ttlCache

func NewTTLCache() *TTLCache { return newTTLCache() }

// Put stores val as if it had been written age ago.
func (c *ttlCache) Put(key string, val []byte, age time.Duration) { c.put(key, val, age) }

// Wrote reports whether Set was called for key.
func (c *ttlCache) Wrote(key string) bool { return c.wrote(key) }

// Row returns the stored value for key, or nil.
func (c *ttlCache) Row(key string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows[key].val
}

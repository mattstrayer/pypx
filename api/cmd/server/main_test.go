package main

import (
	"syscall"
	"testing"
	"time"

	"github.com/pypx/api/internal/cache"
)

// Source: the cache-refresh audit. The Invalidate Cache workflow deleted rows
// from SQLite only, so the memory tier kept serving them. The workflow now sends
// SIGHUP; the process must then stop serving a row deleted behind its back.
func TestSIGHUPClearsTheMemoryTier(t *testing.T) {
	sqliteCache, err := cache.New(t.TempDir() + "/pypx.db")
	if err != nil {
		t.Fatal(err)
	}
	c := cache.NewMemoryCache(sqliteCache, 100)
	defer func() { _ = c.Close() }()
	defer clearMemoryOnSIGHUP(c)()

	if err := c.Set("stats:requests:4w", []byte(`{"old":true}`), 24*time.Hour); err != nil {
		t.Fatal(err)
	}
	// What the workflow does: delete from the database, not through the memory tier.
	if err := sqliteCache.Delete("stats:requests:4w"); err != nil {
		t.Fatal(err)
	}
	if data, _, _ := c.Get("stats:requests:4w", 24*time.Hour); data == nil {
		t.Fatal("precondition: the memory tier should still answer for the purged row")
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, _, _ := c.Get("stats:requests:4w", 24*time.Hour); data == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the purged row is still served after SIGHUP")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
